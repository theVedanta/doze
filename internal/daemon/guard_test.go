package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

type ntfyRec struct {
	mu     sync.Mutex
	titles []string
	bodies []string
}

func (n *ntfyRec) count() int { n.mu.Lock(); defer n.mu.Unlock(); return len(n.titles) }

// withNtfy points d at a recording ntfy server.
func withNtfy(t *testing.T, d *Daemon) *ntfyRec {
	t.Helper()
	rec := &ntfyRec{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		rec.mu.Lock()
		rec.titles = append(rec.titles, r.Header.Get("Title"))
		rec.bodies = append(rec.bodies, string(b))
		rec.mu.Unlock()
	}))
	t.Cleanup(srv.Close)
	d.ntfyBase = srv.URL
	d.cfgMu.Lock()
	d.cfg.NtfyTopic = "t"
	d.cfgMu.Unlock()
	return rec
}

func waitCount(t *testing.T, rec *ntfyRec, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if rec.count() >= want {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(60 * time.Millisecond) // let any extra (unwanted) post arrive
	if got := rec.count(); got != want {
		t.Fatalf("ntfy posts: got %d want %d (%v)", got, want, rec.titles)
	}
}

func endedTask(t *testing.T, d *Daemon, id, project string, cost float64, ended time.Time) {
	t.Helper()
	e := ended
	tk := proto.Task{ID: id, Project: project, Prompt: "x", Status: proto.StatusDone, CostUSD: cost, CreatedAt: ended.Add(-time.Minute), EndedAt: &e}
	if err := d.st.InsertTask(tk); err != nil {
		t.Fatal(err)
	}
}

func TestThermalHysteresis(t *testing.T) {
	steps := []struct {
		temp   float64
		paused bool
		want   bool
	}{
		{60, false, false}, {80, false, false}, // 80 is not above 80
		{80.5, false, true}, {75, true, true}, // stays paused between 70 and 80
		{70, true, true}, {69.9, true, false}, // resumes below 70
		{75, false, false}, // and stays running between 70 and 80
	}
	for _, s := range steps {
		if got := thermalNext(s.paused, s.temp, 80, 70); got != s.want {
			t.Errorf("temp %.1f paused=%v: got %v want %v", s.temp, s.paused, got, s.want)
		}
	}
}

func TestConfigGuardDefaults(t *testing.T) {
	var c Config
	c.applyDefaults()
	if c.ThermalPauseC != 80 || c.ThermalResumeC != 70 || c.ClaudeUpdateCheckDays != 7 || c.DailyBudgetUSD != 0 {
		t.Fatalf("%+v", c)
	}
	c = Config{ThermalPauseC: 60, ThermalResumeC: 65}
	c.applyDefaults()
	if c.ThermalResumeC >= c.ThermalPauseC {
		t.Fatalf("resume must be below pause: %+v", c)
	}
}

func TestThermalPauseResumeAndNotifyOnce(t *testing.T) {
	d := bareDaemon(t, Config{})
	rec := withNtfy(t, d)
	temp := 50.0
	d.grd.temp = func() float64 { return temp }

	if p, _ := d.evalGuard(); p {
		t.Fatal("paused when cool")
	}
	temp = 85
	for i := 0; i < 3; i++ {
		p, why := d.evalGuard()
		if !p || !strings.Contains(why, "thermal") {
			t.Fatalf("not paused: %v %q", p, why)
		}
	}
	waitCount(t, rec, 1) // once per pause, not per evaluation
	temp = 75
	if p, _ := d.evalGuard(); !p {
		t.Fatal("must stay paused until below resume")
	}
	temp = 65
	if p, _ := d.evalGuard(); p {
		t.Fatal("should resume below 70")
	}
	temp = 90 // a second pause notifies again
	d.evalGuard()
	waitCount(t, rec, 2)
	s := d.status()
	if !s.QueuePaused || !strings.Contains(s.PauseReason, "thermal") {
		t.Fatalf("status does not report the pause: %+v", s.PauseReason)
	}
}

func TestDailyBudgetWindowPauseResume(t *testing.T) {
	d := bareDaemon(t, Config{DailyBudgetUSD: 10})
	rec := withNtfy(t, d)
	d.grd.temp = func() float64 { return 0 }
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	d.clk = func() time.Time { return now }

	endedTask(t, d, "a00001", "proj", 4, now.Add(-23*time.Hour)) // about to leave the window
	endedTask(t, d, "a00002", "proj", 5, now.Add(-2*time.Hour))
	endedTask(t, d, "a00003", "proj", 100, now.Add(-25*time.Hour)) // outside
	if p, _ := d.evalGuard(); p {
		t.Fatal("$9 of $10 must not pause")
	}
	endedTask(t, d, "a00004", "proj", 1, now.Add(-time.Hour))
	p, why := d.evalGuard()
	if !p || !strings.Contains(why, "$10.00 / $10.00") {
		t.Fatalf("want paused at the budget: %v %q", p, why)
	}
	waitCount(t, rec, 1)
	if !strings.Contains(rec.bodies[0], "daily budget reached ($10.00 / $10.00); queue paused") {
		t.Fatalf("body %q", rec.bodies[0])
	}

	// Throttle: re-evaluating (and 5h later) does not notify again; 6h later it does.
	d.evalGuard()
	now = now.Add(5 * time.Hour)
	endedTask(t, d, "a00005", "proj", 50, now.Add(-time.Minute))
	d.evalGuard()
	waitCount(t, rec, 1)
	now = now.Add(61 * time.Minute)
	if p, _ := d.evalGuard(); !p {
		t.Fatal("still over budget")
	}
	waitCount(t, rec, 2)

	// 24h later every task has left the window.
	now = now.Add(24 * time.Hour)
	if p, _ := d.evalGuard(); p {
		t.Fatal("queue should resume once the window rolls past the spend")
	}
}

func TestHoldForGuardBlocksThenResumes(t *testing.T) {
	d := bareDaemon(t, Config{DailyBudgetUSD: 1})
	d.grd.temp = func() float64 { return 0 }
	now := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	d.clk = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	endedTask(t, d, "b00001", "proj", 2, now.Add(-time.Hour))
	old := guardPoll
	guardPoll = 10 * time.Millisecond
	t.Cleanup(func() { guardPoll = old })

	done := make(chan bool, 1)
	go func() { done <- d.holdForGuard(context.Background()) }()
	select {
	case <-done:
		t.Fatal("dispatcher must be held while over budget")
	case <-time.After(150 * time.Millisecond):
	}
	mu.Lock()
	now = now.Add(24 * time.Hour)
	mu.Unlock()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("ctx not cancelled")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not resume when the window dropped")
	}

	// ctx cancel while held
	mu.Lock()
	now = now.Add(-24 * time.Hour)
	mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { done <- d.holdForGuard(ctx) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	if ok := <-done; ok {
		t.Fatal("cancelled hold must report false")
	}
}

func TestBudgetReportPerProject(t *testing.T) {
	loc := mustLoc(t, "America/New_York")
	now := time.Date(2026, 6, 10, 16, 0, 0, 0, time.UTC) // 12:00 EDT
	rows := []CostRow{
		{"a", now.Add(-time.Hour), 1},                          // today, 24h
		{"a", time.Date(2026, 6, 10, 3, 0, 0, 0, time.UTC), 2}, // 23:00 EDT on the 9th: yesterday locally, still in 24h
		{"a", now.Add(-3 * 24 * time.Hour), 4},                 // 7d
		{"b", now.Add(-20 * 24 * time.Hour), 8},                // 30d
	}
	r := buildBudget(rows, now, loc, 5, 0)
	if r.TodayUSD != 1 || r.Last24hUSD != 3 || r.Week != 7 || r.Month != 15 {
		t.Fatalf("%+v", r)
	}
	if len(r.Projects) != 2 || r.Projects[0].Project != "b" || r.Projects[1].Week != 7 {
		t.Fatalf("%+v", r.Projects)
	}
}

func TestBudgetSetWritesConfig(t *testing.T) {
	d := bareDaemon(t, Config{})
	path := filepath.Join(d.dir, "config.json")
	os.WriteFile(path, []byte(`{"ntfy_topic":"keep-me","max_concurrent":3}`), 0o600)
	if err := d.budgetSet(map[string]string{"daily": "7.5", "task": "2"}); err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	b, _ := os.ReadFile(path)
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	if raw["daily_budget_usd"] != 7.5 || raw["max_budget_usd"] != 2.0 || raw["ntfy_topic"] != "keep-me" || raw["max_concurrent"] != 3.0 {
		t.Fatalf("%v", raw)
	}
	if c := d.config(); c.DailyBudgetUSD != 7.5 || c.MaxBudgetUSD != 2 {
		t.Fatalf("not reloaded: %+v", c)
	}
	// the per-task budget reaches claude
	args := strings.Join(d.claudeArgs(proto.Task{ID: "x", Prompt: "p", Branch: "lidless/x"}, ""), " ")
	if !strings.Contains(args, "--max-budget-usd 2") {
		t.Fatalf("no --max-budget-usd in %s", args)
	}
	if err := d.budgetSet(map[string]string{"daily": "-1"}); err == nil {
		t.Fatal("negative accepted")
	}
	if err := d.budgetSet(map[string]string{"weekly": "1"}); err == nil {
		t.Fatal("unknown key accepted")
	}
	if err := d.budgetSet(map[string]string{"daily": "0"}); err != nil || d.config().DailyBudgetUSD != 0 {
		t.Fatal("0 should turn the budget off")
	}
	// the dispatcher picks the change up without a restart
	d.budgetSet(map[string]string{"daily": "1"})
	d.grd.temp = func() float64 { return 0 }
	endedTask(t, d, "c00001", "proj", 5, time.Now().Add(-time.Minute))
	if p, _ := d.evalGuard(); !p {
		t.Fatal("evalGuard must re-read config")
	}
	d.budgetSet(map[string]string{"daily": "0"})
	if p, _ := d.evalGuard(); p {
		t.Fatal("budget off must resume")
	}
}

// End to end: with the budget spent the dispatcher leaves the task queued; raising the
// budget lets it run.
func TestDispatcherHoldsQueueOverBudget(t *testing.T) {
	old := guardPoll
	guardPoll = 20 * time.Millisecond
	t.Cleanup(func() { guardPoll = old })
	d, _ := newTestDaemon(t)
	d.grd.temp = func() float64 { return 0 }
	d.cfgMu.Lock()
	d.cfg.DailyBudgetUSD = 1
	d.cfgMu.Unlock()
	endedTask(t, d, "e00001", "proj", 3, time.Now().Add(-time.Minute))

	task, _, err := d.createRun(proto.Request{Op: "run", Project: "proj", Prompt: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	if tk, _ := d.st.GetTask(task.ID); tk.Status != proto.StatusQueued {
		t.Fatalf("task must stay queued while over budget, got %s", tk.Status)
	}
	if s := d.status(); !s.QueuePaused || s.Queued != 1 || !strings.Contains(s.PauseReason, "budget") {
		t.Fatalf("status: %+v", s)
	}
	d.cfgMu.Lock()
	d.cfg.DailyBudgetUSD = 0
	d.cfgMu.Unlock()
	waitStatus(t, d, task.ID, proto.StatusDone)
}
