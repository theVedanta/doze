package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/theVedanta/lidless/internal/proto"
	"github.com/theVedanta/lidless/internal/remote"
)

// offlineWrap turns "could not reach the board" into "board offline; last seen <time>".
func offlineWrap(err error) error {
	if remote.IsOffline(err) {
		return fmt.Errorf("%s (%v)", remote.OfflineMessage(), oneLineStr(err.Error()))
	}
	return err
}

const budgetUsage = `usage: lidless budget                          spend today / 7d / 30d per project
       lidless budget set daily=<usd> task=<usd>  0 turns a limit off`

func cmdBudget(args []string) error {
	cfg, err := load()
	if err != nil {
		return err
	}
	req := proto.Request{Op: "budget"}
	if len(args) > 0 {
		if args[0] != "set" || len(args) < 2 {
			return errors.New(budgetUsage)
		}
		req = proto.Request{Op: "budget.set", Settings: map[string]string{}}
		for _, kv := range args[1:] {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || k == "" {
				return fmt.Errorf("expected key=value, got %q\n%s", kv, budgetUsage)
			}
			req.Settings[k] = v
		}
	}
	resp, err := cfg.Call(req)
	if err != nil {
		return offlineWrap(err)
	}
	if resp.Budget == nil {
		return errors.New("empty budget")
	}
	fmt.Print(formatBudget(resp.Budget))
	return nil
}

func usd(v float64) string { return fmt.Sprintf("$%.2f", v) }

// formatBudget renders `lidless budget`.
func formatBudget(b *proto.BudgetReport) string {
	var sb strings.Builder
	lim := func(v float64) string {
		if v <= 0 {
			return "off"
		}
		return usd(v)
	}
	fmt.Fprintf(&sb, "daily budget  %s   per task  %s\n", lim(b.DailyUSD), lim(b.TaskUSD))
	line := fmt.Sprintf("last 24h      %s", usd(b.Last24hUSD))
	if b.DailyUSD > 0 {
		line += " of " + usd(b.DailyUSD)
	}
	if b.Paused {
		line += "  (queue paused)"
	}
	sb.WriteString(line + "\n\n")
	w := len("PROJECT")
	for _, p := range b.Projects {
		if len(p.Project) > w {
			w = len(p.Project)
		}
	}
	fmt.Fprintf(&sb, "%s  %9s  %9s  %9s\n", pad("PROJECT", w), "TODAY", "7D", "30D")
	for _, p := range b.Projects {
		fmt.Fprintf(&sb, "%s  %9s  %9s  %9s\n", pad(p.Project, w), usd(p.Today), usd(p.Week), usd(p.Month))
	}
	fmt.Fprintf(&sb, "%s  %9s  %9s  %9s\n", pad("total", w), usd(b.TodayUSD), usd(b.Week), usd(b.Month))
	return sb.String()
}

func cmdUpdateClaude(args []string) error {
	check := false
	for _, a := range args {
		switch a {
		case "--check", "-c":
			check = true
		default:
			return errors.New("usage: lidless update-claude [--check]")
		}
	}
	cfg, err := load()
	if err != nil {
		return err
	}
	if !check {
		fmt.Fprintln(os.Stderr, "updating claude on the board (waits for running tasks, installs, smoke-tests; can take a few minutes)...")
	}
	resp, err := cfg.Call(proto.Request{Op: "claude.update", DryRun: check})
	if err != nil {
		return offlineWrap(err)
	}
	if resp.Update == nil {
		return errors.New("empty response")
	}
	fmt.Println(resp.Update.Message)
	if resp.Update.RolledBack {
		return ErrSilent
	}
	return nil
}
