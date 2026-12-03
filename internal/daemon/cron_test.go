package daemon

import (
	"testing"
	"time"
)

func mustLoc(t *testing.T, name string) *time.Location {
	t.Helper()
	l, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func next(t *testing.T, expr string, from time.Time) time.Time {
	t.Helper()
	c, err := ParseCron(expr)
	if err != nil {
		t.Fatalf("%q: %v", expr, err)
	}
	return c.Next(from)
}

func TestCronParseErrors(t *testing.T) {
	for _, bad := range []string{"", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *",
		"* * * * 8", "5-1 * * * *", "*/0 * * * *", "a * * * *", "1,,2 * * * *", "@never", "*/x * * * *"} {
		if _, err := ParseCron(bad); err == nil {
			t.Errorf("%q should not parse", bad)
		}
	}
}

func TestCronNextBasic(t *testing.T) {
	u := time.UTC
	at := func(y int, m time.Month, d, h, mi int) time.Time { return time.Date(y, m, d, h, mi, 0, 0, u) }
	base := at(2026, 6, 10, 12, 30) // a Wednesday
	cases := []struct {
		expr string
		want time.Time
	}{
		{"* * * * *", at(2026, 6, 10, 12, 31)},
		{"*/15 * * * *", at(2026, 6, 10, 12, 45)},
		{"30 12 * * *", at(2026, 6, 11, 12, 30)}, // strictly after
		{"0 3 * * *", at(2026, 6, 11, 3, 0)},
		{"@daily", at(2026, 6, 11, 0, 0)},
		{"@hourly", at(2026, 6, 10, 13, 0)},
		{"@weekly", at(2026, 6, 14, 0, 0)}, // Sunday
		{"@monthly", at(2026, 7, 1, 0, 0)},
		{"0 9-17/4 * * *", at(2026, 6, 10, 13, 0)},
		{"0 9-17/4 * * 1-5", at(2026, 6, 10, 13, 0)},
		{"5,35 * * * *", at(2026, 6, 10, 12, 35)},
		{"0 0 * * 7", at(2026, 6, 14, 0, 0)},   // 7 = Sunday
		{"0 0 * * sun", at(2026, 6, 14, 0, 0)}, // names
		{"0 0 1 jan *", at(2027, 1, 1, 0, 0)},
		{"10/20 * * * *", at(2026, 6, 10, 12, 50)}, // a/n: from a to max
		{"0 0 29 2 *", at(2028, 2, 29, 0, 0)},      // leap day
		{"0 0 13 * 5", at(2026, 6, 12, 0, 0)},      // dom OR dow: Friday the 12th comes first
		{"0 0 13 * *", at(2026, 6, 13, 0, 0)},
		{"0 0 * 6 mon", at(2026, 6, 15, 0, 0)},
	}
	for _, c := range cases {
		if got := next(t, c.expr, base); !got.Equal(c.want) {
			t.Errorf("%q: got %s want %s", c.expr, got, c.want)
		}
	}
	if got := next(t, "0 0 31 2 *", base); !got.IsZero() {
		t.Errorf("impossible date should be zero, got %s", got)
	}
}

func TestCronNextTimezone(t *testing.T) {
	ist := mustLoc(t, "Asia/Kolkata") // +05:30
	from := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC).In(ist)
	got := next(t, "0 9 * * *", from)
	if want := time.Date(2026, 6, 10, 9, 0, 0, 0, ist); !got.Equal(want) {
		t.Fatalf("got %s want %s", got, want)
	}
	if got.UTC().Hour() != 3 || got.UTC().Minute() != 30 {
		t.Fatalf("not 03:30Z: %s", got.UTC())
	}
	if got.Location() != ist {
		t.Fatal("result must stay in the input location")
	}
}

func TestCronNextDST(t *testing.T) {
	ny := mustLoc(t, "America/New_York")
	at := func(y int, m time.Month, d, h, mi int) time.Time { return time.Date(y, m, d, h, mi, 0, 0, ny) }

	// Spring forward 2026-03-08: 02:00-03:00 does not exist. A 02:30 job skips that day.
	if got := next(t, "30 2 * * *", at(2026, 3, 7, 12, 0)); !got.Equal(at(2026, 3, 9, 2, 30)) {
		t.Errorf("spring-forward 02:30: got %s", got)
	}
	// 03:30 exists on that day, and is 1h30 of real time after 01:00 EST.
	got := next(t, "30 3 * * *", at(2026, 3, 8, 1, 0))
	if !got.Equal(at(2026, 3, 8, 3, 30)) || got.Hour() != 3 {
		t.Errorf("spring-forward 03:30: got %s", got)
	}
	// Hourly across the gap: 01:00 EST -> 03:00 EDT (02:00 does not exist).
	if got := next(t, "0 * * * *", at(2026, 3, 8, 1, 0)); !got.Equal(at(2026, 3, 8, 3, 0)) || got.Sub(at(2026, 3, 8, 1, 0)) != time.Hour {
		t.Errorf("hourly across gap: got %s", got)
	}

	// Fall back 2026-11-01: 01:00-02:00 happens twice. A 01:30 job fires once, at the first 01:30.
	first := next(t, "30 1 * * *", at(2026, 11, 1, 0, 0))
	if first.Format("MST") != "EDT" || first.Hour() != 1 || first.Minute() != 30 {
		t.Fatalf("fall-back first: got %s", first)
	}
	// Asking again from that moment must not give the second 01:30 (EST); it is the next day.
	again := next(t, "30 1 * * *", first)
	if !again.Equal(at(2026, 11, 2, 1, 30)) {
		t.Errorf("fall-back should fire once: got %s", again)
	}
	// ...and also from inside the repeated hour (EST side).
	est := first.Add(time.Hour)
	if est.Format("MST") != "EST" {
		t.Fatalf("setup: %s", est)
	}
	if got := next(t, "30 1 * * *", est.Add(-time.Minute*45)); !got.Equal(at(2026, 11, 2, 1, 30)) {
		t.Errorf("from repeated hour: got %s", got)
	}
	// A 03:00 daily job on fall-back day is 4h after midnight EDT.
	if got := next(t, "0 3 * * *", at(2026, 11, 1, 0, 0)); got.Sub(at(2026, 11, 1, 0, 0)) != 4*time.Hour {
		t.Errorf("03:00 on fall-back day: got %s", got)
	}
}
