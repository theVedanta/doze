package cli

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/theVedanta/lidless/internal/proto"
	"github.com/theVedanta/lidless/internal/remote"
)

const authUsage = `usage:
  lidless auth push [--token-stdin] [--host H]   copy this laptop's gh login + git identity to the board
  lidless auth login                             log in to GitHub on the board itself (device code)
  lidless auth status                            show the board's gh account, git/jj identity, credential helper
`

var hostRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)

// boardPath makes ~/.local/bin (gh, jj, ...) visible to non-login ssh shells.
const boardPath = `export PATH="$HOME/.local/bin:$PATH"; `

// repoOriginURL is the https-normalized origin of the repo at root, or "" when it has no
// remote the board could use (local-only project).
func repoOriginURL(root string) string {
	u, err := git(root, nil, "remote", "get-url", "origin")
	if err != nil {
		return ""
	}
	return proto.HTTPSOrigin(u)
}

func cmdAuth(args []string) error {
	if len(args) == 0 {
		fmt.Print(authUsage)
		return errors.New("missing auth command")
	}
	switch args[0] {
	case "push":
		return cmdAuthPush(args[1:])
	case "login":
		return cmdAuthLogin()
	case "status":
		return cmdAuthStatus()
	}
	fmt.Print(authUsage)
	return fmt.Errorf("unknown auth command %q", args[0])
}

// boardRun runs script on the board as the daemon user, feeding stdin. Returns combined
// output (never contains the token: it travels only on stdin).
func boardRun(cfg *remote.Config, script, stdin string) (string, error) {
	cmd := remote.SSH(cfg.User, cfg.Host, false, boardPath+script)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

func indentLines(s string) string {
	return indent(strings.TrimSpace(s), "  ")
}

func cmdAuthPush(args []string) error {
	fs := flag.NewFlagSet("auth push", flag.ContinueOnError)
	tokenStdin := fs.Bool("token-stdin", false, "")
	host := fs.String("host", "github.com", "")
	if _, err := parseFlags(fs, args); err != nil {
		return err
	}
	if !hostRe.MatchString(*host) {
		return fmt.Errorf("invalid host %q", *host)
	}
	cfg, err := load()
	if err != nil {
		return err
	}
	color := colorEnabled()
	isGH := strings.EqualFold(*host, "github.com")

	var token string
	if *tokenStdin {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<16))
		if err != nil {
			return err
		}
		token = strings.TrimSpace(string(b))
		if token == "" {
			return errors.New("empty token on stdin")
		}
	} else {
		if !isGH {
			return fmt.Errorf("for %s pass a token: echo $TOKEN | lidless auth push --host %s --token-stdin", *host, *host)
		}
		out, err := exec.Command("gh", "auth", "token", "--hostname", "github.com").Output()
		token = strings.TrimSpace(string(out))
		if err != nil || token == "" {
			return errors.New("gh is not logged in on this laptop; run `gh auth login`, or `lidless auth login` to log in on the board, or pipe a token: lidless auth push --token-stdin")
		}
	}

	// 1. credentials
	if isGH {
		if err := ghLogin(cfg, token); err != nil {
			return err
		}
		fmt.Println("✓ gh logged in on the board; git credential helper set up")
	} else {
		line := (&url.URL{Scheme: "https", User: url.UserPassword("oauth2", token), Host: *host}).String()
		script := `umask 077; IFS= read -r line; f="$HOME/.git-credentials"; touch "$f"; ` +
			`grep -v '@` + strings.ReplaceAll(*host, ".", `\.`) + `$' "$f" > "$f.new"; printf '%s\n' "$line" >> "$f.new"; mv "$f.new" "$f"; chmod 600 "$f"; ` +
			`git config --global --get-all credential.helper | grep -qx store || git config --global --add credential.helper store`
		if out, err := boardRun(cfg, script, line+"\n"); err != nil {
			return fmt.Errorf("storing credentials on the board failed: %s", firstNonEmptyStr(out, err.Error()))
		}
		fmt.Printf("✓ token for %s stored on the board (git-credential-store, mode 600). Pushes only: PRs are GitHub-only for now.\n", *host)
	}

	// 2. git + jj identity, copied from the laptop's global git config
	name, _ := git("", nil, "config", "--global", "user.name")
	email, _ := git("", nil, "config", "--global", "user.email")
	if name == "" || email == "" {
		fmt.Fprintln(os.Stderr, paint(color, cYellow, "warning: laptop has no global git user.name/user.email; board commits stay authored by \"lidless agent\""))
	} else {
		if err := pushIdentity(cfg, name, email); err != nil {
			return err
		}
		fmt.Printf("✓ git and jj identity on the board: %s <%s>\n", name, email)
	}
	if sign, _ := git("", nil, "config", "--global", "commit.gpgsign"); strings.EqualFold(sign, "true") {
		fmt.Fprintln(os.Stderr, paint(color, cYellow, "warning: your laptop signs commits (commit.gpgsign=true); signing is not supported on the board yet, so its commits are unsigned"))
	}

	// 3. verify
	if isGH {
		out, err := boardRun(cfg, `gh auth status 2>&1`, "")
		fmt.Println(paint(color, cDim, indentLines(out)))
		if err != nil {
			return errors.New("gh auth status failed on the board after login")
		}
		if resp, err := cfg.Call(proto.Request{Op: "projects.ls"}); err == nil {
			for _, p := range resp.Projects {
				if strings.HasPrefix(p.Origin, "https://github.com/") && regexp.MustCompile(`^https://github\.com/[A-Za-z0-9._/-]+$`).MatchString(p.Origin) {
					o, err := boardRun(cfg, "GIT_TERMINAL_PROMPT=0 git ls-remote '"+p.Origin+"' HEAD", "")
					if err != nil {
						return fmt.Errorf("git ls-remote %s failed on the board: %s", p.Origin, o)
					}
					fmt.Printf("✓ board can reach %s (project %s)\n", p.Origin, p.Name)
					break
				}
			}
		}
		if !*tokenStdin {
			fmt.Fprintln(os.Stderr, paint(color, cYellow, "warning: the board now holds your laptop's full gh OAuth token (see scopes above, typically repo + workflow), so anything running there can act as you on GitHub.\n"+
				"         For least privilege create a fine-grained PAT limited to chosen repos and run: echo $PAT | lidless auth push --token-stdin"))
		}
	}
	return nil
}

// ghLogin logs the board's gh in with token (stdin only) and makes git use it.
func ghLogin(cfg *remote.Config, token string) error {
	script := `command -v gh >/dev/null || { echo "gh is not installed on the board" >&2; exit 127; }; ` +
		`gh auth login --with-token --hostname github.com && gh auth setup-git --hostname github.com`
	if out, err := boardRun(cfg, script, token+"\n"); err != nil {
		return fmt.Errorf("board gh login failed: %s", firstNonEmptyStr(out, err.Error()))
	}
	return nil
}

// pushIdentity sets the board's git (and jj) author to name <email>.
func pushIdentity(cfg *remote.Config, name, email string) error {
	script := `IFS= read -r n; IFS= read -r e; git config --global user.name "$n" && git config --global user.email "$e" || exit 1; ` +
		`if command -v jj >/dev/null 2>&1; then jj config set --user user.name "$n" && jj config set --user user.email "$e" || exit 1; ` +
		`[ "$(jj config get git.subprocess 2>/dev/null)" = false ] && jj config set --user git.subprocess true; fi; true`
	if out, err := boardRun(cfg, script, name+"\n"+email+"\n"); err != nil {
		return fmt.Errorf("setting identity on the board failed: %s", firstNonEmptyStr(out, err.Error()))
	}
	return nil
}

// setupGitHub is setup's GitHub hook: gh login with the laptop's token, plus the laptop's
// git identity when it has one. Returns the GitHub login the board now acts as.
func setupGitHub(cfg *remote.Config, token string) (string, error) {
	if err := ghLogin(cfg, token); err != nil {
		return "", err
	}
	name, _ := git("", nil, "config", "--global", "user.name")
	email, _ := git("", nil, "config", "--global", "user.email")
	if name != "" && email != "" {
		if err := pushIdentity(cfg, name, email); err != nil {
			return "", err
		}
	}
	login, err := boardRun(cfg, `gh api user --jq .login`, "")
	if err != nil || login == "" {
		return "your GitHub account", nil
	}
	return firstLine(login), nil
}

func cmdAuthLogin() error {
	cfg, err := load()
	if err != nil {
		return err
	}
	fmt.Println("logging in to GitHub on the board (device-code flow; open the URL on any device)...")
	cmd := remote.SSH(cfg.User, cfg.Host, true, boardPath+`gh auth login --web --git-protocol https && gh auth setup-git --hostname github.com`)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("board login failed: %w", err)
	}
	return nil
}

func cmdAuthStatus() error {
	cfg, err := load()
	if err != nil {
		return err
	}
	resp, err := cfg.Call(proto.Request{Op: "auth.status"})
	if err != nil {
		return err
	}
	if resp.Auth == nil {
		return errors.New("empty auth status")
	}
	fmt.Print(formatAuth(resp.Auth, colorEnabled()))
	return nil
}

func formatAuth(a *proto.AuthInfo, color bool) string {
	var b strings.Builder
	row := func(k, v string) { fmt.Fprintf(&b, "%s  %s\n", pad(k, 8), v) }
	if a.GHUser == "" {
		row("github", paint(color, cYellow, "not logged in; run lidless auth push (or lidless auth login)"))
	} else {
		sc := "no scopes reported"
		if len(a.GHScopes) > 0 {
			sc = strings.Join(a.GHScopes, ", ")
		}
		row("github", a.GHUser+"  scopes: "+sc)
	}
	ident := func(n, e string) string {
		if n == "" && e == "" {
			return paint(color, cDim, "not set")
		}
		return n + " <" + e + ">"
	}
	row("git", ident(a.GitName, a.GitEmail))
	row("jj", ident(a.JJName, a.JJEmail))
	if a.CredHelper == "" {
		row("helper", paint(color, cDim, "none"))
	} else {
		row("helper", a.CredHelper)
	}
	return b.String()
}
