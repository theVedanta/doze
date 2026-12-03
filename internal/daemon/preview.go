package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

const (
	previewPortLo   = 8100
	previewPortHi   = 8199
	previewTTL      = 30 * time.Minute
	previewWait     = 90 * time.Second
	previewInstall  = 5 * time.Minute
	previewUnitBase = "q-preview-"
)

func previewUnit(id string) string  { return previewUnit0(id) + ".service" }
func previewUnit0(id string) string { return previewUnitBase + id }

// previewSpec is a detected dev command for a worktree.
type previewSpec struct {
	Cmd         string // base command, e.g. "pnpm run dev" or "make dev"
	PM          string // npm | pnpm | yarn | "" (not a package.json project)
	Kind        string // vite | next | make | custom | ""
	NeedInstall bool   // package.json project without node_modules
}

var (
	viteRe     = regexp.MustCompile(`\bvite\b`)
	nextRe     = regexp.MustCompile(`\bnext\b`)
	makeDevRe  = regexp.MustCompile(`(?m)^dev[ \t]*:`)
	makeRunRe  = regexp.MustCompile(`(?m)^run[ \t]*:`)
	installPMs = map[string]string{"npm": "install", "pnpm": "install", "yarn": "install"}
)

// detectPreview finds the command that serves the worktree dir: the project's override,
// else package.json scripts dev then start (package manager from the lockfile), else a
// Makefile dev or run target. ok=false when nothing is detectable.
func detectPreview(dir, override string) (previewSpec, bool) {
	if o := strings.TrimSpace(override); o != "" {
		return previewSpec{Cmd: o, Kind: "custom"}, true
	}
	if b, err := os.ReadFile(filepath.Join(dir, "package.json")); err == nil {
		var pkg struct {
			Scripts map[string]string `json:"scripts"`
		}
		if json.Unmarshal(b, &pkg) == nil {
			for _, name := range []string{"dev", "start"} {
				body, ok := pkg.Scripts[name]
				if !ok {
					continue
				}
				pm := "npm"
				switch {
				case isFile(filepath.Join(dir, "pnpm-lock.yaml")):
					pm = "pnpm"
				case isFile(filepath.Join(dir, "yarn.lock")):
					pm = "yarn"
				}
				s := previewSpec{Cmd: pm + " run " + name, PM: pm}
				switch {
				case viteRe.MatchString(body):
					s.Kind = "vite"
				case nextRe.MatchString(body):
					s.Kind = "next"
				}
				_, nmErr := os.Stat(filepath.Join(dir, "node_modules"))
				s.NeedInstall = nmErr != nil
				return s, true
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(dir, "Makefile")); err == nil {
		switch {
		case makeDevRe.Match(b):
			return previewSpec{Cmd: "make dev", Kind: "make"}, true
		case makeRunRe.Match(b):
			return previewSpec{Cmd: "make run", Kind: "make"}, true
		}
	}
	return previewSpec{}, false
}

// command is the full shell command with framework-friendly host/port arguments appended
// when the framework is known. HOST and PORT are always passed in the environment too.
func (s previewSpec) command(host string, port int) string {
	var args string
	switch s.Kind {
	case "vite":
		args = fmt.Sprintf("--host %s --port %d", host, port)
	case "next":
		args = fmt.Sprintf("-H %s -p %d", host, port)
	}
	if args == "" {
		return s.Cmd
	}
	if s.PM == "npm" {
		return s.Cmd + " -- " + args
	}
	return s.Cmd + " " + args
}

// pickPort returns the first port in [lo,hi] that is not skipped and can be bound on host.
func pickPort(host string, lo, hi int, skip func(int) bool) (int, error) {
	for p := lo; p <= hi; p++ {
		if skip != nil && skip(p) {
			continue
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(p)))
		if err != nil {
			continue
		}
		ln.Close()
		return p, nil
	}
	return 0, fmt.Errorf("no free port in %d-%d", lo, hi)
}

// livePreview is one running preview.
type livePreview struct {
	proto.Preview
	port   int
	host   string
	direct bool          // started without systemd
	pid    int           // process group leader (direct mode)
	exited chan struct{} // closed when the direct process exits
}

// previewState is the daemon's preview registry and its test seams.
type previewState struct {
	mu      sync.Mutex
	live    map[string]*livePreview
	host    string        // override of the bind host (tests)
	ttl     time.Duration // 0 = previewTTL
	wait    time.Duration // 0 = previewWait
	install time.Duration // 0 = previewInstall
	noInst  bool          // skip dependency install (tests)
}

func (p *previewState) ttlOr() time.Duration {
	if p.ttl > 0 {
		return p.ttl
	}
	return previewTTL
}

func (p *previewState) waitOr() time.Duration {
	if p.wait > 0 {
		return p.wait
	}
	return previewWait
}

// previewHost is the address previews bind to: the Tailscale IPv4 (like the web UI), or
// the host of --web-addr when given.
func (d *Daemon) previewHost() string {
	if d.prev.host != "" {
		return d.prev.host
	}
	if d.webAddr != "" {
		return hostOnly(d.webAddr)
	}
	return tailscaleIP()
}

// previewAvailable reports whether a finished task's worktree has a detectable dev command
// (used to offer the Preview button in notifications).
func (d *Daemon) previewAvailable(t proto.Task) bool {
	p, err := d.st.GetProject(t.Project)
	if err != nil {
		return false
	}
	wt := d.worktree(t.ID)
	if !dirExists(wt) {
		return false
	}
	_, ok := detectPreview(wt, p.PreviewCmd)
	return ok
}

func unitActive(name string) bool {
	out, _ := exec.Command("systemctl", "--user", "is-active", name).Output()
	switch strings.TrimSpace(string(out)) {
	case "active", "activating", "deactivating", "reloading":
		return true
	}
	return false
}

func tcpOpen(host string, port int) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// startPreview runs the project's dev command in the task's worktree and returns the URL
// once the port accepts connections.
func (d *Daemon) startPreview(ctx context.Context, id string) (proto.Preview, error) {
	t, err := d.st.GetTask(id)
	if err != nil {
		return proto.Preview{}, err
	}
	if t.Status == proto.StatusQueued {
		return proto.Preview{}, fmt.Errorf("task %s is queued; no worktree yet", id)
	}
	p, err := d.st.GetProject(t.Project)
	if err != nil {
		return proto.Preview{}, err
	}
	// Already running and serving: reuse it.
	d.prev.mu.Lock()
	if lp := d.prev.live[id]; lp != nil && time.Now().Before(lp.ExpiresAt) && tcpOpen(lp.host, lp.port) {
		pv := lp.Preview
		d.prev.mu.Unlock()
		return pv, nil
	}
	d.prev.mu.Unlock()

	wt, err := d.previewWorktree(t, p)
	if err != nil {
		return proto.Preview{}, err
	}
	spec, ok := detectPreview(wt, p.PreviewCmd)
	if !ok {
		return proto.Preview{}, fmt.Errorf("no dev command found for %s (package.json dev/start, Makefile dev/run); set one with: lidless projects set %s preview=\"<cmd>\"", t.Project, t.Project)
	}
	host := d.previewHost()
	if host == "" {
		return proto.Preview{}, errors.New("no Tailscale IPv4 found to bind the preview to")
	}
	if spec.NeedInstall && !d.prev.noInst {
		if err := d.previewInstall(ctx, t.ID, wt, spec.PM); err != nil {
			return proto.Preview{}, err
		}
	}
	d.stopPreview(id) // clear a stale unit/process (daemon restart, expired entry)

	d.prev.mu.Lock()
	if d.prev.live == nil {
		d.prev.live = map[string]*livePreview{}
	}
	port, err := pickPort(host, previewPortLo, previewPortHi, func(n int) bool {
		for _, o := range d.prev.live {
			if o.port == n {
				return true
			}
		}
		return false
	})
	if err != nil {
		d.prev.mu.Unlock()
		return proto.Preview{}, err
	}
	cmd := spec.command(host, port)
	lp := &livePreview{port: port, host: host, Preview: proto.Preview{
		ID: id, URL: "http://" + net.JoinHostPort(host, strconv.Itoa(port)), Cmd: cmd,
		ExpiresAt: time.Now().Add(d.prev.ttlOr())}}
	d.prev.live[id] = lp // reserves the port while we wait
	d.prev.mu.Unlock()

	if err := d.launchPreview(lp, wt); err != nil {
		d.dropPreview(id)
		return proto.Preview{}, err
	}
	if err := d.waitPreview(ctx, lp); err != nil {
		tail := tailFile(d.previewLog(id), 600)
		d.stopPreview(id)
		if tail != "" {
			err = fmt.Errorf("%w\n%s", err, tail)
		}
		return proto.Preview{}, err
	}
	return lp.Preview, nil
}

func (d *Daemon) previewLog(id string) string {
	return filepath.Join(d.taskDir(id), "preview.log")
}

// previewWorktree makes sure the task's worktree exists (recreating it from the task
// branch when it was cleaned or evicted) and returns its path.
func (d *Daemon) previewWorktree(t proto.Task, p proto.Project) (string, error) {
	l := d.projectLock(t.Project) // gc must not evict the worktree under us
	l.RLock()
	defer l.RUnlock()
	wt := d.worktree(t.ID)
	if _, err := os.Stat(filepath.Join(wt, ".git")); err == nil {
		return wt, nil
	}
	d.st.TouchProject(p.Name)
	var err error
	if p, err = d.ensureMirror(p); err != nil {
		return "", err
	}
	if err := os.MkdirAll(d.taskDir(t.ID), 0o755); err != nil {
		return "", err
	}
	if err := d.ensureWorktree(t, p); err != nil {
		return "", fmt.Errorf("recreate worktree: %w", err)
	}
	_, _ = d.st.Mutate(t.ID, func(x *proto.Task) { x.Cleaned = false })
	return wt, nil
}

// previewInstall runs the package manager's install in the worktree (5 min cap).
func (d *Daemon) previewInstall(ctx context.Context, id, wt, pm string) error {
	verb, ok := installPMs[pm]
	if !ok {
		return nil
	}
	to := d.prev.install
	if to <= 0 {
		to = previewInstall
	}
	ictx, cancel := context.WithTimeout(ctx, to)
	defer cancel()
	_ = os.MkdirAll(d.taskDir(id), 0o755)
	lf, err := os.OpenFile(filepath.Join(d.taskDir(id), "preview-install.log"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer lf.Close()
	cmd := exec.CommandContext(ictx, pm, verb)
	cmd.Dir = wt
	cmd.Env = append(gitEnv(), "PATH="+taskPath(), "CI=1")
	cmd.Stdout, cmd.Stderr = lf, lf
	cmd.WaitDelay = 5 * time.Second
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	if err := cmd.Run(); err != nil {
		if ictx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("%s %s timed out after %s", pm, verb, to)
		}
		return fmt.Errorf("%s %s failed: %v\n%s", pm, verb, err, tailFile(lf.Name(), 600))
	}
	return nil
}

// launchPreview starts the dev command as a transient user service (RuntimeMaxSec expires
// it), or as a process group with a kill timer when systemd is off.
func (d *Daemon) launchPreview(lp *livePreview, wt string) error {
	id := lp.ID
	logp := d.previewLog(id)
	_ = os.MkdirAll(filepath.Dir(logp), 0o755)
	_ = os.Remove(logp)
	env := []string{"HOST=" + lp.host, "PORT=" + strconv.Itoa(lp.port), "BROWSER=none"}
	ttl := d.prev.ttlOr()

	if d.useSystemd() {
		full := []string{"--user", "--unit=" + previewUnit0(id), "--collect", "--quiet",
			"-p", "MemoryMax=" + d.config().MemoryMax, "-p", "CPUQuota=" + d.config().CPUQuota,
			"-p", "WorkingDirectory=" + wt,
			"-p", "StandardInput=null",
			"-p", "StandardOutput=append:" + logp,
			"-p", "StandardError=append:" + logp,
			"-p", "KillMode=control-group",
			"-p", fmt.Sprintf("RuntimeMaxSec=%d", int(ttl.Seconds()))}
		for _, kv := range append(env, "HOME="+os.Getenv("HOME"), "PATH="+taskPath()) {
			full = append(full, "--setenv="+kv)
		}
		full = append(full, "--", "sh", "-c", lp.Cmd)
		out, err := exec.Command("systemd-run", full...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("systemd-run: %v: %s", err, strings.TrimSpace(string(out)))
		}
		return nil
	}

	lf, err := os.OpenFile(logp, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer lf.Close()
	cmd := exec.Command("sh", "-c", lp.Cmd)
	cmd.Dir = wt
	cmd.Env = append(gitEnv(), append(env, "PATH="+taskPath())...)
	cmd.Stdout, cmd.Stderr = lf, lf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	lp.direct, lp.pid, lp.exited = true, cmd.Process.Pid, make(chan struct{})
	go func() { _ = cmd.Wait(); close(lp.exited) }()
	pid, exited := lp.pid, lp.exited
	time.AfterFunc(ttl, func() {
		select {
		case <-exited:
		default:
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	})
	return nil
}

// waitPreview polls until the port accepts connections, the process dies, ctx ends or the
// wait budget (90s) runs out.
func (d *Daemon) waitPreview(ctx context.Context, lp *livePreview) error {
	deadline := time.Now().Add(d.prev.waitOr())
	for {
		if tcpOpen(lp.host, lp.port) {
			return nil
		}
		dead := false
		if lp.direct {
			select {
			case <-lp.exited:
				dead = true
			default:
			}
		} else {
			dead = !unitActive(previewUnit(lp.ID))
		}
		if dead {
			return errors.New("preview command exited before it started listening")
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("preview did not listen on port %d within %s", lp.port, d.prev.waitOr())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (d *Daemon) dropPreview(id string) {
	d.prev.mu.Lock()
	delete(d.prev.live, id)
	d.prev.mu.Unlock()
}

// stopPreview stops the preview of task id (service and/or process group). It is a no-op
// when none is running.
func (d *Daemon) stopPreview(id string) {
	d.prev.mu.Lock()
	lp := d.prev.live[id]
	delete(d.prev.live, id)
	d.prev.mu.Unlock()
	if d.useSystemd() {
		_ = exec.Command("systemctl", "--user", "stop", previewUnit(id)).Run()
	}
	if lp != nil && lp.direct && lp.pid > 0 {
		_ = syscall.Kill(-lp.pid, syscall.SIGTERM)
		go func(pid int, exited chan struct{}) {
			select {
			case <-exited:
			case <-time.After(5 * time.Second):
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}(lp.pid, lp.exited)
	}
}

// previewOp handles preview.start / preview.stop.
func (d *Daemon) previewOp(ctx context.Context, req proto.Request) (*proto.Preview, error) {
	id := firstNonEmpty(req.ID, req.TaskID)
	if id == "" {
		return nil, errors.New("task id required")
	}
	if _, err := d.st.GetTask(id); err != nil {
		return nil, err
	}
	switch req.Op {
	case "preview.stop":
		d.stopPreview(id)
		return nil, nil
	}
	pv, err := d.startPreview(ctx, id)
	if err != nil {
		log.Printf("preview %s: %v", id, err)
		return nil, err
	}
	return &pv, nil
}
