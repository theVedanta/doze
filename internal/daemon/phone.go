package daemon

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/theVedanta/lidless/internal/proto"
)

// ---- ntfy action buttons ----

// ntfyAction is one button of the ntfy Actions header.
type ntfyAction struct {
	kind  string // view | http
	label string
	url   string
	extra string // e.g. "method=POST"
}

func (a ntfyAction) String() string {
	s := a.kind + ", " + ntfyClean(a.label) + ", " + a.url
	if a.extra != "" {
		s += ", " + a.extra
	}
	return s
}

// ntfyClean strips the characters that would break the Actions header syntax.
func ntfyClean(s string) string {
	return strings.NewReplacer(";", " ", ",", " ", "\n", " ", "\r", " ").Replace(s)
}

// ntfyActions builds the Actions header for a finished task: at most 3 buttons. With more
// candidates the priority is PR, Reply, Preview, Log; the header keeps the display order
// PR, Log, Reply, Preview. prURL may be empty, webURL may be empty (then only PR is offered).
func ntfyActions(id, prURL, webURL string, preview bool) string {
	web := strings.TrimRight(webURL, "/")
	type cand struct {
		key string
		a   ntfyAction
	}
	var byPrio []cand // priority order
	if u := safeHTTPS(prURL); u != "" {
		byPrio = append(byPrio, cand{"pr", ntfyAction{kind: "view", label: "Open PR", url: u}})
	}
	if web != "" {
		byPrio = append(byPrio, cand{"reply", ntfyAction{kind: "view", label: "Reply", url: web + "/#" + id + "/reply"}})
		if preview {
			byPrio = append(byPrio, cand{"preview", ntfyAction{kind: "http", label: "Preview", url: web + "/api/tasks/" + id + "/preview", extra: "method=POST"}})
		}
		byPrio = append(byPrio, cand{"log", ntfyAction{kind: "view", label: "Log", url: web + "/#" + id}})
	}
	if len(byPrio) > 3 {
		byPrio = byPrio[:3]
	}
	keep := map[string]ntfyAction{}
	for _, c := range byPrio {
		keep[c.key] = c.a
	}
	var out []string
	for _, k := range []string{"pr", "log", "reply", "preview"} {
		if a, ok := keep[k]; ok {
			out = append(out, a.String())
		}
	}
	return strings.Join(out, "; ")
}

func safeHTTPS(u string) string {
	if strings.HasPrefix(u, "https://") && !strings.ContainsAny(u, " ;,\n\r") {
		return u
	}
	return ""
}

// ---- same-origin check for state-changing web requests ----

// sameOrigin rejects cross-site browser requests. The web UI is Tailscale-only, but any
// page open in a browser on the tailnet could still POST to it. Browsers always send
// Origin on cross-origin POSTs (and Sec-Fetch-Site), so: when Origin is present its host
// must equal the request Host; else a Sec-Fetch-Site of cross-site/same-site is refused.
// Requests with neither header (curl, the ntfy app, tests) are not browsers and pass.
func sameOrigin(r *http.Request) bool {
	if o := r.Header.Get("Origin"); o != "" {
		if o == "null" {
			return false
		}
		u, err := url.Parse(o)
		if err != nil || u.Host == "" {
			return false
		}
		return strings.EqualFold(u.Host, r.Host)
	}
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
		return true
	}
	return false
}

// ---- allow & retry ----

var (
	toolNameRe  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.:-]*$`)
	cmdWordRe   = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.+/-]*$`)
	envAssignRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
)

// allowRule derives the narrowest useful claude --allowedTools rule for a denied call:
// Bash -> `Bash(<first word> *)` (leading VAR=value words skipped), any other tool -> its
// name. It returns an error for input that cannot be turned into a safe rule.
func allowRule(tool, input string) (string, error) {
	tool = strings.TrimSpace(tool)
	if !toolNameRe.MatchString(tool) {
		return "", fmt.Errorf("invalid tool name %q", tool)
	}
	if tool != "Bash" {
		return tool, nil
	}
	for _, w := range strings.Fields(input) {
		if envAssignRe.MatchString(w) {
			continue
		}
		if !cmdWordRe.MatchString(w) {
			return "", fmt.Errorf("cannot derive a rule from command %q", firstN(input, 60))
		}
		return "Bash(" + w + " *)", nil
	}
	return "", errors.New("empty command")
}

// mergeAllowed joins the base allowlist and per-project extras, dropping duplicates.
func mergeAllowed(base, extra string) string {
	seen := map[string]bool{}
	var out []string
	for _, list := range []string{base, extra} {
		for _, r := range splitRules(list) {
			if !seen[r] {
				seen[r] = true
				out = append(out, r)
			}
		}
	}
	return strings.Join(out, ",")
}

// splitRules splits a comma-separated rule list; commas inside parentheses stay.
func splitRules(s string) []string {
	var out []string
	depth, start := 0, 0
	add := func(end int) {
		if r := strings.TrimSpace(s[start:end]); r != "" {
			out = append(out, r)
		}
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				add(i)
				start = i + 1
			}
		}
	}
	add(len(s))
	return out
}

// allowedToolsFor is the --allowedTools value for a project: config plus its extras.
func (d *Daemon) allowedToolsFor(project string) string {
	base := d.config().AllowedTools
	extra, err := d.st.ProjectAllowedExtra(project)
	if err != nil || extra == "" {
		return base
	}
	return mergeAllowed(base, extra)
}

const allowRetryPrompt = "The previously blocked command is now allowed; continue."

// allowAndRetry adds the rule for one of the task's recorded denials to its project's
// allowlist, then continues the task. The denial must match a recorded one, so a request
// cannot widen the allowlist beyond what the agent actually tried.
func (d *Daemon) allowAndRetry(id, tool, input string) (proto.Task, string, error) {
	t, err := d.st.GetTask(id)
	if err != nil {
		return t, "", err
	}
	found := false
	for _, dn := range t.Denials {
		if dn.Tool == tool && dn.Input == input {
			found = true
			break
		}
	}
	if !found {
		return t, "", fmt.Errorf("task %s has no blocked %s call with that input", id, tool)
	}
	rule, err := allowRule(tool, input)
	if err != nil {
		return t, "", err
	}
	if err := d.st.AddProjectAllowed(t.Project, rule); err != nil {
		return t, "", err
	}
	nt, _, err := d.createRun(proto.Request{Op: "run", ContinueID: id, Prompt: allowRetryPrompt, Source: "web"})
	return nt, rule, err
}

// hostOnly returns the host part of an address like "100.1.2.3:7777".
func hostOnly(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}
