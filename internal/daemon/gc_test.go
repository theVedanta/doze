package daemon

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

const mb = 1 << 20

// walkFS is a fake filesystem of a fixed capacity: free = capacity - bytes under path.
// Deleting real files in the data dir therefore frees "space".
type walkFS struct{ capBytes int64 }

func (w walkFS) FreeGB(path string) float64 {
	var n int64
	_ = filepath.WalkDir(path, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if info, err := e.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return float64(w.capBytes-n) / (1 << 30)
}

type fixedFS struct{ gb float64 }

func (f fixedFS) FreeGB(string) float64 { return f.gb }

// fullFS makes the data dir look completely full right now (free = 0).
func fullFS(t *testing.T, d *Daemon) {
	t.Helper()
	var n int64
	_ = filepath.WalkDir(d.dir, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if info, err := e.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	d.gcx.fs = walkFS{capBytes: n}
}

func gb(mbs float64) float64 { return mbs / 1024 }

func ballast(t *testing.T, path string, mbs int) {
	t.Helper()
	b := make([]byte, mbs*mb)
	_, _ = rand.Read(b)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// addOriginProject registers a project whose mirror is cloned from a local bare "origin".
func addOriginProject(t *testing.T, d *Daemon, src, name string) (proto.Project, string) {
	t.Helper()
	origin := filepath.Join(t.TempDir(), name+"-origin.git")
	sh(t, "", "clone", "-q", "--bare", src, origin)
	sh(t, origin, "config", "uploadpack.allowFilter", "true")
	p, err := d.addProject(proto.Request{URL: origin, Name: name})
	if err != nil {
		t.Fatal(err)
	}
	p.Origin = origin
	if err := d.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
	excludeBallast(t, p)
	return p, origin
}

func excludeBallast(t *testing.T, p proto.Project) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(p.Mirror, "info", "exclude"), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("ballast*\n")
	f.Close()
}

// addWT inserts a task with a real worktree holding mbs MB of ignored ballast.
func addWT(t *testing.T, d *Daemon, proj, id string, st proto.TaskStatus, endedAgo time.Duration, pushed bool, mbs int) {
	t.Helper()
	p, err := d.st.GetProject(proj)
	if err != nil {
		t.Fatal(err)
	}
	sha, err := gitT(p.Mirror, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	wt := d.worktree(id)
	if _, err := gitT(p.Mirror, "worktree", "add", "-q", "-b", "lidless/"+id, wt, sha); err != nil {
		t.Fatal(err)
	}
	ballast(t, filepath.Join(wt, "ballast.bin"), mbs)
	ended := time.Now().Add(-endedAgo)
	tk := proto.Task{ID: id, Project: proj, Prompt: "x", Status: st, Branch: "lidless/" + id,
		CreatedAt: ended.Add(-time.Minute), BaseSHA: sha, EndedAt: &ended}
	if pushed {
		tk.PushedAt = &ended
	}
	os.MkdirAll(d.taskDir(id), 0o755)
	if err := d.st.InsertTask(tk); err != nil {
		t.Fatal(err)
	}
}

// mkBranch creates refs/heads/<name> in the mirror on an empty-tree commit dated age ago.
func mkBranch(t *testing.T, mirror, name string, age time.Duration) string {
	t.Helper()
	date := time.Now().Add(-age).Format(time.RFC3339)
	cmd := exec.Command("git", "commit-tree", "4b825dc642cb6eb9a060e54bf8d69288fbee4904", "-m", "wip")
	cmd.Dir = mirror
	cmd.Env = append(gitEnv(), "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.TrimSpace(string(out))
	sh(t, mirror, "update-ref", "refs/heads/"+name, sha)
	return sha
}

func setLastUsed(t *testing.T, d *Daemon, name string, ago time.Duration) {
	t.Helper()
	p, _ := d.st.GetProject(name)
	p.LastUsedAt = time.Now().Add(-ago)
	if err := d.st.UpdateProject(p); err != nil {
		t.Fatal(err)
	}
}

func kinds(rep proto.GCReport) []string {
	var out []string
	for _, e := range rep.Events {
		out = append(out, e.Kind+":"+e.Target)
	}
	return out
}

func fixtureForOrder(t *testing.T) *Daemon {
	d, _ := newTestDaemon(t)
	cache := filepath.Join(d.dir, "fakecache")
	os.MkdirAll(cache, 0o755)
	ballast(t, filepath.Join(cache, "blob"), 3)
	d.gcx.caches = func() []gcItem {
		return []gcItem{{Kind: "cache", Target: "fakecache", SizeMB: func() int { return duMB(cache) },
			Do: func() error { return os.RemoveAll(cache) }}}
	}
	excludeBallast(t, mustProject(t, d, "proj"))
	addWT(t, d, "proj", "pushA", proto.StatusDone, 5*24*time.Hour, true, 3)
	addWT(t, d, "proj", "pushB", proto.StatusDone, 10*24*time.Hour, true, 3)
	addWT(t, d, "proj", "oldunp", proto.StatusDone, 30*24*time.Hour, false, 3)
	addWT(t, d, "proj", "younunp", proto.StatusDone, 2*24*time.Hour, false, 3)
	fullFS(t, d)
	return d
}

func mustProject(t *testing.T, d *Daemon, name string) proto.Project {
	t.Helper()
	p, err := d.st.GetProject(name)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGCEvictionOrderAndStopAtTarget(t *testing.T) {
	d := fixtureForOrder(t)
	// cache(3) + pushB(3) + pushA(3) = 9 MB >= 7 MB target: stop before the unpushed ones.
	rep := d.runGC(context.Background(), false, gb(7))
	want := []string{"cache:fakecache", "worktree:pushB (proj)", "worktree:pushA (proj)"}
	if got := kinds(rep); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order %v want %v", got, want)
	}
	if rep.FreeGBAfter < gb(7) || rep.FreeGBBefore > gb(1) {
		t.Fatalf("free before %.4f after %.4f", rep.FreeGBBefore, rep.FreeGBAfter)
	}
	for _, id := range []string{"pushA", "pushB"} {
		if dirExists(d.worktree(id)) {
			t.Fatalf("%s worktree should be gone", id)
		}
		tk, err := d.st.GetTask(id)
		if err != nil || !tk.Cleaned {
			t.Fatalf("task row kept and cleaned: %+v %v", tk, err)
		}
	}
	for _, id := range []string{"oldunp", "younunp"} {
		if !dirExists(d.worktree(id)) {
			t.Fatalf("%s worktree must survive (target reached)", id)
		}
	}
	evs, _ := d.st.ListGCEvents(10)
	if len(evs) != 3 || evs[0].Kind != "worktree" || evs[2].Kind != "cache" {
		t.Fatalf("gc_events %+v", evs)
	}
	for _, e := range evs {
		if e.FreedMB < 2 {
			t.Fatalf("freed_mb too small: %+v", e)
		}
	}
	// the gc op with log returns the recorded history
	r, err := d.gcOp(context.Background(), proto.Request{Op: "gc", Settings: map[string]string{"log": "1"}})
	if err != nil || len(r.Events) != 3 {
		t.Fatalf("log op %+v %v", r, err)
	}
}

func TestGCUnpushedOldRemovedYoungKept(t *testing.T) {
	d := fixtureForOrder(t)
	// dirty work in the old unpushed worktree must be committed onto its branch, not lost
	os.WriteFile(filepath.Join(d.worktree("oldunp"), "notes.txt"), []byte("keep me\n"), 0o644)
	rep := d.runGC(context.Background(), false, 1000)
	want := "cache:fakecache,worktree:pushB (proj),worktree:pushA (proj),worktree:oldunp (proj)"
	if got := strings.Join(kinds(rep), ","); !strings.HasPrefix(got, want) {
		t.Fatalf("order %s", got)
	}
	if dirExists(d.worktree("oldunp")) || !dirExists(d.worktree("younunp")) {
		t.Fatal("old unpushed removed, young unpushed kept")
	}
	p := mustProject(t, d, "proj")
	if out, err := gitT(p.Mirror, "show", "lidless/oldunp:notes.txt"); err != nil || out != "keep me" {
		t.Fatalf("uncommitted work lost: %q %v", out, err)
	}
	if _, err := gitT(p.Mirror, "rev-parse", "--verify", "lidless/younunp"); err != nil {
		t.Fatal("branch must stay in mirror")
	}
	// local-only project: warned about, never evicted
	if !strings.Contains(strings.Join(rep.Warnings, "|"), "project proj is local-only") || !dirExists(p.Mirror) {
		t.Fatalf("warnings %v", rep.Warnings)
	}
}

func TestGCProtectsActiveTasks(t *testing.T) {
	d, _ := newTestDaemon(t)
	excludeBallast(t, mustProject(t, d, "proj"))
	addWT(t, d, "proj", "run1", proto.StatusRunning, 40*24*time.Hour, true, 2)
	addWT(t, d, "proj", "que1", proto.StatusQueued, 40*24*time.Hour, true, 2)
	addWT(t, d, "proj", "ask1", proto.StatusNeedsInput, 40*24*time.Hour, true, 2)
	addWT(t, d, "proj", "done1", proto.StatusDone, 40*24*time.Hour, true, 2)
	d.gcx.caches = func() []gcItem { return nil }
	fullFS(t, d)
	d.runGC(context.Background(), false, 1000)
	for _, id := range []string{"run1", "que1", "ask1"} {
		if !dirExists(d.worktree(id)) {
			t.Fatalf("%s must be protected", id)
		}
	}
	if dirExists(d.worktree("done1")) {
		t.Fatal("done1 should be evicted")
	}
}

func TestGCMirrorEvictionRulesAndLRU(t *testing.T) {
	d, src := newTestDaemon(t)
	d.gcx.caches = func() []gcItem { return nil }
	okA, originA := addOriginProject(t, d, src, "oka")
	okB, _ := addOriginProject(t, d, src, "okb")
	young, _ := addOriginProject(t, d, src, "youngp")
	busy, _ := addOriginProject(t, d, src, "busyp")
	recent, _ := addOriginProject(t, d, src, "recentp")

	// okA: a pushed young branch (on origin at same tip) and an old unpushed one -> safe
	mkBranch(t, okA.Mirror, "lidless/pushed", time.Hour)
	sh(t, okA.Mirror, "push", "-q", originA, "lidless/pushed")
	mkBranch(t, okA.Mirror, "lidless/old", 30*24*time.Hour)
	// young: unpushed young branch -> blocked
	mkBranch(t, young.Mirror, "lidless/fresh", time.Hour)
	// busy: queued task
	addWT(t, d, "busyp", "bq", proto.StatusQueued, 0, false, 1)
	_ = busy
	_ = okB

	setLastUsed(t, d, "oka", 5*24*time.Hour)
	setLastUsed(t, d, "okb", 1*24*time.Hour)
	setLastUsed(t, d, "youngp", 9*24*time.Hour)
	setLastUsed(t, d, "busyp", 8*24*time.Hour)
	setLastUsed(t, d, "recentp", time.Minute) // touched just now: protected
	_ = recent
	fullFS(t, d)

	rep := d.runGC(context.Background(), false, 1000)
	var mirrors []string
	for _, e := range rep.Events {
		if e.Kind == "mirror" {
			mirrors = append(mirrors, e.Target)
		}
	}
	if strings.Join(mirrors, ",") != "oka,okb" {
		t.Fatalf("mirror order %v (events %v)", mirrors, kinds(rep))
	}
	for _, n := range []string{"oka", "okb"} {
		p := mustProject(t, d, n)
		if !p.Evicted || dirExists(p.Mirror) {
			t.Fatalf("%s should be evicted: %+v", n, p)
		}
	}
	for _, n := range []string{"youngp", "busyp", "recentp", "proj"} {
		p := mustProject(t, d, n)
		if p.Evicted || !dirExists(p.Mirror) {
			t.Fatalf("%s must stay", n)
		}
	}
	w := strings.Join(rep.Warnings, "|")
	if !strings.Contains(w, "youngp not evicted") || !strings.Contains(w, "proj is local-only") {
		t.Fatalf("warnings %v", rep.Warnings)
	}
}

func TestGCDryRunPlansWithoutDeleting(t *testing.T) {
	d := fixtureForOrder(t)
	// du rounds every item up to whole MB (and counts filesystem blocks), so the target is
	// derived from the measured sizes: one MB more than the cache plus the first worktree
	// (pushB, the oldest pushed one) forces exactly one more item into the plan.
	target := gb(float64(duMB(filepath.Join(d.dir, "fakecache")) + duMB(d.worktree("pushB")) + 1))
	rep := d.runGC(context.Background(), true, target)
	if !rep.DryRun || len(rep.Events) != 3 {
		t.Fatalf("plan %v", kinds(rep))
	}
	if kinds(rep)[0] != "cache:fakecache" || !strings.HasPrefix(rep.Events[1].Note, "plan:") {
		t.Fatalf("plan %+v", rep.Events)
	}
	if rep.FreeGBAfter < target {
		t.Fatalf("simulated free %.4f", rep.FreeGBAfter)
	}
	for _, id := range []string{"pushA", "pushB", "oldunp", "younunp"} {
		if !dirExists(d.worktree(id)) {
			t.Fatalf("dry-run deleted %s", id)
		}
	}
	if _, err := os.Stat(filepath.Join(d.dir, "fakecache")); err != nil {
		t.Fatal("dry-run removed cache")
	}
	if evs, _ := d.st.ListGCEvents(10); len(evs) != 0 {
		t.Fatalf("dry-run recorded events: %+v", evs)
	}
}

func TestGCLogsGzipThenDelete(t *testing.T) {
	d, _ := newTestDaemon(t)
	d.gcx.caches = func() []gcItem { return nil }
	mk := func(id string, ago time.Duration) {
		ended := time.Now().Add(-ago)
		tk := proto.Task{ID: id, Project: "proj", Prompt: "x", Status: proto.StatusDone, Branch: "lidless/" + id,
			CreatedAt: ended.Add(-time.Minute), EndedAt: &ended}
		if err := d.st.InsertTask(tk); err != nil {
			t.Fatal(err)
		}
		os.MkdirAll(d.taskDir(id), 0o755)
	}
	mk("log100", 100*24*time.Hour)
	os.WriteFile(d.logPath("log100"), []byte(strings.Repeat("line\n", 1000)), 0o644)
	mk("log200", 200*24*time.Hour)
	os.WriteFile(d.logPath("log200")+".gz", []byte("x"), 0o644)
	mk("log10", 10*24*time.Hour)
	os.WriteFile(d.logPath("log10"), []byte("recent\n"), 0o644)
	d.gcx.fs = fixedFS{0} // never reaches the target
	rep := d.runGC(context.Background(), false, 1000)
	if len(rep.Events) != 2 {
		t.Fatalf("events %v", kinds(rep))
	}
	if isFile(d.logPath("log100")) || !isFile(d.logPath("log100")+".gz") {
		t.Fatal("log100 should be gzipped")
	}
	f, _ := os.Open(d.logPath("log100") + ".gz")
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	zr.Close()
	f.Close()
	if isFile(d.logPath("log200") + ".gz") {
		t.Fatal("log200 archive should be deleted")
	}
	if !isFile(d.logPath("log10")) {
		t.Fatal("recent log must stay")
	}
}

func TestLazyRecloneFromOrigin(t *testing.T) {
	d, src := newTestDaemon(t)
	d.gcx.caches = func() []gcItem { return nil }
	p, _ := addOriginProject(t, d, src, "rc")
	setLastUsed(t, d, "rc", 3*24*time.Hour)
	if err := d.evictMirror("rc", 14*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if dirExists(p.Mirror) || !mustProject(t, d, "rc").Evicted {
		t.Fatal("not evicted")
	}
	// a new task transparently re-clones and runs
	tk, _, err := d.createRun(proto.Request{Op: "run", Project: "rc", Prompt: "say hello"})
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, d, tk.ID, proto.StatusDone)
	after := mustProject(t, d, "rc")
	if after.Evicted || !mirrorOK(after.Mirror) {
		t.Fatalf("not restored: %+v", after)
	}
	if got, _ := gitT(after.Mirror, "config", "remote.origin.fetch"); got != "+refs/heads/*:refs/heads/*" {
		t.Fatalf("mirror setup not re-applied: %q", got)
	}
	if after.LastUsedAt.IsZero() || time.Since(after.LastUsedAt) > time.Minute {
		t.Fatalf("project not touched: %v", after.LastUsedAt)
	}
	for i := 0; i < 100 && mustProject(t, d, "rc").SizeMB <= 0; i++ { // refreshed just after finish
		time.Sleep(50 * time.Millisecond)
	}
	if mustProject(t, d, "rc").SizeMB <= 0 {
		t.Fatal("size not refreshed after task")
	}
}

func TestEnsureMirrorNoOriginRecreatesEmpty(t *testing.T) {
	d, _ := newTestDaemon(t)
	p := mustProject(t, d, "proj")
	os.RemoveAll(p.Mirror)
	got, err := d.ensureMirror(p)
	if err != nil || !mirrorOK(got.Mirror) {
		t.Fatalf("%v", err)
	}
	if _, err := gitT(got.Mirror, "rev-parse", "--verify", "HEAD"); err == nil {
		t.Fatal("recreated mirror should be empty")
	}
	// ensureProject (CLI push path) heals a missing mirror too
	os.RemoveAll(p.Mirror)
	if _, err := d.ensureProject(proto.Request{Name: "proj", Remote: p.Remote}); err != nil || !mirrorOK(p.Mirror) {
		t.Fatalf("ensureProject: %v", err)
	}
}

func TestEnsureSpace(t *testing.T) {
	d, _ := newTestDaemon(t)
	d.gcx.caches = func() []gcItem { return nil }
	d.gcx.fs = fixedFS{10}
	if err := d.ensureSpace(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	d.gcx.fs = fixedFS{0.5} // below min_free_gb(3), nothing evictable
	err := d.ensureSpace(context.Background(), 0)
	if err == nil || !strings.Contains(err.Error(), "disk full: freed 0.0 GB, need 3.0 GB") || !strings.Contains(err.Error(), "lidless gc --log") {
		t.Fatalf("err %v", err)
	}
	if err := d.ensureSpace(context.Background(), 20); err == nil {
		t.Fatal("needGB above free must fail")
	}
}

func TestTaskFailsFastWhenDiskFull(t *testing.T) {
	d, _ := newTestDaemon(t)
	d.gcx.caches = func() []gcItem { return nil }
	d.gcx.fs = fixedFS{0.1}
	tk, _, err := d.createRun(proto.Request{Op: "run", Project: "proj", Prompt: "say hello"})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		got, _ := d.st.GetTask(tk.ID)
		if got.Status == proto.StatusFailed {
			if !strings.Contains(got.Error, "disk full:") || !strings.Contains(got.Error, "lidless gc --log") {
				t.Fatalf("error %q", got.Error)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("task did not fail fast")
}

func TestStatusDiskBreakdown(t *testing.T) {
	d, src := newTestDaemon(t)
	addOriginProject(t, d, src, "big")
	d.st.SetProjectSize("big", 900)
	d.st.SetProjectSize("proj", 50)
	top := d.topProjects(5)
	if len(top) != 2 || top[0].Name != "big" || top[0].LocalOnly || !top[1].LocalOnly {
		t.Fatalf("%+v", top)
	}
}
