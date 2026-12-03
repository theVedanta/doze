package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

// updEnv is a temp HOME with fake claude versions, a symlink pointing at 1.0.0, a fake
// installer that repoints it to 2.0.0, and a fake release channel announcing 2.0.0.
type updEnv struct {
	home, link string
	d          *Daemon
	latest     *string
}

func fakeClaude(t *testing.T, path, version, smoke string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	body := fmt.Sprintf("#!/bin/sh\ncase \"$1\" in\n--version) echo '%s (Claude Code)';;\n-p) %s;;\nesac\n", version, smoke)
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

const smokeOK = `echo '{"type":"result","is_error":false,"result":"pong"}'`

func newUpdEnv(t *testing.T, newSmoke, installTail string) *updEnv {
	t.Helper()
	home := t.TempDir()
	home, _ = filepath.EvalSymlinks(home)
	v1 := filepath.Join(home, "versions", "1.0.0", "claude")
	v2 := filepath.Join(home, "versions", "2.0.0", "claude")
	fakeClaude(t, v1, "1.0.0", smokeOK)
	fakeClaude(t, v2, "2.0.0", newSmoke)
	link := filepath.Join(home, "bin", "claude")
	os.MkdirAll(filepath.Dir(link), 0o755)
	if err := os.Symlink(v1, link); err != nil {
		t.Fatal(err)
	}
	latest := "2.0.0"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/latest" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintln(w, latest)
	}))
	t.Cleanup(srv.Close)
	// the fake installer never touches the network or the real installer
	install := fmt.Sprintf("ln -sfn %s %s; %s", v2, link, installTail)
	d := bareDaemon(t, Config{ClaudeBin: link, ClaudeInstallCmd: install, ClaudeLatestURL: srv.URL})
	d.grd.temp = func() float64 { return 0 }
	return &updEnv{home: home, link: link, d: d, latest: &latest}
}

func (e *updEnv) target(t *testing.T) string {
	t.Helper()
	p, err := os.Readlink(e.link)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestVersionHelpers(t *testing.T) {
	if parseClaudeVersion("2.1.7 (Claude Code)\n") != "2.1.7" || parseClaudeVersion("nope") != "" {
		t.Fatal("parse")
	}
	for _, c := range []struct {
		a, b string
		less bool
	}{{"1.0.0", "2.0.0", true}, {"2.0.0", "2.0.0", false}, {"2.0.10", "2.0.9", false}, {"2.0.9", "2.0.10", true}, {"2.0", "2.0.1", true}, {"x", "1", false}} {
		if versionLess(c.a, c.b) != c.less {
			t.Errorf("%s < %s", c.a, c.b)
		}
	}
}

func TestClaudeUpdateSuccess(t *testing.T) {
	e := newUpdEnv(t, smokeOK, "true")
	u, err := e.d.claudeUpdate(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if !u.Updated || u.RolledBack || u.Current != "1.0.0" || u.Latest != "2.0.0" || !strings.Contains(u.Message, "1.0.0 -> 2.0.0") {
		t.Fatalf("%+v", u)
	}
	if !strings.HasSuffix(e.target(t), "versions/2.0.0/claude") {
		t.Fatalf("symlink at %s", e.target(t))
	}
	if p, _ := e.d.evalGuard(); p {
		t.Fatal("queue must be released after the update")
	}
}

func TestClaudeUpdateRollsBackOnSmokeFailure(t *testing.T) {
	for name, smoke := range map[string]string{
		"is_error": `echo '{"type":"result","is_error":true,"result":"auth"}'`,
		"exit":     `echo boom >&2; exit 3`,
		"garbage":  `echo hello`,
	} {
		t.Run(name, func(t *testing.T) {
			e := newUpdEnv(t, smoke, "true")
			old := e.target(t)
			u, err := e.d.claudeUpdate(context.Background(), false)
			if err != nil {
				t.Fatal(err)
			}
			if !u.RolledBack || u.Updated || !strings.Contains(u.Message, "rolled back") {
				t.Fatalf("%+v", u)
			}
			if e.target(t) != old {
				t.Fatalf("symlink not restored: %s", e.target(t))
			}
			if v, _ := binVersion(context.Background(), e.link); v != "1.0.0" {
				t.Fatalf("live version %s", v)
			}
			if p, _ := e.d.evalGuard(); p {
				t.Fatal("queue must be released after a rollback")
			}
		})
	}
}

func TestClaudeUpdateRollsBackOnInstallFailure(t *testing.T) {
	e := newUpdEnv(t, smokeOK, "echo disk full >&2; exit 1") // repoints, then fails
	old := e.target(t)
	u, err := e.d.claudeUpdate(context.Background(), false)
	if err != nil || !u.RolledBack || !strings.Contains(u.Message, "install failed") {
		t.Fatalf("%+v %v", u, err)
	}
	if e.target(t) != old {
		t.Fatal("not restored")
	}
}

func TestClaudeUpdateCheckOnlyAndUpToDate(t *testing.T) {
	e := newUpdEnv(t, smokeOK, "true")
	old := e.target(t)
	u, err := e.d.claudeUpdate(context.Background(), true)
	if err != nil || !u.Available || u.Latest != "2.0.0" || !strings.Contains(u.Message, "run lidless update-claude") {
		t.Fatalf("%+v %v", u, err)
	}
	if e.target(t) != old {
		t.Fatal("--check must not install")
	}
	*e.latest = "1.0.0"
	u, _ = e.d.claudeUpdate(context.Background(), false)
	if u.Updated || u.RolledBack || !strings.Contains(u.Message, "up to date") || e.target(t) != old {
		t.Fatalf("%+v", u)
	}
}

func TestClaudeUpdateRefusesNonSymlink(t *testing.T) {
	e := newUpdEnv(t, smokeOK, "true")
	real := filepath.Join(e.home, "plain")
	fakeClaude(t, real, "1.0.0", smokeOK)
	e.d.cfgMu.Lock()
	e.d.cfg.ClaudeBin = real
	e.d.cfgMu.Unlock()
	if _, err := e.d.claudeUpdate(context.Background(), false); err == nil || !strings.Contains(err.Error(), "not a symlink") {
		t.Fatalf("%v", err)
	}
}

func TestClaudeUpdateHoldsQueueUntilIdle(t *testing.T) {
	e := newUpdEnv(t, smokeOK, "true")
	endedTask(t, e.d, "r00001", "proj", 0, time.Now())
	_, _ = e.d.st.Mutate("r00001", func(tk *proto.Task) { tk.Status, tk.EndedAt = proto.StatusRunning, nil })

	res := make(chan error, 1)
	go func() { _, err := e.d.claudeUpdate(context.Background(), false); res <- err }()
	deadline := time.Now().Add(3 * time.Second)
	var why string
	for time.Now().Before(deadline) {
		if p, w := e.d.evalGuard(); p {
			why = w
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(why, "claude update") {
		t.Fatalf("queue not held during update: %q", why)
	}
	if e.target(t) == "" || !strings.HasSuffix(e.target(t), "1.0.0/claude") {
		t.Fatal("installed while a task was still running")
	}
	_, _ = e.d.st.Mutate("r00001", func(tk *proto.Task) { tk.Status = proto.StatusDone })
	select {
	case err := <-res:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("update did not proceed once idle")
	}
	if !strings.HasSuffix(e.target(t), "2.0.0/claude") {
		t.Fatal("not updated after idle")
	}
}

func TestClaudeUpdateGivesUpWhileBusy(t *testing.T) {
	old := updateDrainTimeout
	updateDrainTimeout = 200 * time.Millisecond
	t.Cleanup(func() { updateDrainTimeout = old })
	e := newUpdEnv(t, smokeOK, "true")
	endedTask(t, e.d, "r00002", "proj", 0, time.Now())
	_, _ = e.d.st.Mutate("r00002", func(tk *proto.Task) { tk.Status, tk.EndedAt = proto.StatusRunning, nil })
	before := e.target(t)
	if _, err := e.d.claudeUpdate(context.Background(), false); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("%v", err)
	}
	if e.target(t) != before {
		t.Fatal("must not install while busy")
	}
	if p, _ := e.d.evalGuard(); p {
		t.Fatal("queue must be released after giving up")
	}
}

func TestWeeklyCheckNotifiesOncePerVersion(t *testing.T) {
	e := newUpdEnv(t, smokeOK, "true")
	rec := withNtfy(t, e.d)
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	e.d.clk = func() time.Time { return now }
	ctx := context.Background()

	e.d.updateCheckOnce(ctx)
	waitCount(t, rec, 1)
	if !strings.Contains(rec.bodies[0], "Claude Code 2.0.0 available — run lidless update-claude") {
		t.Fatalf("%q", rec.bodies[0])
	}
	if !strings.HasSuffix(e.target(t), "1.0.0/claude") {
		t.Fatal("auto-update is off by default")
	}
	now = now.Add(24 * time.Hour) // within the 7-day interval: no check at all
	e.d.updateCheckOnce(ctx)
	now = now.Add(7 * 24 * time.Hour) // due again, same version: no repeat notification
	e.d.updateCheckOnce(ctx)
	waitCount(t, rec, 1)
	*e.latest = "2.1.0" // a newer one notifies again
	now = now.Add(8 * 24 * time.Hour)
	e.d.updateCheckOnce(ctx)
	waitCount(t, rec, 2)
}

func TestWeeklyCheckAutoUpdate(t *testing.T) {
	e := newUpdEnv(t, smokeOK, "true")
	rec := withNtfy(t, e.d)
	e.d.cfgMu.Lock()
	e.d.cfg.ClaudeAutoUpdate = true
	e.d.cfgMu.Unlock()
	e.d.updateCheckOnce(context.Background())
	waitCount(t, rec, 1)
	if !strings.HasSuffix(e.target(t), "2.0.0/claude") || !strings.Contains(rec.bodies[0], "updated claude 1.0.0 -> 2.0.0") {
		t.Fatalf("%s %q", e.target(t), rec.bodies[0])
	}
}
