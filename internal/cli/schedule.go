package cli

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

const scheduleUsage = `usage: lidless schedule add <project> "<cron>" "<prompt>"
       lidless schedule ls
       lidless schedule rm <id>
cron: 5 fields (minute hour day-of-month month day-of-week) or @hourly @daily @weekly;
evaluated in the board's tz (config key "tz", default UTC). Example:
  lidless schedule add myapp "0 3 * * *" "run the test suite, fix what's broken, open a PR"`

func cmdSchedule(args []string) error {
	if len(args) == 0 {
		return errors.New(scheduleUsage)
	}
	cfg, err := load()
	if err != nil {
		return err
	}
	switch args[0] {
	case "add":
		if len(args) != 4 {
			return errors.New(scheduleUsage)
		}
		resp, err := cfg.Call(proto.Request{Op: "schedule.add", Project: args[1], Cron: args[2], Prompt: args[3]})
		if err != nil {
			return err
		}
		fmt.Print(formatScheduleAdded(resp.Schedule))
		return nil
	case "ls":
		resp, err := cfg.Call(proto.Request{Op: "schedule.ls"})
		if err != nil {
			return offlineWrap(err)
		}
		fmt.Print(formatSchedules(resp.Schedules, time.Local))
		return nil
	case "rm":
		if len(args) != 2 {
			return errors.New("usage: lidless schedule rm <id>")
		}
		if _, err := cfg.Call(proto.Request{Op: "schedule.rm", ID: args[1]}); err != nil {
			return err
		}
		fmt.Printf("removed schedule %s\n", args[1])
		return nil
	}
	return fmt.Errorf("unknown schedule command %q\n%s", args[0], scheduleUsage)
}

func fmtWhen(t *time.Time, loc *time.Location) string {
	if t == nil || t.IsZero() {
		return "-"
	}
	return t.In(loc).Format("Jan 2 15:04")
}

func formatScheduleAdded(s *proto.Schedule) string {
	if s == nil {
		return "schedule added\n"
	}
	next := ""
	if s.NextRun != nil {
		next = ", next run " + fmtWhen(s.NextRun, time.Local)
	}
	return fmt.Sprintf("✓ schedule %s: %s in %s%s\n", s.ID, s.Cron, s.Project, next)
}

// formatSchedules renders `lidless schedule ls`.
func formatSchedules(ss []proto.Schedule, loc *time.Location) string {
	if len(ss) == 0 {
		return "no schedules\n"
	}
	wp, wc := len("PROJECT"), len("CRON")
	for _, s := range ss {
		if l := len(s.Project); l > wp {
			wp = l
		}
		if l := len(s.Cron); l > wc {
			wc = l
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s  %s  %s  %s  %s\n", pad("ID", 6), pad("PROJECT", wp), pad("CRON", wc), pad("NEXT", 12), pad("LAST", 12), "PROMPT")
	for _, s := range ss {
		last := fmtWhen(s.LastRunAt, loc)
		if s.LastTask != "" && s.LastRunAt != nil {
			last += " " + s.LastTask
		}
		fmt.Fprintf(&b, "%s  %s  %s  %s  %s  %s\n", pad(s.ID, 6), pad(s.Project, wp), pad(s.Cron, wc),
			pad(fmtWhen(s.NextRun, loc), 12), pad(last, 12), truncate(s.Prompt, 50))
	}
	return b.String()
}
