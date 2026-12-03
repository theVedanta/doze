package daemon

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

// agentTrailer is appended to every commit made on the board (config agent_trailer).
const agentTrailer = "Co-authored-by: lidless <agent@lidless.invalid>"

const (
	fallbackName  = "lidless agent"
	fallbackEmail = "agent@lidless.invalid"
)

func (c Config) trailerOn() bool { return c.AgentTrailer == nil || *c.AgentTrailer }

var idCache struct {
	sync.Mutex
	at          time.Time
	name, email string
}

// runPlain runs a command with the daemon's own environment plus extra, never with the
// identity override (so it can be used to read the identity itself). Returns trimmed stdout.
func runPlain(ctx context.Context, dir string, extra []string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), extra...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

func globalGitConfig(key string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "config", "--global", "--get", key)
	cmd.Env = os.Environ()
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// identity returns the git author identity for the board: the service user's global git config
// (copied from the laptop by `lidless auth push`), or "lidless agent" when that is not set.
// Cached briefly; gitEnv is called for every git invocation.
func identity() (name, email string) {
	idCache.Lock()
	defer idCache.Unlock()
	if time.Since(idCache.at) > 15*time.Second || idCache.at.IsZero() {
		idCache.name, idCache.email = globalGitConfig("user.name"), globalGitConfig("user.email")
		idCache.at = time.Now()
	}
	name, email = idCache.name, idCache.email
	if name == "" || email == "" {
		return fallbackName, fallbackEmail
	}
	return name, email
}

// identityEnv is the GIT_AUTHOR/COMMITTER environment. With a configured global identity it
// is that identity (passed explicitly because the task sandbox may hide ~/.gitconfig);
// otherwise "lidless agent".
func identityEnv() []string {
	n, e := identity()
	return []string{"GIT_AUTHOR_NAME=" + n, "GIT_AUTHOR_EMAIL=" + e,
		"GIT_COMMITTER_NAME=" + n, "GIT_COMMITTER_EMAIL=" + e}
}

// ghEnv is the environment for gh and git network calls made by the daemon: gh keeps its
// config in $HOME/.config/gh (HOME is the service user's home), and must never prompt.
func ghEnv() []string {
	env := append(identityEnv(), "GH_PROMPT_DISABLED=1", "GIT_TERMINAL_PROMPT=0", "NO_COLOR=1")
	if h := os.Getenv("HOME"); h != "" {
		env = append(env, "HOME="+h)
	}
	return append(env, "PATH="+taskPath())
}

// runGH runs gh (or any tool) with ghEnv and optional stdin; returns combined output.
func runGH(ctx context.Context, dir, stdin string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), ghEnv()...)
	// git spawns helpers (git-remote-https, credential helpers) that inherit our output
	// pipe; without WaitDelay a timed-out push could still block Run on the open pipe.
	cmd.WaitDelay = 5 * time.Second
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

var (
	ghUserRe   = regexp.MustCompile(`(?i)account\s+(\S+)`)
	ghScopesRe = regexp.MustCompile(`(?i)token scopes:\s*(.*)`)
)

// parseGHStatus extracts the account and token scopes from `gh auth status` output.
func parseGHStatus(out string) (user string, scopes []string) {
	for _, line := range strings.Split(out, "\n") {
		if user == "" && strings.Contains(line, "Logged in to") {
			if m := ghUserRe.FindStringSubmatch(line); m != nil {
				user = strings.Trim(m[1], "()")
			}
		}
		if m := ghScopesRe.FindStringSubmatch(line); m != nil {
			for _, s := range strings.Split(m[1], ",") {
				if s = strings.Trim(strings.TrimSpace(s), "'\""); s != "" && s != "none" {
					scopes = append(scopes, s)
				}
			}
		}
	}
	return
}

// authInfo reports the board's logins and identities. It never includes tokens.
func (d *Daemon) authInfo(ctx context.Context) proto.AuthInfo {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var a proto.AuthInfo
	if out, err := runGH(ctx, "", "", "gh", "auth", "status"); err == nil || strings.Contains(out, "Logged in") {
		a.GHUser, a.GHScopes = parseGHStatus(out)
	}
	a.GitName = globalGitConfig("user.name")
	a.GitEmail = globalGitConfig("user.email")
	if out, err := runGH(ctx, "", "", "jj", "config", "get", "user.name"); err == nil {
		a.JJName = out
	}
	if out, err := runGH(ctx, "", "", "jj", "config", "get", "user.email"); err == nil {
		a.JJEmail = out
	}
	ccx, cc := context.WithTimeout(ctx, 10*time.Second)
	defer cc()
	if out, err := runPlain(ccx, "", nil, "git", "config", "--global", "--get-regexp", `^credential\..*helper$`); err == nil {
		var hs []string
		for _, l := range strings.Split(out, "\n") {
			if f := strings.Fields(l); len(f) > 1 { // skip the empty reset entries gh adds
				scope := strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(f[0], "credential."), "helper"), ".")
				if scope == "" {
					scope = "*"
				}
				hs = append(hs, scope+": "+strings.Join(f[1:], " "))
			}
		}
		a.CredHelper = strings.Join(hs, "; ")
	}
	return a
}
