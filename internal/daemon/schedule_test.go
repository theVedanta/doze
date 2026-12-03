package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

// bareDaemon is a daemon with a store but no loops, git or claude.
func bareDaemon(t *testing.T, cfg Config) *Daemon {
	t.Helper()
	cfg.applyDefaults()
	off := false
	cfg.UseSystemd = &off
	d, err := newDaemon(filepath.Join(t.TempDir(), "data"), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.st.Close() })
	if err := d.st.InsertProject(proto.Project{Name: "proj", Mirror: "/nonexistent", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return d
}

type fakeStarts struct {
	mu   sync.Mutex
	reqs []proto.Request
	d    *Daemon
}

// install makes the scheduler create task rows without git.
func (f *fakeStarts) install(d *Daemon) {
	f.d = d
	d.sched.start = func(req proto.Request) (proto.Task, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.reqs = append(f.reqs, req)
		id := fmt.Sprintf("t%05d", len(f.reqs))
		tk := proto.Task{ID: id, Project: req.Project, Prompt: req.Prompt, Status: proto.StatusQueued, Source: req.Source, CreatedAt: d.clock()}
		return tk, d.st.InsertTask(tk)
	}
}

func (f *fakeStarts) n() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.reqs) }

func addSched(t *testing.T, d *Daemon, cron string, created time.Time) proto.Schedule {
	t.Helper()
	sc := proto.Schedule{ID: "s" + fmt.Sprint(len(cron)) + "abc", Project: "proj", Prompt: "nightly tests", Cron: cron, CreatedAt: created}
	if err := d.st.InsertSchedule(sc); err != nil {
		t.Fatal(err)
	}
	return sc
}

func utc(d int, h, m int) time.Time { return time.Date(2026, 6, d, h, m, 0, 0, time.UTC) }

func TestSchedulerDueAndSkip(t *testing.T) {
	d := bareDaemon(t, Config{})
	var f fakeStarts
	f.install(d)
	sc := addSched(t, d, "0 3 * * *", utc(10, 12, 0))

	d.schedTickOnce(utc(11, 2, 59)) // not yet
	if f.n() != 0 {
		t.Fatal("ran early")
	}
	d.schedTickOnce(utc(11, 3, 0))
	if f.n() != 1 {
		t.Fatalf("want 1 run at 03:00, got %d", f.n())
	}
	if r := f.reqs[0]; r.Source != "schedule" || r.Project != "proj" || r.Prompt != "nightly tests" {
		t.Fatalf("bad request %+v", r)
	}
	got, _ := d.st.ListSchedules()
	if got[0].LastRunAt == nil || !got[0].LastRunAt.Equal(utc(11, 3, 0)) || got[0].LastTask != "t00001" {
		t.Fatalf("last run not recorded: %+v", got[0])
	}
	d.schedTickOnce(utc(11, 3, 0).Add(30 * time.Second))
	if f.n() != 1 {
		t.Fatal("ran twice for one occurrence")
	}

	// Next day the previous task is still running: that occurrence is skipped, not queued up.
	_, _ = d.st.Mutate("t00001", func(tk *proto.Task) { tk.Status = proto.StatusRunning })
	d.schedTickOnce(utc(12, 3, 0))
	if f.n() != 1 {
		t.Fatal("must skip while previous run is active")
	}
	d.schedTickOnce(utc(12, 3, 1)) // finishing later must not trigger a late catch-up of the skipped slot
	_, _ = d.st.Mutate("t00001", func(tk *proto.Task) { tk.Status = proto.StatusDone })
	d.schedTickOnce(utc(12, 3, 2))
	if f.n() != 1 {
		t.Fatal("skipped occurrence must not run late")
	}
	d.schedTickOnce(utc(13, 3, 0)) // next occurrence runs normally
	if f.n() != 2 {
		t.Fatalf("want run on day 13, got %d", f.n())
	}
	_ = sc
}

func TestSchedulerMissedRuns(t *testing.T) {
	d := bareDaemon(t, Config{})
	var f fakeStarts
	f.install(d)
	addSched(t, d, "0 3 * * *", utc(1, 0, 0))

	// Board was off for days; at startup (first tick) the last occurrence is >24h old: dropped.
	d.schedTickOnce(utc(10, 12, 0))
	if f.n() != 0 {
		t.Fatalf("stale miss must not run, got %d", f.n())
	}
	// Board comes back shortly after a missed 03:00 on the 11th: exactly one run, no backfill.
	d.schedTickOnce(utc(11, 8, 0))
	if f.n() != 1 {
		t.Fatalf("missed within 24h should run once, got %d", f.n())
	}
	d.schedTickOnce(utc(11, 8, 1))
	if f.n() != 1 {
		t.Fatal("backfilled")
	}
}

func TestSchedulerMissedMultipleOccurrencesRunOnce(t *testing.T) {
	d := bareDaemon(t, Config{})
	var f fakeStarts
	f.install(d)
	addSched(t, d, "0 * * * *", utc(10, 0, 0)) // hourly; board off for 5h
	d.schedTickOnce(utc(10, 5, 10))
	if f.n() != 1 {
		t.Fatalf("hourly schedule after 5h outage should run once, got %d", f.n())
	}
}

func TestSchedulerTimezone(t *testing.T) {
	d := bareDaemon(t, Config{TZ: "America/New_York"})
	var f fakeStarts
	f.install(d)
	addSched(t, d, "0 3 * * *", utc(10, 12, 0))
	// 03:00 EDT is 07:00Z.
	d.schedTickOnce(utc(11, 6, 59))
	if f.n() != 0 {
		t.Fatal("ran at 06:59Z; 03:00 New York is 07:00Z")
	}
	d.schedTickOnce(utc(11, 7, 0))
	if f.n() != 1 {
		t.Fatal("did not run at 03:00 New York")
	}
	scs, _ := d.scheduleList()
	if scs[0].NextRun == nil || !scs[0].NextRun.Equal(utc(12, 7, 0)) {
		t.Fatalf("next run: %v", scs[0].NextRun)
	}
}

func TestSchedulerMissingProjectAndBadCron(t *testing.T) {
	d := bareDaemon(t, Config{})
	var f fakeStarts
	f.install(d)
	sc := proto.Schedule{ID: "gone01", Project: "nope", Prompt: "x", Cron: "* * * * *", CreatedAt: utc(10, 0, 0)}
	_ = d.st.InsertSchedule(sc)
	_ = d.st.InsertSchedule(proto.Schedule{ID: "bad001", Project: "proj", Prompt: "x", Cron: "garbage", CreatedAt: utc(10, 0, 0)})
	d.schedTickOnce(utc(10, 0, 5))
	if f.n() != 0 {
		t.Fatal("must not start for a missing project or bad cron")
	}
}

func TestScheduleOps(t *testing.T) {
	d := bareDaemon(t, Config{})
	if _, err := d.scheduleAdd(proto.Request{Project: "proj", Cron: "nope", Prompt: "x"}); err == nil || !strings.Contains(err.Error(), "cron") {
		t.Fatalf("bad cron accepted: %v", err)
	}
	if _, err := d.scheduleAdd(proto.Request{Project: "missing", Cron: "@daily", Prompt: "x"}); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("unknown project accepted: %v", err)
	}
	if _, err := d.scheduleAdd(proto.Request{Project: "proj", Cron: "@daily", Prompt: "  "}); err == nil {
		t.Fatal("empty prompt accepted")
	}
	sc, err := d.scheduleAdd(proto.Request{Cron: "@daily", Prompt: "bump deps"}) // single project: implied
	if err != nil || sc.Project != "proj" || sc.NextRun == nil {
		t.Fatalf("%+v %v", sc, err)
	}
	ls, _ := d.scheduleList()
	if len(ls) != 1 || ls[0].ID != sc.ID {
		t.Fatalf("%+v", ls)
	}
	handled, err := d.dispatchSched(nil, proto.Request{Op: "schedule.rm", ID: sc.ID}, func(proto.Response) error { return nil })
	if !handled || err != nil {
		t.Fatal(handled, err)
	}
	if _, err := d.dispatchSched(nil, proto.Request{Op: "schedule.rm", ID: sc.ID}, func(proto.Response) error { return nil }); err == nil {
		t.Fatal("second rm should fail")
	}
	if h, _ := d.dispatchSched(nil, proto.Request{Op: "ls"}, nil); h {
		t.Fatal("must not claim other ops")
	}
	_ = os.Stdout
}
