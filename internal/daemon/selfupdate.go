package daemon

// Self-update: the board rebuilds lidless from its own GitHub repo (config self_repo) and
// restarts into it, so a board task that changes lidless can ship it without the laptop.
// Building needs Go on the board (~/.local/bin/go); installing uses the same sudo rule
// as `lidless upgrade` from the laptop. Running tasks survive the restart (they run in their
// own systemd units and are re-adopted).

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

const selfUpgradeName = "lidless-upgrade" // matches the sudoers rule written by bootstrap

var selfUpdateMu sync.Mutex

// SelfUpdateResult is what POST /api/self-update returns.
type SelfUpdateResult struct {
	From     string `json:"from"`
	To       string `json:"to"`
	Repo     string `json:"repo"`
	Commit   string `json:"commit"`
	Restart  bool   `json:"restart"`
	UpToDate bool   `json:"up_to_date,omitempty"`
}

// selfRestart installs <data>/lidless-upgrade and restarts the service; swapped in tests.
var selfRestart = func(bin string) error {
	inst := exec.Command("sudo", "-n", "/usr/bin/install", "-m", "0755", bin, "/usr/local/bin/lidless")
	if out, err := inst.CombinedOutput(); err != nil {
		return fmt.Errorf("install: %s", firstLine(string(out), err))
	}
	// systemd queues the restart job; this process is stopped as part of it.
	rs := exec.Command("sudo", "-n", "/usr/bin/systemctl", "restart", "lidless")
	if err := rs.Start(); err != nil {
		return fmt.Errorf("restart: %w", err)
	}
	go func() { _ = rs.Wait() }()
	return nil
}

// selfUpdate fetches the default branch of self_repo, builds lidless for this machine and,
// unless it is the running version already (or force), installs it and restarts.
func (d *Daemon) selfUpdate(ctx context.Context, force bool) (SelfUpdateResult, error) {
	if !selfUpdateMu.TryLock() {
		return SelfUpdateResult{}, errors.New("a self-update is already running")
	}
	defer selfUpdateMu.Unlock()
	repo := proto.HTTPSOrigin(d.config().SelfRepo)
	res := SelfUpdateResult{From: proto.Version, Repo: repo}
	if repo == "" {
		return res, errors.New("self_repo is not set in the board config (e.g. https://github.com/<you>/q.git)")
	}
	src := filepath.Join(d.dir, "self-src")
	if _, err := os.Stat(filepath.Join(src, ".git")); err != nil {
		_ = os.RemoveAll(src)
		if out, err := runGH(ctx, "", "", "git", "clone", "--depth", "50", repo, src); err != nil {
			return res, fmt.Errorf("clone %s: %s", repo, firstLine(out, err))
		}
	} else {
		if _, err := netGit(3*time.Minute, src, "remote", "set-url", "origin", repo); err != nil {
			return res, err
		}
		if _, err := netGit(3*time.Minute, src, "fetch", "--depth", "50", "origin", "HEAD"); err != nil {
			return res, err
		}
		if _, err := gitT(src, "reset", "--hard", "FETCH_HEAD"); err != nil {
			return res, err
		}
	}
	sha, err := gitT(src, "rev-parse", "--short=12", "HEAD")
	if err != nil {
		return res, err
	}
	res.Commit, res.To = sha, sha
	if !force && sha == proto.Version {
		res.UpToDate = true
		return res, nil
	}
	goBin, err := findGo()
	if err != nil {
		return res, err
	}
	out := filepath.Join(d.dir, selfUpgradeName)
	bctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(bctx, goBin, "build", "-trimpath",
		"-ldflags", "-s -w -X github.com/theVedanta/lidless/internal/proto.Version="+sha,
		"-o", out+".new", "./cmd/lidless")
	cmd.Dir = src
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "PATH="+taskPath())
	if b, err := cmd.CombinedOutput(); err != nil {
		return res, fmt.Errorf("go build: %s", firstLine(string(b), err))
	}
	if err := os.Rename(out+".new", out); err != nil {
		return res, err
	}
	log.Printf("self-update: built %s from %s; installing and restarting", sha, repo)
	if err := selfRestart(out); err != nil {
		return res, err
	}
	res.Restart = true
	return res, nil
}

// findGo is go on the task PATH (~/.local/bin first), else the standard install.
func findGo() (string, error) {
	for _, dir := range strings.Split(taskPath(), string(os.PathListSeparator)) {
		if p := filepath.Join(dir, "go"); isExec(p) {
			return p, nil
		}
	}
	for _, p := range []string{"/usr/local/go/bin/go", "/usr/lib/go/bin/go"} {
		if isExec(p) {
			return p, nil
		}
	}
	return "", errors.New("go is not installed on the board (expected ~/.local/bin/go)")
}

func isExec(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && st.Mode()&0o111 != 0
}

// isSelfProject reports whether p is the repo lidless itself is built from (config self_repo).
func (d *Daemon) isSelfProject(p proto.Project) bool {
	self := proto.NormalizeRemote(d.config().SelfRepo)
	return self != "" && (proto.NormalizeRemote(p.Origin) == self || proto.NormalizeRemote(p.Remote) == self)
}

// selfUpdateAfterTask ships a task's change to lidless: it waits for the task row to be final
// (so the restart never interrupts its bookkeeping), then rebuilds and restarts.
var selfUpdateAfterTaskDelay = 5 * time.Second

func (d *Daemon) selfUpdateAfterTask(id string) {
	time.Sleep(selfUpdateAfterTaskDelay)
	res, err := d.selfUpdate(context.Background(), false)
	switch {
	case err != nil:
		log.Printf("self-update after %s: %v", id, err)
		d.notifyText("lidless: self-update failed", fmt.Sprintf("Task %s pushed to main, but the board could not update itself: %v", id, err), "warning")
	case res.Restart:
		log.Printf("self-update after %s: restarting into %s", id, res.To)
	}
}
