package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

// Guardrails: the dispatcher holds the queue (tasks stay queued, running ones continue)
// while the rolling 24h spend is over daily_budget_usd, the board is too hot, or a
// claude update is in progress.

const (
	budgetWindow    = 24 * time.Hour
	budgetNotifyGap = 6 * time.Hour
)

// guardPoll is how often a held dispatcher re-evaluates the guards (a var for tests).
var guardPoll = 5 * time.Second

func (c *Config) applyGuardDefaults() {
	if c.ThermalPauseC <= 0 {
		c.ThermalPauseC = 80
	}
	if c.ThermalResumeC <= 0 || c.ThermalResumeC >= c.ThermalPauseC {
		c.ThermalResumeC = c.ThermalPauseC - 10
	}
	if c.ClaudeUpdateCheckDays == 0 {
		c.ClaudeUpdateCheckDays = 7
	}
}

// guardState is the daemon's guardrail state.
type guardState struct {
	mu              sync.Mutex
	thermalPaused   bool
	thermalNotified bool
	budgetNotified  time.Time
	updating        bool
	// seams for tests
	temp func() float64
}

func (d *Daemon) clock() time.Time {
	if d.clk != nil {
		return d.clk()
	}
	return time.Now()
}

// thermalNext applies hysteresis: pause above pauseC, resume below resumeC, else keep.
func thermalNext(paused bool, tempC, pauseC, resumeC float64) bool {
	switch {
	case tempC > pauseC:
		return true
	case tempC < resumeC:
		return false
	}
	return paused
}

// budgetHeld reports whether spend has reached the daily budget (0 = off).
func budgetHeld(spent, budget float64) bool { return budget > 0 && spent >= budget }

// maxThermalC is the hottest thermal zone (0 when the board exposes none).
func maxThermalC() float64 {
	zones, _ := filepath.Glob("/sys/class/thermal/thermal_zone*/temp")
	var m float64
	for _, z := range zones {
		if c, ok := parseMilliTemp(readStr(z)); ok && c > m {
			m = c
		}
	}
	return m
}

func (d *Daemon) tempC() float64 {
	if d.grd.temp != nil {
		return d.grd.temp()
	}
	return maxThermalC()
}

// evalGuard re-reads the config, updates the thermal hysteresis and sends the (throttled)
// notifications. It returns whether new tasks must wait, and why.
func (d *Daemon) evalGuard() (paused bool, reason string) {
	d.reloadConfig()
	cfg := d.config()
	now := d.clock()
	g := &d.grd
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.updating {
		return true, "claude update in progress"
	}
	temp := d.tempC()
	was := g.thermalPaused
	g.thermalPaused = thermalNext(g.thermalPaused, temp, cfg.ThermalPauseC, cfg.ThermalResumeC)
	if g.thermalPaused && !was {
		g.thermalNotified = false
	}
	if !g.thermalPaused {
		g.thermalNotified = false
	}
	if g.thermalPaused {
		if !g.thermalNotified {
			g.thermalNotified = true
			d.notifyText("lidless: queue paused (hot)", fmt.Sprintf("board at %.0f°C (> %.0f°C); not starting new tasks until below %.0f°C", temp, cfg.ThermalPauseC, cfg.ThermalResumeC), "fire")
		}
		return true, fmt.Sprintf("thermal: %.0f°C (resumes below %.0f°C)", temp, cfg.ThermalResumeC)
	}
	if cfg.DailyBudgetUSD > 0 {
		spent := d.st.CostSince(now.Add(-budgetWindow))
		if budgetHeld(spent, cfg.DailyBudgetUSD) {
			if g.budgetNotified.IsZero() || now.Sub(g.budgetNotified) >= budgetNotifyGap {
				g.budgetNotified = now
				d.notifyText("lidless: daily budget reached", fmt.Sprintf("daily budget reached ($%.2f / $%.2f); queue paused", spent, cfg.DailyBudgetUSD), "money_with_wings")
			}
			return true, fmt.Sprintf("daily budget reached ($%.2f / $%.2f)", spent, cfg.DailyBudgetUSD)
		}
	}
	return false, ""
}

// holdForGuard blocks while the guards say the queue must wait. False means ctx ended.
func (d *Daemon) holdForGuard(ctx context.Context) bool {
	for {
		if paused, _ := d.evalGuard(); !paused {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(guardPoll):
		}
	}
}

// guardLoop keeps the pause state (and its notifications) current even when the queue
// is empty.
func (d *Daemon) guardLoop(ctx context.Context) {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		d.evalGuard()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// setUpdating holds (or releases) the queue for a claude update.
func (d *Daemon) setUpdating(v bool) {
	d.grd.mu.Lock()
	d.grd.updating = v
	d.grd.mu.Unlock()
}

// ---- budget report / config ----

func startOfDay(t time.Time) time.Time {
	y, m, dd := t.Date()
	return time.Date(y, m, dd, 0, 0, 0, 0, t.Location())
}

func buildBudget(rows []CostRow, now time.Time, loc *time.Location, daily, task float64) proto.BudgetReport {
	r := proto.BudgetReport{DailyUSD: daily, TaskUSD: task}
	today := startOfDay(now.In(loc))
	week, month := now.Add(-7*24*time.Hour), now.Add(-30*24*time.Hour)
	day := now.Add(-budgetWindow)
	per := map[string]*proto.ProjectCost{}
	for _, c := range rows {
		pc := per[c.Project]
		if pc == nil {
			pc = &proto.ProjectCost{Project: c.Project}
			per[c.Project] = pc
		}
		if !c.At.Before(day) {
			r.Last24hUSD += c.USD
		}
		if !c.At.Before(today) {
			r.TodayUSD += c.USD
			pc.Today += c.USD
		}
		if !c.At.Before(week) {
			r.Week += c.USD
			pc.Week += c.USD
		}
		if !c.At.Before(month) {
			r.Month += c.USD
			pc.Month += c.USD
		}
	}
	for _, pc := range per {
		if pc.Month > 0 || pc.Week > 0 || pc.Today > 0 {
			r.Projects = append(r.Projects, *pc)
		}
	}
	sort.Slice(r.Projects, func(i, j int) bool {
		if r.Projects[i].Month != r.Projects[j].Month {
			return r.Projects[i].Month > r.Projects[j].Month
		}
		return r.Projects[i].Project < r.Projects[j].Project
	})
	return r
}

func (d *Daemon) budgetReport() (proto.BudgetReport, error) {
	d.reloadConfig()
	now := d.clock()
	rows, err := d.st.EndedCostSince(now.Add(-30 * 24 * time.Hour))
	if err != nil {
		return proto.BudgetReport{}, err
	}
	cfg := d.config()
	r := buildBudget(rows, now, d.loc(), cfg.DailyBudgetUSD, cfg.MaxBudgetUSD)
	r.Paused = budgetHeld(r.Last24hUSD, cfg.DailyBudgetUSD)
	return r, nil
}

// budgetSet writes daily/task budgets (USD, 0 = off) into config.json, keeping every
// other key as it is, and reloads the config.
func (d *Daemon) budgetSet(settings map[string]string) error {
	keys := map[string]string{"daily": "daily_budget_usd", "task": "max_budget_usd"}
	upd := map[string]float64{}
	for k, v := range settings {
		jk, ok := keys[k]
		if !ok {
			return fmt.Errorf("unknown budget setting %q (daily, task)", k)
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || f < 0 {
			return fmt.Errorf("%s=%q: want a USD amount >= 0 (0 turns it off)", k, v)
		}
		upd[jk] = f
	}
	if len(upd) == 0 {
		return errors.New("usage: budget set daily=<usd> task=<usd>")
	}
	path := filepath.Join(d.dir, "config.json")
	raw := map[string]any{}
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &raw); err != nil {
			return fmt.Errorf("config.json: %w", err)
		}
	}
	for k, v := range upd {
		raw[k] = v
	}
	out, _ := json.MarshalIndent(raw, "", "  ")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	d.reloadConfig()
	return nil
}

// pauseState is what status reports.
func (d *Daemon) pauseState() (bool, string) { return d.evalGuard() }
