package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

const (
	defaultClaudeInstallCmd = "curl -fsSL https://claude.ai/install.sh | bash -s latest"
	// defaultClaudeLatestURL is the release channel the official installer reads; its
	// /latest object is the newest version string.
	defaultClaudeLatestURL = "https://downloads.claude.ai/claude-code-releases"
)

// Tunables (vars so tests can shorten them).
var (
	updateDrainTimeout = 10 * time.Minute
	updateSmokeTimeout = 90 * time.Second
	updateInstallLimit = 5 * time.Minute
	updateFirstCheck   = time.Minute
)

type updState struct{ mu sync.Mutex } // serialises claude.update runs

var versionRe = regexp.MustCompile(`\d+(\.\d+)+`)

// parseClaudeVersion extracts "2.1.7" from "2.1.7 (Claude Code)".
func parseClaudeVersion(s string) string { return versionRe.FindString(s) }

// versionLess reports a < b for dotted numeric versions; unparsable versions are never "less".
func versionLess(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) || i < len(pb); i++ {
		var x, y int
		var e1, e2 error
		if i < len(pa) {
			x, e1 = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, e2 = strconv.Atoi(pb[i])
		}
		if e1 != nil || e2 != nil {
			return false
		}
		if x != y {
			return x < y
		}
	}
	return false
}

func binVersion(ctx context.Context, bin string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, "--version")
	cmd.Env = append(os.Environ(), "DISABLE_AUTOUPDATER=1")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	v := parseClaudeVersion(string(out))
	if v == "" {
		return "", fmt.Errorf("cannot parse %q", strings.TrimSpace(string(out)))
	}
	return v, nil
}

func (d *Daemon) latestClaudeVersion(ctx context.Context) (string, error) {
	base := d.config().ClaudeLatestURL
	if base == "" {
		base = defaultClaudeLatestURL
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, "GET", strings.TrimRight(base, "/")+"/latest", nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("latest version: HTTP %d", resp.StatusCode)
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	v := parseClaudeVersion(string(b))
	if v == "" {
		return "", fmt.Errorf("latest version: cannot parse %q", strings.TrimSpace(string(b)))
	}
	return v, nil
}

// smokeTest is setup's smoke test: `claude -p "Reply with exactly: pong"` with stdin
// /dev/null and a 90s limit; it passes when the JSON result has is_error=false.
func smokeTest(ctx context.Context, bin, dir string) error {
	cctx, cancel := context.WithTimeout(ctx, updateSmokeTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, "-p", "Reply with exactly: pong", "--output-format", "json")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "DISABLE_AUTOUPDATER=1")
	cmd.Stdin = nil // /dev/null
	out, err := cmd.Output()
	if cctx.Err() != nil {
		return fmt.Errorf("timeout %s", updateSmokeTimeout)
	}
	if err != nil {
		return fmt.Errorf("exit: %v: %s", err, firstN(strings.Join(strings.Fields(string(out)), " "), 200))
	}
	if !regexp.MustCompile(`"is_error"\s*:\s*false`).Match(out) {
		return fmt.Errorf("unexpected reply: %s", firstN(strings.Join(strings.Fields(string(out)), " "), 200))
	}
	return nil
}

// repoint atomically makes link a symlink to target.
func repoint(link, target string) error {
	tmp := link + ".q-tmp"
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, link)
}

func (d *Daemon) runInstall(ctx context.Context) error {
	cmdline := d.config().ClaudeInstallCmd
	if cmdline == "" {
		cmdline = defaultClaudeInstallCmd
	}
	cctx, cancel := context.WithTimeout(ctx, updateInstallLimit)
	defer cancel()
	cmd := exec.CommandContext(cctx, "bash", "-c", cmdline)
	cmd.Env = append(os.Environ(), "DISABLE_AUTOUPDATER=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("install failed: %v: %s", err, firstN(strings.Join(strings.Fields(string(out)), " "), 300))
	}
	return nil
}

// waitIdle waits (queue held) until no task is running.
func (d *Daemon) waitIdle(ctx context.Context) error {
	deadline := time.Now().Add(updateDrainTimeout)
	for d.st.CountStatus(proto.StatusRunning) > 0 {
		if time.Now().After(deadline) {
			return fmt.Errorf("%d task(s) still running after %s; try again when the board is idle", d.st.CountStatus(proto.StatusRunning), updateDrainTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return nil
}

// claudeUpdate is op claude.update. With checkOnly it only compares versions. Otherwise
// it holds the queue, waits for running tasks to finish, installs the latest release
// alongside, smoke-tests it and either keeps it or repoints the symlink back.
func (d *Daemon) claudeUpdate(ctx context.Context, checkOnly bool) (proto.ClaudeUpdate, error) {
	var u proto.ClaudeUpdate
	if !d.upd.mu.TryLock() {
		return u, errors.New("a claude update is already running")
	}
	defer d.upd.mu.Unlock()
	d.reloadConfig()
	bin := d.config().ClaudeBin
	cur, err := binVersion(ctx, bin)
	if err != nil {
		return u, fmt.Errorf("current claude version: %w", err)
	}
	u.Current = cur
	latest, lerr := d.latestClaudeVersion(ctx)
	if lerr == nil {
		u.Latest = latest
		u.Available = versionLess(cur, latest)
	}
	if checkOnly {
		switch {
		case lerr != nil:
			u.Message = fmt.Sprintf("claude %s; could not check for updates: %v", cur, lerr)
		case u.Available:
			u.Message = fmt.Sprintf("claude %s; %s available: run lidless update-claude", cur, latest)
		default:
			u.Message = fmt.Sprintf("claude %s is up to date", cur)
		}
		return u, nil
	}
	if lerr == nil && !u.Available {
		u.Message = fmt.Sprintf("claude %s is up to date", cur)
		return u, nil
	}

	link := bin
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		return u, fmt.Errorf("%s is not a symlink (installer-managed layout expected); update by hand", link)
	}
	old, err := os.Readlink(link)
	if err != nil {
		return u, err
	}

	d.setUpdating(true)
	defer d.setUpdating(false)
	if err := d.waitIdle(ctx); err != nil {
		return u, err
	}

	rollback := func(why string) (proto.ClaudeUpdate, error) {
		if err := repoint(link, old); err != nil {
			return u, fmt.Errorf("%s; ROLLBACK FAILED (%v): %s still points at the new version, restore it to %s", why, err, link, old)
		}
		d.dropVersionCache()
		u.RolledBack = true
		u.Message = fmt.Sprintf("%s; rolled back to %s", why, cur)
		return u, nil
	}

	if err := d.runInstall(ctx); err != nil {
		return rollback(err.Error())
	}
	nv, err := binVersion(ctx, bin)
	if err != nil {
		return rollback("new claude does not run: " + err.Error())
	}
	if nv == cur {
		d.dropVersionCache()
		u.Message = fmt.Sprintf("claude %s is up to date", cur)
		return u, nil
	}
	u.Latest = nv
	if err := smokeTest(ctx, bin, d.dir); err != nil {
		return rollback(fmt.Sprintf("smoke test of %s failed (%v)", nv, err))
	}
	d.dropVersionCache()
	u.Updated = true
	u.Message = fmt.Sprintf("updated claude %s -> %s (smoke test passed)", cur, nv)
	return u, nil
}

func (d *Daemon) dropVersionCache() {
	d.verMu.Lock()
	d.claudeVer, d.verAt = "", time.Time{}
	d.verMu.Unlock()
}

const kvUpdateChecked, kvUpdateNotified = "claude_update_checked", "claude_update_notified"

// claudeUpdateLoop checks weekly (claude_update_check_days) for a newer release and
// notifies; with claude_auto_update it installs instead.
func (d *Daemon) claudeUpdateLoop(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(updateFirstCheck):
	}
	for {
		d.updateCheckOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Hour):
		}
	}
}

func (d *Daemon) updateCheckOnce(ctx context.Context) {
	d.reloadConfig()
	cfg := d.config()
	if cfg.ClaudeUpdateCheckDays < 0 {
		return
	}
	now := d.clock()
	if s := d.st.schedKVGet(kvUpdateChecked); s != "" {
		if at, err := time.Parse(time.RFC3339, s); err == nil && now.Sub(at) < time.Duration(cfg.ClaudeUpdateCheckDays)*24*time.Hour {
			return
		}
	}
	u, err := d.claudeUpdate(ctx, true)
	if err != nil {
		return // retry next hour
	}
	if u.Latest == "" {
		return // could not reach the release channel; retry next hour
	}
	_ = d.st.schedKVSet(kvUpdateChecked, now.UTC().Format(time.RFC3339))
	if !u.Available {
		return
	}
	if cfg.ClaudeAutoUpdate {
		r, err := d.claudeUpdate(ctx, false)
		switch {
		case err != nil:
			d.notifyText("lidless: claude update failed", err.Error(), "warning")
		default:
			d.notifyText("lidless: claude update", r.Message, "arrow_up")
		}
		return
	}
	if d.st.schedKVGet(kvUpdateNotified) == u.Latest {
		return
	}
	_ = d.st.schedKVSet(kvUpdateNotified, u.Latest)
	d.notifyText("lidless: Claude Code update", fmt.Sprintf("Claude Code %s available — run lidless update-claude", u.Latest), "arrow_up")
}
