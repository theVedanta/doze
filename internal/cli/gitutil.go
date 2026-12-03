package cli

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/theVedanta/lidless/internal/proto"
	"github.com/theVedanta/lidless/internal/remote"
)

// normalizeRemote turns a git remote URL into host/owner/repo (shared with the daemon).
func normalizeRemote(u string) string { return proto.NormalizeRemote(u) }

func newTaskID() (string, error) {
	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// git runs git in dir (may be "") and returns trimmed stdout.
func git(dir string, env []string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		return strings.TrimSpace(out.String()), fmt.Errorf("git %s: %s", args[0], msg)
	}
	return strings.TrimSpace(out.String()), nil
}

func sshEnv() []string { return []string{"GIT_SSH_COMMAND=" + remote.GitSSHCommand()} }

// repoRoot returns the top of the git repo containing the cwd, or "".
func repoRoot() string {
	out, err := git("", nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return ""
	}
	return out
}

// repoRemoteKey returns the normalized remote key and a suggested project name.
func repoRemoteKey(root string) (key, name string) {
	base := filepath.Base(root)
	if u, err := git(root, nil, "remote", "get-url", "origin"); err == nil && u != "" {
		key = normalizeRemote(u)
		name = filepath.Base(key)
		return
	}
	return "local/" + base, base
}
