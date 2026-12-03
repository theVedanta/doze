package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

func TestParseAndStatus(t *testing.T) {
	cases := []struct {
		name   string
		lines  []string
		status proto.TaskStatus
		cost   float64
	}{
		{"ok", []string{`{"type":"system","subtype":"init","session_id":"s1"}`,
			`{"type":"result","subtype":"success","result":"All done.","total_cost_usd":0.5,"num_turns":3,"session_id":"s1"}`}, proto.StatusDone, 0.5},
		{"question", []string{`{"type":"result","subtype":"success","result":"Should I use A or B?\n","total_cost_usd":0.1}`}, proto.StatusNeedsInput, 0.1},
		{"denials", []string{`{"type":"result","subtype":"success","result":"Could not run it.","permission_denials":[{"tool_name":"Bash"}]}`}, proto.StatusDone, 0},
		{"multi-paragraph question", []string{`{"type":"result","subtype":"success","result":"Did stuff.\n\nWhich one?\n"}`}, proto.StatusNeedsInput, 0},
		{"question mid-text", []string{`{"type":"result","subtype":"success","result":"Why? Because.\nDone."}`}, proto.StatusDone, 0},
		{"waiting subtype", []string{`{"type":"result","subtype":"waiting_for_input","result":"hold on"}`}, proto.StatusNeedsInput, 0},
		{"denial and failure", []string{`{"type":"result","subtype":"success","is_error":true,"result":"x","permission_denials":[{"tool_name":"Bash"}]}`}, proto.StatusFailed, 0},
		{"error subtype", []string{`{"type":"result","subtype":"error_max_turns","is_error":true,"result":""}`}, proto.StatusFailed, 0},
		{"is_error question", []string{`{"type":"result","subtype":"success","is_error":true,"result":"Auth failed?"}`}, proto.StatusFailed, 0},
		{"no result", []string{`{"type":"system","subtype":"init","session_id":"s1"}`, `garbage`}, proto.StatusFailed, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rs := &runState{}
			for _, l := range c.lines {
				rs.feed([]byte(l))
			}
			st, _ := finalStatus(rs, false, false, "hang", "")
			if st != c.status {
				t.Fatalf("status %s want %s", st, c.status)
			}
			if rs.Result != nil && rs.Result.TotalCostUSD != c.cost {
				t.Fatalf("cost %v", rs.Result.TotalCostUSD)
			}
		})
	}
	rs := &runState{}
	if st, msg := finalStatus(rs, false, true, "hung!", ""); st != proto.StatusFailed || msg != "hung!" {
		t.Fatal("hang")
	}
	if st, _ := finalStatus(rs, true, true, "", ""); st != proto.StatusStopped {
		t.Fatal("stopped wins")
	}
}

func TestProcParsing(t *testing.T) {
	i0, t0, ok := parseCPUStat("cpu  100 0 100 700 100 0 0 0 0 0\ncpu0 1 1 1 1\n")
	if !ok || i0 != 800 || t0 != 1000 {
		t.Fatalf("%d %d %v", i0, t0, ok)
	}
	i1, t1, _ := parseCPUStat("cpu  150 0 150 800 100 0 0 0 0 0\n")
	if p := cpuPercent(i0, t0, i1, t1); p < 49.9 || p > 50.1 {
		t.Fatalf("cpu %v", p)
	}
	m := parseMeminfo("MemTotal: 3774464 kB\nMemFree: 100000 kB\nMemAvailable: 1774464 kB\nSwapTotal: 1887436 kB\nSwapFree: 887436 kB\n")
	if m.MemTotal != 3686 || m.MemUsed != 1953 || m.SwapTotal != 1843 || m.SwapUsed != 976 {
		t.Fatalf("%+v", m)
	}
	if v := parseLoad1("0.52 0.40 0.30 1/200 1234\n"); v != 0.52 {
		t.Fatal(v)
	}
	if c, ok := parseMilliTemp("48500\n"); !ok || c != 48.5 {
		t.Fatal(c)
	}
	up, _ := parseUptime("93784.12 1000.0\n")
	if s := formatUptime(up); s != "1d 2h 3m" {
		t.Fatal(s)
	}
}

func TestParseRoute(t *testing.T) {
	r, err := parseRoute([]byte(`{"type":"result","result":"","structured_output":{"project":"a","confidence":0.9,"reason":"x"}}`))
	if err != nil || r.Project != "a" {
		t.Fatal(r, err)
	}
	r, err = parseRoute([]byte(`{"result":"Sure: {\"project\":\"b\",\"confidence\":0.5,\"reason\":\"y\"} ok"}`))
	if err != nil || r.Project != "b" {
		t.Fatal(r, err)
	}
	if _, err := parseRoute([]byte(`{"result":"nope"}`)); err == nil {
		t.Fatal("want error")
	}
}

func TestNormalizeRemote(t *testing.T) {
	for in, want := range map[string]string{
		"git@github.com:User/Repo.git":         "github.com/User/Repo",
		"https://GitHub.com/User/Repo/":        "github.com/User/Repo",
		"ssh://git@github.com/User/Repo.git":   "github.com/User/Repo",
		"https://user:pw@host.example/a/b.git": "host.example/a/b",
	} {
		if got := normalizeRemote(in); got != want {
			t.Errorf("%s -> %s want %s", in, got, want)
		}
	}
	if baseName("git@github.com:u/repo.git") != "repo" {
		t.Fatal("basename")
	}
}

func TestStoreCRUD(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), "lidless.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now()
	for i, id := range []string{"aaa", "bbb", "ccc"} {
		if err := st.InsertTask(proto.Task{ID: id, Project: "p", Prompt: "x", Status: proto.StatusQueued, Branch: "lidless/" + id,
			CreatedAt: now.Add(time.Duration(i) * time.Second), BaseSHA: "abc"}); err != nil {
			t.Fatal(err)
		}
	}
	ts, _ := st.ListTasks(50)
	if len(ts) != 3 || ts[0].ID != "ccc" {
		t.Fatalf("newest first: %+v", ts)
	}
	q, _ := st.TasksByStatus(proto.StatusQueued)
	if q[0].ID != "aaa" {
		t.Fatal("fifo")
	}
	got, err := st.Mutate("bbb", func(t *proto.Task) { t.Status, t.CostUSD, t.StartedAt = proto.StatusRunning, 1.5, &now })
	if err != nil || got.Status != proto.StatusRunning {
		t.Fatal(err)
	}
	g, _ := st.GetTask("bbb")
	if g.CostUSD != 1.5 || g.StartedAt == nil || g.BaseSHA != "abc" || st.CountStatus(proto.StatusRunning) != 1 {
		t.Fatalf("%+v", g)
	}
	if _, err := st.GetTask("zzz"); err == nil {
		t.Fatal("want not found")
	}
	if err := st.InsertProject(proto.Project{Name: "p", Remote: "h/p", Mirror: "/m", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if p, ok := st.ProjectByRemote("h/p"); !ok || p.Name != "p" {
		t.Fatal("by remote")
	}
}

// ---- end-to-end with fake claude ----

func sh(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func newTestDaemon(t *testing.T) (*Daemon, string) {
	t.Helper()
	// Keep git from forking background gc/maintenance that outlives the test's TempDir.
	// Ignore the developer's global git config (hooks such as git-ai write into the
	// repo asynchronously and race with TempDir cleanup).
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "gc.autoDetach")
	t.Setenv("GIT_CONFIG_VALUE_0", "false")
	t.Setenv("GIT_CONFIG_KEY_1", "maintenance.autoDetach")
	t.Setenv("GIT_CONFIG_VALUE_1", "false")
	root := t.TempDir()
	src := filepath.Join(root, "src")
	os.MkdirAll(src, 0o755)
	sh(t, src, "init", "-q", "--initial-branch=main")
	os.WriteFile(filepath.Join(src, "README"), []byte("hi\n"), 0o644)
	sh(t, src, "add", "-A")
	sh(t, src, "commit", "-q", "-m", "init")

	fake, _ := filepath.Abs("testdata/fake-claude.sh")
	off := false
	cfg := Config{ClaudeBin: fake, UseSystemd: &off, MaxConcurrent: 2}
	cfg.applyDefaults()
	d, err := newDaemon(filepath.Join(root, "data"), cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); d.runs.Wait(); d.st.Close() })
	d.start(ctx)
	if _, err := d.addProject(proto.Request{URL: src, Name: "proj"}); err != nil {
		t.Fatal(err)
	}
	return d, src
}

func waitStatus(t *testing.T, d *Daemon, id string, want proto.TaskStatus) proto.Task {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		tk, _ := d.st.GetTask(id)
		if tk.Status == want {
			return tk
		}
		if tk.Status.Terminal() {
			t.Fatalf("task ended %s (%s), want %s", tk.Status, tk.Error, want)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", want)
	return proto.Task{}
}

func TestEndToEnd(t *testing.T) {
	d, _ := newTestDaemon(t)
	tk, _, err := d.createRun(proto.Request{Op: "run", Project: "proj", Prompt: "say hello"})
	if err != nil {
		t.Fatal(err)
	}
	tk = waitStatus(t, d, tk.ID, proto.StatusDone)
	if tk.SessionID != "sess-1" || tk.CostUSD != 0.0123 || tk.Turns != 2 || tk.Commits != 1 || !strings.HasPrefix(tk.Result, "Done") {
		t.Fatalf("%+v", tk)
	}
	diff, sum, err := d.diff(tk.ID)
	if err != nil || !strings.Contains(diff, "hello from say hello") || !strings.Contains(sum, "feat: add hello") {
		t.Fatalf("diff %q %q %v", diff, sum, err)
	}
	// stream the log
	var lines []string
	if err := d.tailLog(context.Background(), tk.ID, 0, true, func(l string) error { lines = append(lines, l); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 4 {
		t.Fatalf("log lines: %d", len(lines))
	}
	// follow-up reuses session and worktree; cost is replaced, not added
	tk2, _, err := d.createRun(proto.Request{Op: "run", ContinueID: tk.ID, Prompt: "again"})
	if err != nil || tk2.ID != tk.ID {
		t.Fatal(err)
	}
	tk2 = waitStatus(t, d, tk.ID, proto.StatusDone)
	if tk2.CostUSD != 0.0123 || tk2.Commits != 2 {
		t.Fatalf("followup %+v", tk2)
	}
	if !strings.Contains(tailFile(d.logPath(tk.ID), 100000), `"type":"q_followup"`) {
		t.Fatal("marker missing")
	}
	if tk2.Prompt != "say hello" {
		t.Fatalf("original prompt overwritten: %q", tk2.Prompt)
	}
	if lastFollowupPrompt(d.logPath(tk.ID)) != "again" {
		t.Fatal("follow-up prompt not in marker")
	}
	// cleanup removes worktree, keeps branch
	if _, err := d.cleanup(tk.ID); err != nil {
		t.Fatal(err)
	}
	if dirExists(d.worktree(tk.ID)) {
		t.Fatal("worktree still there")
	}
	p, _ := d.st.GetProject("proj")
	if _, err := gitT(p.Mirror, "rev-parse", "--verify", "lidless/"+tk.ID); err != nil {
		t.Fatal("branch gone")
	}
}

func TestNeedsInputAndAutoCommit(t *testing.T) {
	d, _ := newTestDaemon(t)
	a, _, _ := d.createRun(proto.Request{Op: "run", Project: "proj", Prompt: "please ASK me"})
	b, _, _ := d.createRun(proto.Request{Op: "run", Project: "proj", Prompt: "DIRTY work"})
	ta := waitStatus(t, d, a.ID, proto.StatusNeedsInput)
	if ta.Commits != 1 || ta.Question != "Which file should I edit?" {
		t.Fatalf("%+v", ta)
	}
	tb := waitStatus(t, d, b.ID, proto.StatusDone)
	if tb.Commits != 1 { // fake wrote an uncommitted file; daemon auto-committed it
		t.Fatalf("auto-commit: %+v", tb)
	}
}

func TestStopQueuedAndEnsure(t *testing.T) {
	d, _ := newTestDaemon(t)
	p, err := d.ensureProject(proto.Request{Remote: "git@github.com:me/thing.git"})
	if err != nil || p.Name != "thing" || p.Remote != "github.com/me/thing" {
		t.Fatalf("%+v %v", p, err)
	}
	p2, _ := d.ensureProject(proto.Request{Remote: "https://github.com/me/thing"})
	if p2.Name != "thing" {
		t.Fatal("ensure should match by normalized remote")
	}
	if _, _, err := d.createRun(proto.Request{Op: "run", Project: "thing", Prompt: "x"}); err == nil {
		t.Fatal("empty mirror should refuse run without base_ref")
	}
	if _, err := d.stopTask("nope"); err == nil {
		t.Fatal("want error")
	}
}

func TestWebAPI(t *testing.T) {
	d, _ := newTestDaemon(t)
	srv := httptest.NewServer(d.webHandler())
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/api/run", "application/json", strings.NewReader(`{"project":"proj","prompt":"web hello"}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatal(err, resp.StatusCode)
	}
	var tk proto.Task
	json.NewDecoder(resp.Body).Decode(&tk)
	resp.Body.Close()
	waitStatus(t, d, tk.ID, proto.StatusDone)
	r, _ := http.Get(srv.URL + "/api/tasks/" + tk.ID + "/log")
	body, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if !strings.Contains(string(body), "event: end") || !strings.Contains(string(body), `"type":"result"`) {
		t.Fatalf("sse: %s", body)
	}
	r, _ = http.Get(srv.URL + "/")
	b, _ := io.ReadAll(r.Body)
	if !strings.Contains(string(b), "<title>lidless</title>") {
		t.Fatal("index")
	}
}

func TestSocketRPC(t *testing.T) {
	d, _ := newTestDaemon(t)
	short, err := os.MkdirTemp("", "qs")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(short)
	d.dir = short // unix socket paths are length-limited; mirrors already registered by absolute path
	t.Setenv("LIDLESS_DATA_DIR", short)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.serveSocket(ctx)
	for i := 0; i < 50 && !fileExists(filepath.Join(short, "lidless.sock")); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	var out strings.Builder
	if err := RPCClient(strings.NewReader(`{"op":"projects.ls"}`), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"name":"proj"`) {
		t.Fatalf("got %s", out.String())
	}
	out.Reset()
	RPCClient(strings.NewReader(`{"op":"bogus"}`), &out)
	if !strings.Contains(out.String(), "unknown op") {
		t.Fatalf("got %s", out.String())
	}
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// TestCLIFlowSeams mimics what internal/cli does over the wire: projects.ensure, push main +
// refs/lidless/base/<id> into the bare mirror, run with base_ref and a CLI-made hex id, then fetch lidless/<id>.
// Also `-p <new>` on a fresh board auto-creates a seeded project.
func TestCLIFlowSeams(t *testing.T) {
	d, src := newTestDaemon(t)
	p, err := d.ensureProject(proto.Request{Op: "projects.ensure", Remote: "local/src", Name: "src"})
	if err != nil {
		t.Fatal(err)
	}
	id := "a1b2c3"
	sh(t, src, "push", "-q", p.Mirror, "HEAD:refs/heads/main")
	sh(t, src, "push", "-q", p.Mirror, "HEAD:refs/lidless/base/"+id)
	tk, _, err := d.createRun(proto.Request{Op: "run", Project: p.Name, TaskID: id, BaseRef: "refs/lidless/base/" + id, Prompt: "say hi"})
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, d, tk.ID, proto.StatusDone)
	sh(t, src, "fetch", "-q", p.Mirror, "lidless/"+id+":lidless/"+id)
	if _, err := d.cleanup(id); err != nil {
		t.Fatal(err)
	}

	tk, _, err = d.createRun(proto.Request{Op: "run", Project: "demo", Prompt: "add a README"})
	if err != nil {
		t.Fatal(err)
	}
	tk = waitStatus(t, d, tk.ID, proto.StatusDone)
	if tk.Project != "demo" || tk.Commits != 1 {
		t.Fatalf("%+v", tk)
	}
	if _, _, err := d.createRun(proto.Request{Op: "run", Project: "../evil", Prompt: "x"}); err == nil {
		t.Fatal("invalid name accepted")
	}
}
