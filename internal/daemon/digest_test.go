package daemon

import (
	"testing"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

func TestDigestLines(t *testing.T) {
	now := time.Now()
	ago := func(m int) *time.Time { x := now.Add(-time.Duration(m) * time.Minute); return &x }
	ts := []proto.Task{
		{ID: "37cb0d", Project: "demo-app", Status: proto.StatusDone, Commits: 2, PRURL: "https://gh/pr/9", EndedAt: ago(5)},
		{ID: "n1", Project: "p", Status: proto.StatusNeedsInput, Question: "which db?", EndedAt: ago(4)},
		{ID: "f1", Project: "p", Status: proto.StatusFailed, Error: "boom\nstack", EndedAt: ago(3)},
		{ID: "old", Project: "p", Status: proto.StatusDone, EndedAt: ago(500)},
		{ID: "run", Project: "p", Status: proto.StatusRunning},
	}
	dg := buildDigest(ts, now.Add(-time.Hour), now)
	want := []string{
		"✓ demo-app · Task 37cb0d · PR https://gh/pr/9 (37cb0d)",
		"? p · Task n1 (n1) needs your answer: which db?",
		"✗ p · Task f1 (f1) failed: boom",
	}
	if len(dg.Lines) != len(want) {
		t.Fatalf("lines = %q", dg.Lines)
	}
	for i := range want {
		if dg.Lines[i] != want[i] {
			t.Errorf("line %d = %q want %q", i, dg.Lines[i], want[i])
		}
	}
}
