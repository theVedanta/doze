package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

const appendPrompt = "You are running unattended in a throwaway git worktree on branch %s. When finished, `git add -A && git commit` your work with a conventional-commit message. This worktree is plain git (no .jj). Use git to commit here even if your global instructions prefer jj; do not run jj init. " +
	"By default do not push: when you finish, lidless pushes your branch and opens a draft PR. " +
	"But you are not limited to PRs: when the request asks you to merge, push to the main branch, release, publish or deploy, do it yourself and report exactly what you pushed or deployed " +
	"(e.g. `git fetch origin && git rebase origin/<default> && git push origin HEAD:<default>`, `gh pr merge`, or the project's deploy command such as vercel, wrangler, npm publish). " +
	"Never force-push a shared branch. " +
	"For JavaScript use pnpm (installed, faster) instead of npm: `pnpm install`, `pnpm run <script>`, `pnpm dlx` for npx. " +
	"In a repo that already uses another lockfile (package-lock.json or yarn.lock, no pnpm-lock.yaml), don't commit a pnpm-lock.yaml or delete its lockfile unless asked."

// selfUpdatePrompt tells a task how to ship a change to lidless itself (the daemon running it).
const selfUpdatePrompt = " This board runs lidless from %s. To deploy a change to lidless itself, push your commits to its default branch: when this task finishes, the board rebuilds lidless from that branch and restarts its daemon. Do not try to restart or reinstall lidless yourself (the sandbox cannot reach the daemon)."

// trailerPrompt is appended to the system prompt when config agent_trailer is on.
const trailerPrompt = " End every commit message with a blank line followed by this trailer line exactly: " + agentTrailer

// taskPath is the PATH tasks run with: $HOME/.local/bin first (node, gh, rg, uv ...).
func taskPath() string {
	p := os.Getenv("PATH")
	h, _ := os.UserHomeDir()
	if h == "" {
		return p
	}
	lb := filepath.Join(h, ".local", "bin")
	if p == "" {
		return lb
	}
	if p == lb || strings.HasPrefix(p, lb+string(os.PathListSeparator)) {
		return p // already first (daemon sets it at startup)
	}
	return lb + string(os.PathListSeparator) + p
}

func gitEnv() []string {
	return append(append(os.Environ(), identityEnv()...), "GIT_TERMINAL_PROMPT=0", "GH_PROMPT_DISABLED=1")
}

func unitName(id string) string { return "lidless-task-" + id }

// dispatch feeds the FIFO queue to at most max_concurrent concurrent runs.
func (d *Daemon) dispatch(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-d.queue:
			select {
			case d.sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			if !d.holdForGuard(ctx) { // budget / thermal / claude update: tasks stay queued
				<-d.sem
				return
			}
			d.runs.Add(1)
			go func() {
				defer d.runs.Done()
				defer func() { <-d.sem }()
				d.runTask(id)
			}()
		}
	}
}

func (d *Daemon) enqueue(id string) { d.queue <- id }

func (d *Daemon) fail(id, msg string) {
	now := time.Now()
	t, err := d.st.Mutate(id, func(t *proto.Task) {
		t.Status, t.Error, t.EndedAt = proto.StatusFailed, msg, &now
	})
	if err == nil {
		d.notify(t)
	}
}

// ensureWorktree creates worktrees/<id> on branch lidless/<id> (first run), or re-attaches
// the existing branch if the worktree was cleaned up before a follow-up.
func (d *Daemon) ensureWorktree(t proto.Task, p proto.Project) error {
	wt := d.worktree(t.ID)
	if _, err := os.Stat(filepath.Join(wt, ".git")); err == nil {
		_ = ensureExclude(wt)
		return nil
	}
	if _, err := gitT(p.Mirror, "rev-parse", "--verify", "--quiet", "refs/heads/"+t.Branch); err == nil {
		_, _ = gitT(p.Mirror, "worktree", "prune")
		if _, err = gitT(p.Mirror, "worktree", "add", wt, t.Branch); err != nil {
			return err
		}
		_ = ensureExclude(wt)
		return nil
	}
	if _, err := gitT(p.Mirror, "worktree", "add", "-b", t.Branch, wt, t.BaseSHA); err != nil {
		return err
	}
	_ = ensureExclude(wt)
	return nil
}

// effectivePrompt is the text to send to claude for this run: the latest follow-up
// (from the q_followup log marker) if there is one, else the task's original prompt.
// The DB keeps the original prompt.
func (d *Daemon) effectivePrompt(t proto.Task) string {
	if p := lastFollowupPrompt(d.logPath(t.ID)); p != "" {
		return p
	}
	return t.Prompt
}

func lastFollowupPrompt(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var p string
	for _, line := range bytes.Split(b, []byte("\n")) {
		if !bytes.Contains(line, []byte(`"type":"q_followup"`)) {
			continue
		}
		var m struct {
			Prompt string `json:"prompt"`
		}
		if json.Unmarshal(line, &m) == nil && m.Prompt != "" {
			p = m.Prompt
		}
	}
	return p
}

func (d *Daemon) claudeArgs(t proto.Task, resume string) []string {
	prompt := d.effectivePrompt(t)
	if strings.HasPrefix(prompt, "-") {
		prompt = " " + prompt // keep it positional, not a flag
	}
	// -p <prompt> comes first: --allowedTools is variadic and would swallow a later positional.
	args := []string{"-p", prompt, "--output-format", "stream-json", "--verbose",
		"--permission-mode", d.config().permissionMode(), "--allowedTools", d.allowedToolsFor(t.Project)}
	if d.config().MaxBudgetUSD > 0 {
		args = append(args, "--max-budget-usd", strconv.FormatFloat(d.config().MaxBudgetUSD, 'f', -1, 64))
	}
	if resume != "" {
		args = append(args, "--resume", resume)
	}
	sys := fmt.Sprintf(appendPrompt, t.Branch)
	if repo := d.config().SelfRepo; repo != "" {
		sys += fmt.Sprintf(selfUpdatePrompt, repo)
	}
	if d.config().trailerOn() {
		sys += trailerPrompt
	}
	return append(args, "--append-system-prompt", sys)
}

// startClaude launches claude. With systemd enabled it starts a transient user SERVICE
// (the daemon itself is a system service in system.slice, and the lidless user manager cannot
// adopt a process from there into a user scope, so --scope fails with EPERM). systemd-run
// returns immediately; the returned channel closes once the unit has finished (polled
// with systemctl). Stdout/stderr go straight to log.jsonl / stderr.log via
// StandardOutput=append: so the run survives a daemon restart; the daemon follows the file.
// Secrets are passed as --setenv=NAME (value copied from our env), never in argv.
// In direct mode claude is a child process in its own process group (pid > 0).
// stdin is /dev/null always: claude -p can hang on arm64 waiting for stdin EOF.
func (d *Daemon) startClaude(t proto.Task, useSystemd bool) (int, <-chan struct{}, *error, error) {
	args := d.claudeArgs(t, t.SessionID)
	logp, errp := d.logPath(t.ID), filepath.Join(d.taskDir(t.ID), "stderr.log")
	out, err := os.OpenFile(logp, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, nil, nil, err
	}
	defer out.Close()
	errf, err := os.OpenFile(errp, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, nil, nil, err
	}
	defer errf.Close()

	exited := make(chan struct{})
	var waitErr error

	if useSystemd {
		full := []string{"--user", "--unit=" + unitName(t.ID), "--collect", "--quiet",
			"-p", "MemoryMax=" + d.config().MemoryMax, "-p", "CPUQuota=" + d.config().CPUQuota,
			"-p", "WorkingDirectory=" + d.worktree(t.ID),
			"-p", "StandardInput=null",
			"-p", "StandardOutput=append:" + logp,
			"-p", "StandardError=append:" + errp,
			"-p", "KillMode=control-group"}
		for _, n := range []string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY"} {
			if os.Getenv(n) != "" {
				full = append(full, "--setenv="+n)
			}
		}
		full = append(full, "--setenv=DISABLE_AUTOUPDATER=1")
		for _, kv := range append(identityEnv(),
			"GIT_TERMINAL_PROMPT=0", "GH_PROMPT_DISABLED=1", "HOME="+os.Getenv("HOME"), "PATH="+taskPath(),
		) {
			full = append(full, "--setenv="+kv)
		}
		full = append(full, "--", d.config().ClaudeBin)
		full = append(full, args...)
		cmd := exec.Command("systemd-run", full...)
		cmd.Dir = d.worktree(t.ID)
		cmd.Env = append(gitEnv(), "DISABLE_AUTOUPDATER=1")
		cmd.Stderr = errf
		if err := cmd.Run(); err != nil {
			waitErr = err
			close(exited)
			return 0, exited, &waitErr, nil
		}
		go func() {
			defer close(exited)
			for serviceActive(t.ID) {
				time.Sleep(time.Second)
			}
			// After --collect the unit may be gone; then the result event is authoritative.
			o, _ := exec.Command("systemctl", "--user", "show", "-p", "ExecMainStatus", "--value", unitName(t.ID)+".service").Output()
			if n, err := strconv.Atoi(strings.TrimSpace(string(o))); err == nil && n != 0 {
				waitErr = fmt.Errorf("exit status %d", n)
			}
		}()
		return 0, exited, &waitErr, nil
	}

	cmd := exec.Command(d.config().ClaudeBin, args...)
	cmd.Dir = d.worktree(t.ID)
	cmd.Env = append(gitEnv(), "DISABLE_AUTOUPDATER=1", "PATH="+taskPath())
	cmd.Stdin = nil // /dev/null
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = out, errf
	if err := cmd.Start(); err != nil {
		return 0, nil, nil, err
	}
	go func() { waitErr = cmd.Wait(); close(exited) }()
	return cmd.Process.Pid, exited, &waitErr, nil
}

func fileSize(p string) int64 {
	if st, err := os.Stat(p); err == nil {
		return st.Size()
	}
	return 0
}

func tailFile(p string, n int) string {
	b, _ := os.ReadFile(p)
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return strings.TrimSpace(string(b))
}

func (d *Daemon) runTask(id string) {
	t, err := d.st.GetTask(id)
	if err != nil || t.Status != proto.StatusQueued {
		return // stopped while queued, or gone
	}
	d.reloadConfig()
	p, err := d.st.GetProject(t.Project)
	if err != nil {
		d.fail(id, err.Error())
		return
	}
	if err := os.MkdirAll(d.taskDir(id), 0o755); err != nil {
		d.fail(id, err.Error())
		return
	}
	if p, err = d.ensureMirror(p); err != nil { // evicted mirror: lazy re-clone
		d.fail(id, err.Error())
		return
	}
	if err := d.ensureSpace(context.Background(), float64(p.SizeMB)/1024); err != nil {
		d.fail(id, err.Error()) // fail() sends the ntfy notification
		return
	}
	if err := d.ensureWorktree(t, p); err != nil {
		d.fail(id, "worktree: "+err.Error())
		return
	}
	_ = os.WriteFile(filepath.Join(d.taskDir(id), "prompt.txt"), []byte(d.effectivePrompt(t)), 0o644)
	now := time.Now()
	t, _ = d.st.Mutate(id, func(t *proto.Task) {
		t.Status, t.StartedAt, t.EndedAt, t.Error = proto.StatusRunning, &now, nil, ""
	})

	var rs *runState
	var waitErr error
	var hung bool
	for attempt := 0; ; attempt++ {
		off := fileSize(d.logPath(id))
		useSD := d.useSystemd()
		pid, exited, werr, err := d.startClaude(t, useSD)
		if err != nil {
			d.fail(id, "start claude: "+err.Error())
			return
		}
		if pid > 0 {
			d.mu.Lock()
			d.pids[id] = pid
			d.mu.Unlock()
		}
		rs, hung = d.monitor(t, off, exited)
		d.mu.Lock()
		delete(d.pids, id)
		d.mu.Unlock()
		waitErr = *werr
		// systemd-run failing instantly (no bus etc.): drop to direct mode and retry once.
		if useSD && attempt == 0 && fileSize(d.logPath(id)) == off && rs.Result == nil && !hung &&
			strings.Contains(tailFile(filepath.Join(d.taskDir(id), "stderr.log"), 2000), "Failed to") {
			log.Printf("warning: systemd-run failed (%v); falling back to direct execution", waitErr)
			d.setSystemd(false)
			continue
		}
		break
	}
	exitMsg := ""
	if waitErr != nil {
		exitMsg = "claude exited: " + waitErr.Error()
		if tl := tailFile(filepath.Join(d.taskDir(id), "stderr.log"), 500); tl != "" {
			exitMsg += ": " + tl
		}
	}
	d.finish(id, rs, hung, exitMsg)
}

func (d *Daemon) useSystemd() bool  { d.mu.Lock(); defer d.mu.Unlock(); return d.systemd }
func (d *Daemon) setSystemd(v bool) { d.mu.Lock(); d.systemd = v; d.mu.Unlock() }

// monitor follows log.jsonl from off, feeding events, until exited closes.
// It enforces the no-output watchdog.
func (d *Daemon) monitor(t proto.Task, off int64, exited <-chan struct{}) (*runState, bool) {
	rs := &runState{}
	hang := time.Duration(d.config().HangMinutes) * time.Minute
	last := time.Now()
	hung := false
	f, err := os.Open(d.logPath(t.ID))
	if err != nil {
		<-exited
		return rs, false
	}
	defer f.Close()
	_, _ = f.Seek(off, io.SeekStart)
	var pending []byte
	buf := make([]byte, 64<<10)
	drain := func() bool {
		got := false
		for {
			n, _ := f.Read(buf)
			if n == 0 {
				return got
			}
			got = true
			pending = append(pending, buf[:n]...)
			for {
				i := bytes.IndexByte(pending, '\n')
				if i < 0 {
					break
				}
				if rs.feed(pending[:i]) {
					sid := rs.SessionID
					_, _ = d.st.Mutate(t.ID, func(x *proto.Task) { x.SessionID = sid })
				}
				pending = pending[i+1:]
			}
		}
	}
	for {
		if drain() {
			last = time.Now()
		}
		select {
		case <-exited:
			drain()
			if len(pending) > 0 {
				rs.feed(pending)
			}
			return rs, hung
		case <-time.After(200 * time.Millisecond):
		}
		if hang > 0 && !hung && time.Since(last) > hang {
			hung = true
			d.killTask(t.ID)
		}
	}
}

// killTask stops a running task: its systemd service, or the process group in direct mode.
func (d *Daemon) killTask(id string) {
	if d.useSystemd() {
		_ = exec.Command("systemctl", "--user", "stop", unitName(id)+".service").Run()
	}
	d.mu.Lock()
	pid := d.pids[id]
	d.mu.Unlock()
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		go func() {
			time.Sleep(10 * time.Second)
			d.mu.Lock()
			still := d.pids[id] == pid
			d.mu.Unlock()
			if still {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}()
	}
}

// finish auto-commits, counts commits and records the final task state.
func (d *Daemon) finish(id string, rs *runState, hung bool, exitMsg string) {
	d.mu.Lock()
	stopped := d.stopReq[id]
	delete(d.stopReq, id)
	d.mu.Unlock()

	t, _ := d.st.GetTask(id)
	commits, title := 0, ""
	if wt := d.worktree(id); dirExists(wt) {
		// `git add -A` only once the sandbox-stub excludes are in place.
		if exErr := ensureExclude(wt); exErr != nil {
			log.Printf("finish %s: exclude: %v (skipping auto-commit)", id, exErr)
		} else if out, _ := gitT(wt, "status", "--porcelain"); out != "" {
			if _, err := gitT(wt, "add", "-A"); err == nil {
				msg := []string{"commit", "-m", "chore(lidless): uncommitted changes from task " + id}
				if d.config().trailerOn() {
					msg = append(msg, "-m", agentTrailer)
				}
				_, _ = gitT(wt, msg...)
			}
		}
		if t.BaseSHA != "" {
			if n, err := gitT(wt, "rev-list", "--count", t.BaseSHA+"..HEAD"); err == nil {
				commits, _ = strconv.Atoi(n)
			}
			if commits > 0 {
				if subj, err := gitT(wt, "log", "--reverse", "--format=%s", t.BaseSHA+"..HEAD"); err == nil {
					if first, _, _ := strings.Cut(subj, "\n"); strings.TrimSpace(first) != "" && !strings.HasPrefix(first, "chore(lidless):") {
						title = proto.TitleFromCommit(first)
					}
				}
			}
		}
	}
	hangMsg := fmt.Sprintf("claude produced no output for %dm (possible arm64 hang)", d.config().HangMinutes)
	status, errMsg := finalStatus(rs, stopped, hung, hangMsg, exitMsg)
	// Record the run's outcome but keep the task running while publishing: followers
	// (lidless run -f, board_show, the web SSE) end on the terminal status, so the PR URL must be
	// in the row before status flips to done. publish is bounded by its own timeouts.
	t, err := d.st.Mutate(id, func(t *proto.Task) {
		t.Commits = commits
		if title != "" {
			t.Title = title
		}
		if rs.SessionID != "" {
			t.SessionID = rs.SessionID
		}
		if r := rs.Result; r != nil {
			t.CostUSD = r.TotalCostUSD // cumulative across --resume: replace, never add
			t.Turns = r.NumTurns
			t.Result = r.Result
			t.Denials = r.denials()
			t.Question = ""
			if status == proto.StatusNeedsInput {
				t.Question = proto.LastParagraph(r.Result)
			}
		}
	})
	if err != nil {
		log.Printf("finish %s: %v", id, err)
		return
	}
	if status == proto.StatusDone {
		pt := t
		pt.Status = proto.StatusDone
		d.publish(pt) // push the branch / open the PR; never fails the task
	}
	now := time.Now()
	t, err = d.st.Mutate(id, func(t *proto.Task) {
		t.Status, t.Error, t.EndedAt = status, errMsg, &now
	})
	go d.sweepTmp() // free RAM-backed /tmp caches once nothing runs
	if err != nil {
		log.Printf("finish %s: %v", id, err)
		return
	}
	d.notify(t)
	d.refreshSize(t.Project) // keep the cached size (disk eviction, status) fresh
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// reconcile runs at startup: re-queue queued tasks, re-attach to live services, fail the rest.
func (d *Daemon) reconcile() {
	running, _ := d.st.TasksByStatus(proto.StatusRunning)
	for _, t := range running {
		if d.useSystemd() && serviceActive(t.ID) {
			log.Printf("re-attaching to running task %s", t.ID)
			go d.reattach(t)
			continue
		}
		d.fail(t.ID, "daemon restarted")
	}
	queued, _ := d.st.TasksByStatus(proto.StatusQueued)
	for _, t := range queued {
		d.enqueue(t.ID)
	}
}

// serviceActive reports whether the task's transient unit is still running
// (inactive, failed and unknown all count as finished).
func serviceActive(id string) bool {
	out, _ := exec.Command("systemctl", "--user", "is-active", unitName(id)+".service").Output()
	switch strings.TrimSpace(string(out)) {
	case "active", "activating", "deactivating", "reloading":
		return true
	}
	return false
}

// lastRunOffset is the byte offset just after the last q_followup marker (start of the
// current run's output), or 0.
func lastRunOffset(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var off, pos int64
	for _, line := range bytes.SplitAfter(b, []byte("\n")) {
		pos += int64(len(line))
		if bytes.Contains(line, []byte(`"type":"q_followup"`)) {
			off = pos
		}
	}
	return off
}

func (d *Daemon) reattach(t proto.Task) {
	d.sem <- struct{}{}
	defer func() { <-d.sem }()
	exited := make(chan struct{})
	go func() {
		for serviceActive(t.ID) {
			time.Sleep(time.Second)
		}
		close(exited)
	}()
	rs, hung := d.monitor(t, lastRunOffset(d.logPath(t.ID)), exited)
	d.finish(t.ID, rs, hung, "")
}
