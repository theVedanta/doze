// Package remote holds the laptop-side config and the SSH transport to the board.
package remote

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/your-org/lidless/internal/proto"
)

// BoardHome is the daemon user's home on the board.
const BoardHome = "/home/arduino/lidless"

// BoardDataDir is $HOME/.q for the daemon user.
const BoardDataDir = BoardHome + "/.q"

type Config struct {
	Host      string `json:"host"`       // e.g. uno-q.local, raspberrypi.local or 100.x.y.z
	User      string `json:"user"`       // daemon user, "lidless"
	AdminUser string `json:"admin_user"` // "arduino"
	NtfyTopic string `json:"ntfy_topic,omitempty"`
	WebURL    string `json:"web_url,omitempty"`
}

func Dir() string {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".lidless")
}

func configPath() string { return filepath.Join(Dir(), "config.json") }

func Load() (*Config, error) {
	b, err := os.ReadFile(configPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no board configured: run `lidless setup` first")
	}
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	if c.User == "" {
		c.User = "lidless"
	}
	if c.AdminUser == "" {
		c.AdminUser = "arduino"
	}
	if h := os.Getenv("LIDLESS_HOST"); h != "" {
		c.Host = h
	}
	return &c, nil
}

func (c *Config) Save() error {
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return os.WriteFile(configPath(), b, 0o600)
}

// SSHOpts are the common multiplexing options.
func SSHOpts() []string {
	_ = os.MkdirAll(Dir(), 0o700)
	return []string{
		"-o", "BatchMode=yes",
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + filepath.Join(Dir(), "cm-%C"),
		"-o", "ControlPersist=120s",
		"-o", "ServerAliveInterval=15",
		"-o", "ConnectTimeout=10",
		"-o", "StrictHostKeyChecking=accept-new",
	}
}

// SSH builds an ssh command to user@host running remoteCmd.
func SSH(user, host string, tty bool, remoteCmd ...string) *exec.Cmd {
	args := SSHOpts()
	if tty {
		args = append(args, "-t")
	}
	args = append(args, user+"@"+host, "--")
	args = append(args, remoteCmd...)
	return exec.Command("ssh", args...)
}

// GitSSHCommand is exported as GIT_SSH_COMMAND so git reuses the same master connection.
func GitSSHCommand() string {
	return "ssh " + strings.Join(SSHOpts(), " ")
}

// MirrorURL returns the git URL of a project's bare mirror on the board.
func (c *Config) MirrorURL(project string) string {
	return fmt.Sprintf("ssh://%s@%s%s/mirrors/%s.git", c.User, c.Host, BoardDataDir, project)
}

// Stream sends req to the board daemon and calls fn for each response frame.
// fn returning a non-nil error stops the stream.
func (c *Config) Stream(req proto.Request, fn func(proto.Response) error) error {
	cmd := SSH(c.User, c.Host, false, "/usr/local/bin/lidless", "rpc")
	body, _ := json.Marshal(req)
	cmd.Stdin = bytes.NewReader(body)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	var fnErr error
	for sc.Scan() {
		var r proto.Response
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			continue
		}
		MarkOK() // the daemon answered: the board is reachable
		if !r.OK && r.Error != "" {
			fnErr = errors.New(r.Error)
			break
		}
		if fnErr = fn(r); fnErr != nil {
			break
		}
		if r.Done {
			break
		}
	}
	if fnErr == nil && sc.Err() != nil {
		fnErr = fmt.Errorf("reading daemon response: %w", sc.Err())
	}
	if fnErr != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return fnErr
	}
	_, _ = io.Copy(io.Discard, out)
	if err := cmd.Wait(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("board unreachable (%s@%s): %s", c.User, c.Host, msg)
	}
	return nil
}

// Call sends req and returns the first (only) response frame.
func (c *Config) Call(req proto.Request) (*proto.Response, error) {
	var got *proto.Response
	err := c.Stream(req, func(r proto.Response) error {
		got = &r
		return io.EOF
	})
	if err == io.EOF {
		err = nil
	}
	if err != nil {
		return nil, err
	}
	if got == nil {
		return nil, fmt.Errorf("empty response from daemon")
	}
	return got, nil
}
