package daemon

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

// git runs git with args in dir ("" = inherit) and returns trimmed stdout.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	cmd.WaitDelay = 5 * time.Second
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return strings.TrimSpace(out.String()), fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return strings.TrimSpace(out.String()), nil
}

func gitT(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	return git(ctx, dir, args...)
}

// normalizeRemote turns clone URLs into host/path form (shared with the CLI).
func normalizeRemote(u string) string { return proto.NormalizeRemote(u) }

// baseName derives a project name from a URL or path.
func baseName(u string) string {
	u = strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(u), "/"), ".git")
	if i := strings.LastIndexAny(u, "/:"); i >= 0 {
		u = u[i+1:]
	}
	return u
}

// gitRaw is like git but returns stdout untrimmed.
func gitRaw(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	cmd.WaitDelay = 5 * time.Second
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

const (
	excludeBegin = "# >>> lidless sandbox stubs (managed by q; do not edit) >>>"
	excludeEnd   = "# <<< lidless sandbox stubs <<<"
)

// sandboxStubs are the empty files/dirs bwrap leaves in the worktree (observed on the board
// in task 37cb0d: .bash_profile .bashrc .claude/ .gitconfig .gitmodules .idea .mcp.json
// .profile .ripgreprc .vscode .zprofile .zshrc) plus common siblings. No trailing slashes:
// .idea/.vscode show up as empty files, and a slashless pattern matches both. .gitignore and
// .github are deliberately NOT here. Only untracked files are affected.
var sandboxStubs = []string{"/.bashrc", "/.bash_profile", "/.bash_logout", "/.profile", "/.zshrc",
	"/.zprofile", "/.gitconfig", "/.gitmodules", "/.gitmodules-sandbox", "/.claude", "/.mcp.json",
	"/.ripgreprc", "/.idea", "/.vscode"}

// ensureExclude makes sure the shared info/exclude of the worktree's repository holds the
// marked block of sandboxStubs. Idempotent; the block is rewritten if its content changed.
func ensureExclude(wt string) error {
	common, err := gitT(wt, "rev-parse", "--git-common-dir")
	if err != nil {
		return err
	}
	if !filepath.IsAbs(common) {
		common = filepath.Join(wt, common)
	}
	path := filepath.Join(common, "info", "exclude")
	cur, _ := os.ReadFile(path)
	block := excludeBegin + "\n" + strings.Join(sandboxStubs, "\n") + "\n" + excludeEnd + "\n"
	s := string(cur)
	if i := strings.Index(s, excludeBegin); i >= 0 {
		if j := strings.Index(s[i:], excludeEnd); j >= 0 {
			end := i + j + len(excludeEnd)
			if end < len(s) && s[end] == '\n' {
				end++
			}
			if s[i:end] == block {
				return nil
			}
			s = s[:i] + s[end:]
		}
	}
	if s != "" && !strings.HasSuffix(s, "\n") {
		s += "\n"
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(s+block), 0o644)
}
