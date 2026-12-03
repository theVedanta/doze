package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

func TestDigestDueWithTZ(t *testing.T) {
	chi, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skip("no tzdata")
	}
	// 2026-12-01 08:30 CST == 14:30 UTC
	at := func(h, m int, loc *time.Location) time.Time { return time.Date(2026, 12, 1, h, m, 0, 0, loc) }
	cases := []struct {
		name string
		now  time.Time
		loc  *time.Location
		last string
		want bool
	}{
		{"before in chicago (UTC clock already past)", at(14, 0, time.UTC), chi, "", false},
		{"exactly at time chicago", at(14, 30, time.UTC), chi, "", true},
		{"at 08:30 same instant in chicago", at(8, 30, chi), chi, "", true},
		{"UTC zone: 09:00 UTC is due", at(9, 0, time.UTC), time.UTC, "", true},
		{"UTC zone: 14:00 UTC is past the window", at(14, 0, time.UTC), time.UTC, "", false},
		{"already sent today", at(9, 0, chi), chi, "2026-12-01", false},
		{"sent yesterday", at(9, 0, chi), chi, "2026-11-30", true},
		{"missed by 2h still sends", at(10, 30, chi), chi, "", true},
		{"missed by 4h skipped", at(12, 45, chi), chi, "", false},
	}
	for _, c := range cases {
		got, day := digestDue(c.now, "08:30", c.loc, c.last)
		if got != c.want {
			t.Errorf("%s: due=%v want %v (day %s)", c.name, got, c.want, day)
		}
	}
	if due, _ := digestDue(at(9, 0, chi), "", chi, ""); due {
		t.Error("empty digest_time must be off")
	}
	if due, _ := digestDue(at(9, 0, chi), "25:99", chi, ""); due {
		t.Error("bad digest_time must be off")
	}
}

func TestNextDigestAt(t *testing.T) {
	chi, err := time.LoadLocation("America/Chicago")
	if err != nil {
		t.Skip("no tzdata")
	}
	now := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC) // 09:00 in Chicago, after 08:30
	next, ok := nextDigestAt(now, "08:30", chi)
	want := time.Date(2026, 12, 2, 8, 30, 0, 0, chi)
	if !ok || !next.Equal(want) {
		t.Errorf("next = %v want %v", next, want)
	}
	now = time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC) // 07:00 Chicago
	next, _ = nextDigestAt(now, "08:30", chi)
	if !next.Equal(time.Date(2026, 12, 1, 8, 30, 0, 0, chi)) {
		t.Errorf("next = %v", next)
	}
	if _, ok := nextDigestAt(now, "nope", chi); ok {
		t.Error("bad time accepted")
	}
}

func TestDigestMessage(t *testing.T) {
	if _, ok := digestMessage(proto.Digest{}, "http://w"); ok {
		t.Error("empty digest must be skipped")
	}
	var lines []string
	for i := 0; i < 15; i++ {
		lines = append(lines, "line")
	}
	m, ok := digestMessage(proto.Digest{Lines: lines}, "http://w")
	if !ok || !strings.Contains(m.Title, "15 tasks") || !strings.HasSuffix(m.Body, "+3 more") || m.Click != "http://w" {
		t.Errorf("msg = %+v", m)
	}
	m, _ = digestMessage(proto.Digest{Lines: []string{"x"}}, "")
	if !strings.Contains(m.Title, "1 task") || strings.Contains(m.Title, "tasks") {
		t.Errorf("title = %q", m.Title)
	}
}
