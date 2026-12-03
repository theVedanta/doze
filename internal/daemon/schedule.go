package daemon

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

const (
	schedTick   = 30 * time.Second
	schedGrace  = 24 * time.Hour // a missed run older than this is dropped, not caught up
	schedSource = "schedule"
)

// schedState is the scheduler's in-memory bookkeeping.
type schedState struct {
	mu sync.Mutex
	// ref overrides last_run_at as the "evaluated up to" point: set when an occurrence is
	// skipped (previous run still active, run failed, or missed by more than a day) so it
	// is not retried every tick. Lost on restart, which recomputes the same answer.
	ref map[string]time.Time
	// start creates the task (createRun; replaced in tests).
	start func(proto.Request) (proto.Task, error)
}

func (d *Daemon) startScheduled(req proto.Request) (proto.Task, error) {
	if d.sched.start != nil {
		return d.sched.start(req)
	}
	t, _, err := d.createRun(req)
	return t, err
}

func (d *Daemon) schedRef(sc proto.Schedule) time.Time {
	ref := sc.CreatedAt
	if sc.LastRunAt != nil && sc.LastRunAt.After(ref) {
		ref = *sc.LastRunAt
	}
	d.sched.mu.Lock()
	defer d.sched.mu.Unlock()
	if r := d.sched.ref[sc.ID]; r.After(ref) {
		ref = r
	}
	return ref
}

func (d *Daemon) schedSkip(id string, now time.Time) {
	d.sched.mu.Lock()
	if d.sched.ref == nil {
		d.sched.ref = map[string]time.Time{}
	}
	d.sched.ref[id] = now
	d.sched.mu.Unlock()
}

// scheduleLoop fires due schedules every 30s. The first tick runs immediately, which is
// what makes a run missed while the board was off (within 24h) happen once at startup.
func (d *Daemon) scheduleLoop(ctx context.Context) {
	t := time.NewTicker(schedTick)
	defer t.Stop()
	for {
		d.schedTickOnce(d.clock())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// schedTickOnce runs every schedule whose next fire time (after its last run) has
// passed. Each schedule fires at most once per call, however many occurrences were
// missed; occurrences older than 24h are dropped.
func (d *Daemon) schedTickOnce(now time.Time) {
	scs, err := d.st.ListSchedules()
	if err != nil {
		return
	}
	loc := d.loc()
	for _, sc := range scs {
		cr, err := ParseCron(sc.Cron)
		if err != nil {
			continue
		}
		next := cr.Next(d.schedRef(sc).In(loc))
		if next.IsZero() || next.After(now) {
			continue
		}
		if now.Sub(next) > schedGrace {
			log.Printf("schedule %s: missed run at %s is older than 24h, not catching up", sc.ID, next.Format(time.RFC3339))
			d.schedSkip(sc.ID, now)
			continue
		}
		if sc.LastTask != "" {
			if lt, err := d.st.GetTask(sc.LastTask); err == nil && (lt.Status == proto.StatusQueued || lt.Status == proto.StatusRunning) {
				log.Printf("schedule %s: previous run %s still %s, skipping", sc.ID, lt.ID, lt.Status)
				d.schedSkip(sc.ID, now)
				continue
			}
		}
		if _, err := d.st.GetProject(sc.Project); err != nil {
			log.Printf("schedule %s: project %s: %v", sc.ID, sc.Project, err)
			d.schedSkip(sc.ID, now)
			continue
		}
		t, err := d.startScheduled(proto.Request{Op: "run", Project: sc.Project, Prompt: sc.Prompt, Source: schedSource})
		if err != nil {
			log.Printf("schedule %s: %v", sc.ID, err)
			d.schedSkip(sc.ID, now)
			continue
		}
		if err := d.st.SetScheduleRun(sc.ID, now, t.ID); err != nil {
			log.Printf("schedule %s: %v", sc.ID, err)
		}
		log.Printf("schedule %s: started task %s in %s", sc.ID, t.ID, sc.Project)
	}
}

// randB32 returns n random characters from the task-id alphabet.
func randB32(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = b32[int(b[i])%32]
	}
	return string(b), nil
}

// scheduleAdd validates and stores a schedule.
func (d *Daemon) scheduleAdd(req proto.Request) (proto.Schedule, error) {
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		return proto.Schedule{}, errors.New("empty prompt")
	}
	cr, err := ParseCron(req.Cron)
	if err != nil {
		return proto.Schedule{}, err
	}
	pname := req.Project
	if pname == "" {
		ps, _ := d.st.ListProjects()
		if len(ps) != 1 {
			return proto.Schedule{}, errors.New("project required")
		}
		pname = ps[0].Name
	}
	if _, err := d.st.GetProject(pname); err != nil {
		return proto.Schedule{}, fmt.Errorf("project %q does not exist on the board", pname)
	}
	var id string
	for i := 0; i < 20 && id == ""; i++ {
		c, err := randB32(6)
		if err != nil {
			return proto.Schedule{}, err
		}
		if !d.st.ScheduleExists(c) {
			id = c
		}
	}
	if id == "" {
		return proto.Schedule{}, errors.New("could not allocate schedule id")
	}
	sc := proto.Schedule{ID: id, Project: pname, Prompt: prompt, Cron: strings.TrimSpace(req.Cron), CreatedAt: d.clock()}
	if err := d.st.InsertSchedule(sc); err != nil {
		return sc, err
	}
	if n := cr.Next(sc.CreatedAt.In(d.loc())); !n.IsZero() {
		sc.NextRun = &n
	}
	return sc, nil
}

func (d *Daemon) scheduleList() ([]proto.Schedule, error) {
	scs, err := d.st.ListSchedules()
	if err != nil {
		return nil, err
	}
	loc := d.loc()
	for i := range scs {
		if cr, err := ParseCron(scs[i].Cron); err == nil {
			if n := cr.Next(d.schedRef(scs[i]).In(loc)); !n.IsZero() {
				scs[i].NextRun = &n
			}
		}
	}
	return scs, nil
}

// dispatchSched serves the schedule, budget and claude-update ops for dispatchOp.
// handled is false for any other op.
func (d *Daemon) dispatchSched(ctx context.Context, req proto.Request, one func(proto.Response) error) (handled bool, err error) {
	switch req.Op {
	case "schedule.add":
		sc, err := d.scheduleAdd(req)
		if err != nil {
			return true, err
		}
		return true, one(proto.Response{Schedule: &sc})
	case "schedule.ls":
		scs, err := d.scheduleList()
		if err != nil {
			return true, err
		}
		return true, one(proto.Response{Schedules: scs})
	case "schedule.rm":
		if req.ID == "" {
			return true, errors.New("schedule id required")
		}
		if err := d.st.DeleteSchedule(req.ID); err != nil {
			return true, err
		}
		return true, one(proto.Response{})
	case "budget":
		r, err := d.budgetReport()
		if err != nil {
			return true, err
		}
		return true, one(proto.Response{Budget: &r})
	case "budget.set":
		if err := d.budgetSet(req.Settings); err != nil {
			return true, err
		}
		r, err := d.budgetReport()
		if err != nil {
			return true, err
		}
		return true, one(proto.Response{Budget: &r})
	case "claude.update":
		u, err := d.claudeUpdate(ctx, req.DryRun)
		if err != nil {
			return true, err
		}
		return true, one(proto.Response{Update: &u})
	}
	return false, nil
}
