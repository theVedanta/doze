package setup

import (
	_ "embed"
	"fmt"
	"regexp"
	"strings"
	"text/template"
)

//go:embed bootstrap.sh.tmpl
var bootstrapTmpl string

type bootData struct {
	TSAuthKey string // optional Tailscale auth key: login without a browser click
	Smoke     bool
	NtfyTopic string
	TokenVar  string // CLAUDE_CODE_OAUTH_TOKEN or ANTHROPIC_API_KEY; empty with Token empty = keep existing
	Token     string
	PubKey    string
}

var tokenSafeRE = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// shq single-quotes s for a POSIX shell.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func renderBootstrap(d bootData) (string, error) {
	if d.Token != "" {
		if !tokenSafeRE.MatchString(d.Token) {
			return "", fmt.Errorf("credential contains unexpected characters")
		}
		if d.TokenVar != "CLAUDE_CODE_OAUTH_TOKEN" && d.TokenVar != "ANTHROPIC_API_KEY" {
			return "", fmt.Errorf("bad credential variable %q", d.TokenVar)
		}
	}
	if d.TSAuthKey != "" && !tokenSafeRE.MatchString(d.TSAuthKey) {
		return "", fmt.Errorf("tailscale auth key contains unexpected characters")
	}
	t, err := template.New("bootstrap").Funcs(template.FuncMap{"sh": shq}).Parse(bootstrapTmpl)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	if err := t.Execute(&sb, d); err != nil {
		return "", err
	}
	return sb.String(), nil
}

// stepLine is one parsed "STEP <name> <status> <detail>" line from the bootstrap script.
type stepLine struct {
	Name, Status, Detail string
}

func parseStep(line string) (stepLine, bool) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "STEP ") {
		return stepLine{}, false
	}
	parts := strings.SplitN(line[5:], " ", 3)
	if len(parts) < 2 || parts[0] == "" {
		return stepLine{}, false
	}
	s := stepLine{Name: parts[0], Status: parts[1]}
	if len(parts) == 3 {
		s.Detail = strings.TrimSpace(parts[2])
	}
	return s, true
}

var (
	ansiRE  = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07]*\x07`)
	tokenRE = regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]+`)
)

// extractToken returns the last token-looking string in out ("" if none).
func extractToken(out string) string {
	out = ansiRE.ReplaceAllString(out, "")
	var last string
	for _, m := range tokenRE.FindAllString(out, -1) {
		if len(m) >= 20 {
			last = m
		}
	}
	return last
}

// stepLabels maps script step names to checklist labels and failure hints.
var stepLabels = map[string]string{
	"board": "board", "packages": "packages", "user": "service user", "linger": "linger",
	"binary": "lidless binary", "credentials": "claude credentials on board", "qkey": "ssh key for lidless",
	"claude": "claude code", "sandbox": "sandbox", "sudoers": "self-upgrade rule", "go": "go toolchain",
	"git": "git identity", "config": "daemon config", "swap": "swap", "services": "ssh + mDNS",
	"headless": "headless mode", "wifi": "wifi auto-reconnect", "tailscale": "tailscale",
	"https": "https certificate access", "service": "lidless.service", "smoke": "claude -p smoke test",
}

var stepHints = map[string]string{
	"packages":  "the board needs internet; re-run `lidless setup`",
	"user":      "check `sudo useradd` works for the admin user",
	"claude":    "the board needs internet; re-run `lidless setup`",
	"sudoers":   "non-fatal; `lidless upgrade` will ask you to re-run `lidless setup`",
	"go":        "non-fatal; re-run `lidless setup` to retry",
	"swap":      "non-fatal; builds may run out of memory",
	"service":   "on the board: journalctl -u lidless -n 30",
	"tailscale": "re-run `lidless setup`; see docs/TROUBLESHOOTING.md",
	"smoke":     "see docs/TROUBLESHOOTING.md",
}
