package daemon

import (
	"strings"
	"testing"

	"github.com/theVedanta/lidless/internal/proto"
)

func TestNotifyMsgLayout(t *testing.T) {
	m, ok := notifyMsg(proto.Task{ID: "04b6be", Project: "demo-app", Status: proto.StatusDone, Title: "Add contributing section",
		ElapsedSec: 24, Commits: 1, CostUSD: 0.21, Source: "mcp", Branch: "lidless/04b6be",
		PRURL: "https://github.com/a/b/pull/2", Result: "I added a **Contributing** section.\n\nDetails..."}, "http://w")
	if !ok || m.Title != "demo-app · Add contributing section" {
		t.Fatalf("title %q", m.Title)
	}
	want := "Done in 24s · 1 commit · $0.21 · from Claude\nPR #2 · lidless/04b6be\n\nI added a Contributing section."
	if m.Body != want {
		t.Errorf("body:\n%s\nwant:\n%s", m.Body, want)
	}
	if m.Click != "https://github.com/a/b/pull/2" {
		t.Errorf("click %q", m.Click)
	}

	q, _ := notifyMsg(proto.Task{ID: "x1", Project: "p", Status: proto.StatusNeedsInput, Prompt: "pick a db for the cache layer",
		Question: "SQLite or Postgres?"}, "http://w")
	if q.Priority != "high" || !strings.HasPrefix(q.Body, "Needs your answer") || !strings.HasSuffix(q.Body, "SQLite or Postgres?") ||
		q.Title != "p · Pick a db for the cache layer" || q.Click != "http://w/#x1" {
		t.Errorf("needs_input: %+v", q)
	}
	if _, ok := notifyMsg(proto.Task{Status: proto.StatusRunning}, ""); ok {
		t.Error("running tasks must not notify")
	}
}
