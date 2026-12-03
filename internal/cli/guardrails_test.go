package cli

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

func TestFormatSchedules(t *testing.T) {
	if formatSchedules(nil, time.UTC) != "no schedules\n" {
		t.Fatal("empty")
	}
	next := time.Date(2026, 6, 11, 3, 0, 0, 0, time.UTC)
	last := time.Date(2026, 6, 10, 3, 0, 0, 0, time.UTC)
	out := formatSchedules([]proto.Schedule{
		{ID: "abc123", Project: "myapp", Cron: "0 3 * * *", Prompt: "run the tests", NextRun: &next, LastRunAt: &last, LastTask: "t1"},
		{ID: "def456", Project: "x", Cron: "@weekly", Prompt: "bump deps", NextRun: &next},
	}, time.UTC)
	for _, want := range []string{"ID", "abc123", "0 3 * * *", "Jun 11 03:00", "Jun 10 03:00 t1", "run the tests", "@weekly"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
}

func TestFormatBudget(t *testing.T) {
	out := formatBudget(&proto.BudgetReport{DailyUSD: 10, TaskUSD: 0, Last24hUSD: 12.5, TodayUSD: 3, Week: 20, Month: 40, Paused: true,
		Projects: []proto.ProjectCost{{Project: "myapp", Today: 3, Week: 20, Month: 40}}})
	for _, want := range []string{"daily budget  $10.00", "per task  off", "$12.50 of $10.00", "queue paused", "myapp", "$40.00", "total"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
}

func TestFormatStatusShowsPause(t *testing.T) {
	out := formatStatus(&proto.Status{QueuePaused: true, PauseReason: "daily budget reached ($5.00 / $5.00)"}, false)
	if !strings.Contains(out, "paused: daily budget reached") {
		t.Fatal(out)
	}
	if strings.Contains(formatStatus(&proto.Status{}, false), "paused") {
		t.Fatal("no pause row when running")
	}
}

func TestOfflineWrap(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	err := offlineWrap(errors.New("board unreachable (q@x): ssh: connect timed out"))
	if !strings.Contains(err.Error(), "board offline; last seen never") {
		t.Fatal(err)
	}
	if got := offlineWrap(errors.New("task zzz not found")); got.Error() != "task zzz not found" {
		t.Fatalf("daemon errors must pass through: %v", got)
	}
}
