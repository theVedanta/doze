package daemon

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

func feedFixture(t *testing.T) *runState {
	t.Helper()
	f, err := os.Open("testdata/real-task.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rs := &runState{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		rs.feed(sc.Bytes())
	}
	return rs
}

func TestRealTaskIsDoneWithOneDenial(t *testing.T) {
	rs := feedFixture(t)
	if rs.Result == nil {
		t.Fatal("no result")
	}
	st, msg := finalStatus(rs, false, false, "", "")
	if st != proto.StatusDone || msg != "" {
		t.Fatalf("status %s %q, want done", st, msg)
	}
	ds := rs.Result.denials()
	if len(ds) != 1 || ds[0].Tool != "Bash" || ds[0].Input != "python3 - <<'EOF'" {
		t.Fatalf("denials %+v", ds)
	}
}

func TestSummarizeInput(t *testing.T) {
	long := strings.Repeat("x", 300)
	if got := summarizeInput(map[string]any{"command": long + "\nsecond"}); len([]rune(got)) != 120 {
		t.Errorf("len %d", len([]rune(got)))
	}
	if got := summarizeInput(map[string]any{"file_path": "/a/b.go"}); got != "/a/b.go" {
		t.Error(got)
	}
	if proto.LastParagraph("one\n\ntwo\nthree\n") != "two\nthree" {
		t.Error("LastParagraph")
	}
}

func TestStoreMigratesOldDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lidless.db")
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	// simulate a pre-denials database
	if _, err := st.db.Exec(`ALTER TABLE tasks DROP COLUMN denials`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`ALTER TABLE tasks DROP COLUMN question`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	tk := proto.Task{ID: "abc123", Project: "p", Prompt: "x", Status: proto.StatusDone, Branch: "lidless/abc123",
		CreatedAt: time.Now(), Denials: []proto.Denial{{Tool: "Bash", Input: "ls"}}, Question: "q?"}
	if err := st.InsertTask(tk); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetTask("abc123")
	if err != nil || len(got.Denials) != 1 || got.Denials[0].Input != "ls" || got.Question != "q?" {
		t.Fatalf("%+v %v", got, err)
	}
}

// Regression: following a task that already finished must replay the whole log, then
// send the Done frame carrying the task.
func TestFollowFinishedTaskReplaysLog(t *testing.T) {
	d, _ := newTestDaemon(t)
	tk, _, err := d.createRun(proto.Request{Op: "run", Project: "proj", Prompt: "say hello"})
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, d, tk.ID, proto.StatusDone)
	// replace the log with the real transcript (138 lines, some > 64 KiB buffers' worth)
	b, _ := os.ReadFile("testdata/real-task.jsonl")
	if err := os.WriteFile(d.logPath(tk.ID), b, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, op := range []proto.Request{{Op: "logs", TaskID: tk.ID, Follow: true}, {Op: "logs", TaskID: tk.ID}} {
		var logs int
		var done *proto.Task
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := d.dispatchOp(ctx, op, func(r proto.Response) error {
			if r.Log != "" {
				logs++
			}
			if r.Done {
				done = r.Task
			}
			return nil
		})
		cancel()
		if err != nil || logs != 138 || done == nil || done.ID != tk.ID {
			t.Fatalf("follow=%v: err %v logs %d done %v", op.Follow, err, logs, done)
		}
	}
}

func TestEnsureExcludeIdempotent(t *testing.T) {
	d, _ := newTestDaemon(t)
	tk, _, _ := d.createRun(proto.Request{Op: "run", Project: "proj", Prompt: "DIRTY work"})
	waitStatus(t, d, tk.ID, proto.StatusDone)
	wt := d.worktree(tk.ID)
	for i := 0; i < 3; i++ {
		if err := ensureExclude(wt); err != nil {
			t.Fatal(err)
		}
	}
	p, _ := d.st.GetProject("proj")
	b, _ := os.ReadFile(filepath.Join(p.Mirror, "info", "exclude"))
	if n := strings.Count(string(b), excludeBegin); n != 1 {
		t.Fatalf("marker count %d:\n%s", n, b)
	}
	os.WriteFile(filepath.Join(wt, ".bashrc"), []byte("x"), 0o644)
	os.MkdirAll(filepath.Join(wt, ".claude"), 0o755)
	os.WriteFile(filepath.Join(wt, ".claude", "s.json"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(wt, ".idea"), nil, 0o644)
	os.WriteFile(filepath.Join(wt, ".gitignore"), []byte("x"), 0o644)
	out, _ := exec.Command("git", "-C", wt, "status", "--porcelain").Output()
	if strings.Contains(string(out), ".bashrc") || strings.Contains(string(out), ".claude") || strings.Contains(string(out), ".idea") || !strings.Contains(string(out), ".gitignore") {
		t.Fatalf("status:\n%s", out)
	}
}
