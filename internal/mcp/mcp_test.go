package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/theVedanta/lidless/internal/cli"
	"github.com/theVedanta/lidless/internal/proto"
)

type fakeBoard struct {
	calls []proto.Request
	err   error
}

func (f *fakeBoard) Call(r proto.Request) (*proto.Response, error) {
	f.calls = append(f.calls, r)
	if f.err != nil {
		return nil, f.err
	}
	switch r.Op {
	case "ls":
		return &proto.Response{OK: true, Tasks: []proto.Task{
			{ID: "aaa111", Project: "p", Status: proto.StatusDone, Commits: 2, PRURL: "https://x/pr/1"},
			{ID: "bbb222", Project: "p", Status: proto.StatusRunning},
		}}, nil
	case "get":
		return &proto.Response{OK: true, Task: &proto.Task{ID: r.TaskID, Project: "p", Status: proto.StatusNeedsInput, Result: "which db?\n\nSQLite or Postgres?"}}, nil
	}
	return &proto.Response{OK: true}, nil
}

func (f *fakeBoard) Stream(r proto.Request, fn func(proto.Response) error) error { return f.err }

func session(t *testing.T, s *Server, lines ...string) []map[string]any {
	t.Helper()
	var out bytes.Buffer
	if err := s.Serve(strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	var res []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("non-JSON on stdout: %q", l)
		}
		res = append(res, m)
	}
	return res
}

func byID(rs []map[string]any, id float64) map[string]any {
	for _, r := range rs {
		if r["id"] == id {
			return r
		}
	}
	return nil
}

func newServer(b *fakeBoard) *Server {
	return &Server{Board: b,
		Start: func(o cli.StartOpts) (proto.Task, string, error) {
			return proto.Task{ID: "abc123", Project: "proj", Branch: "lidless/abc123", Status: proto.StatusQueued}, "uncommitted changes are not sent", nil
		},
		Pull: func(id, repo string) (string, error) { return "pulled " + id, nil },
	}
}

func TestHandshakeListCall(t *testing.T) {
	b := &fakeBoard{}
	rs := session(t, newServer(b),
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"board_tasks","arguments":{"status":"done"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"board_run","arguments":{"prompt":"x","repo_path":"/r"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"board_show","arguments":{"id":"zzz999"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"bogus"}`,
	)
	if len(rs) != 7 { // the notification gets no reply
		t.Fatalf("got %d replies", len(rs))
	}
	init := byID(rs, 1)["result"].(map[string]any)
	if init["protocolVersion"] != "2025-03-26" || init["capabilities"].(map[string]any)["tools"] == nil {
		t.Errorf("initialize: %v", init)
	}
	tools := byID(rs, 3)["result"].(map[string]any)["tools"].([]any)
	var names []string
	for _, x := range tools {
		names = append(names, x.(map[string]any)["name"].(string))
	}
	want := "board_run board_tasks board_show board_logs board_stop board_diff board_pull board_status board_digest board_preview board_schedule"
	if strings.Join(names, " ") != want {
		t.Errorf("tools = %v", names)
	}
	text := func(id float64) string {
		return byID(rs, id)["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	}
	if !strings.Contains(text(4), "aaa111") || strings.Contains(text(4), "bbb222") {
		t.Errorf("board_tasks filter: %s", text(4))
	}
	if !strings.Contains(text(5), `"id": "abc123"`) || !strings.Contains(text(5), "warning") {
		t.Errorf("board_run: %s", text(5))
	}
	if !strings.Contains(text(6), "needs_input") || !strings.Contains(text(6), "SQLite or Postgres?") {
		t.Errorf("board_show: %s", text(6))
	}
	if e := byID(rs, 7)["error"].(map[string]any); e["code"] != float64(-32601) {
		t.Errorf("unknown method: %v", e)
	}
}

func TestOfflineIsToolError(t *testing.T) {
	b := &fakeBoard{err: errors.New("board unreachable (q@h): timeout")}
	rs := session(t, newServer(b), `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"board_status","arguments":{}}}`)
	r := rs[0]["result"].(map[string]any)
	if r["isError"] != true || !strings.Contains(r["content"].([]any)[0].(map[string]any)["text"].(string), "board offline; last seen") {
		t.Errorf("got %v", r)
	}
}

func TestScheduleTool(t *testing.T) {
	b := &fakeBoard{}
	s := newServer(b)
	call := func(id int, args string) map[string]any {
		rs := session(t, s, `{"jsonrpc":"2.0","id":`+string(rune('0'+id))+`,"method":"tools/call","params":{"name":"board_schedule","arguments":`+args+`}}`)
		return byID(rs, float64(id))
	}
	call(1, `{"action":"add","project":"p","cron":"0 3 * * *","prompt":"run tests"}`)
	call(2, `{"action":"ls"}`)
	call(3, `{"action":"rm","id":"abc123"}`)
	bad := call(4, `{"action":"add","project":"p"}`)
	if len(b.calls) != 3 {
		t.Fatalf("calls: %+v", b.calls)
	}
	if r := b.calls[0]; r.Op != "schedule.add" || r.Project != "p" || r.Cron != "0 3 * * *" || r.Prompt != "run tests" {
		t.Fatalf("%+v", r)
	}
	if b.calls[1].Op != "schedule.ls" || b.calls[2].Op != "schedule.rm" || b.calls[2].ID != "abc123" {
		t.Fatalf("%+v", b.calls)
	}
	if res, _ := bad["result"].(map[string]any); res == nil || res["isError"] != true {
		t.Fatalf("add without cron should be a tool error: %v", bad)
	}
	found := false
	for _, tl := range toolDefs() {
		found = found || tl.Name == "board_schedule"
	}
	if !found {
		t.Fatal("board_schedule not listed")
	}
}

func TestRunSlowUploadIsNotOffline(t *testing.T) {
	b := &fakeBoard{}
	s := newServer(b)
	s.CallTimeout, s.RunTimeout = time.Second, 50*time.Millisecond
	s.Start = func(cli.StartOpts) (proto.Task, string, error) {
		time.Sleep(time.Second)
		return proto.Task{}, "", nil
	}
	_, err := s.callTool("board_run", json.RawMessage(`{"prompt":"x","repo_path":"/r"}`))
	if err == nil || strings.Contains(err.Error(), "offline") || !strings.Contains(err.Error(), "online") {
		t.Fatalf("slow upload: %v", err)
	}
	if len(b.calls) == 0 || b.calls[0].Op != "status" {
		t.Errorf("expected a status probe first: %v", b.calls)
	}

	off := &fakeBoard{err: errors.New("board unreachable (q@h): timeout")}
	so := newServer(off)
	so.CallTimeout = time.Second
	if _, err := so.callTool("board_run", json.RawMessage(`{"prompt":"x"}`)); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Errorf("unreachable board should say offline: %v", err)
	}
}
