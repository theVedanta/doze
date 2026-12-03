package daemon

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
	"github.com/theVedanta/lidless/internal/web"
)

// syncOrigin/fetchBase/setProject must not clobber gc's columns with a stale row copy.
func TestOriginWritesDoNotClobberGCColumns(t *testing.T) {
	d, src := newTestDaemon(t)
	stale := mustProject(t, d, "proj") // copy read before gc writes
	d.st.TouchProject("proj")
	d.st.SetProjectSize("proj", 1234)
	d.st.SetProjectEvicted("proj", true, 77)
	fresh := mustProject(t, d, "proj")

	origin := filepath.Join(t.TempDir(), "o.git")
	sh(t, "", "clone", "-q", "--bare", src, origin)
	if err := d.syncOrigin(&stale, origin); err != nil {
		t.Fatal(err)
	}
	stale.DefaultBranch = ""
	if _, err := d.fetchBase(stale); err != nil {
		t.Fatal(err)
	}
	if _, err := d.setProject(proto.Request{Name: "proj", Settings: map[string]string{"publish": "push", "preview": "make dev"}}); err != nil {
		t.Fatal(err)
	}
	got := mustProject(t, d, "proj")
	if got.SizeMB != 77 || !got.Evicted || !got.LastUsedAt.Equal(fresh.LastUsedAt) {
		t.Fatalf("gc columns clobbered: %+v (want %+v)", got, fresh)
	}
	if got.Origin != origin || got.DefaultBranch != "main" || got.Publish != "push" || got.PreviewCmd != "make dev" {
		t.Fatalf("origin/settings not written: %+v", got)
	}
}

// A task branch made with a custom branch_prefix that is not on origin blocks eviction.
func TestMirrorSafeToEvictHonoursBranchPrefix(t *testing.T) {
	d, src := newTestDaemon(t)
	p, _ := addOriginProject(t, d, src, "pfx")
	d.cfgMu.Lock()
	d.cfg.BranchPrefix = "agent/"
	d.cfgMu.Unlock()
	mkBranch(t, p.Mirror, "agent/abc123", time.Hour)
	if ok, why := d.mirrorSafeToEvict(p, 14*24*time.Hour); ok {
		t.Fatal("young unpushed agent/ branch must block eviction")
	} else if !strings.Contains(why, "agent/abc123") {
		t.Fatalf("why = %q", why)
	}
	// a task created under another prefix earlier is still checked via its stored Branch
	d.cfgMu.Lock()
	d.cfg.BranchPrefix = "lidless/"
	d.cfgMu.Unlock()
	now := time.Now()
	d.st.InsertTask(proto.Task{ID: "abc123", Project: "pfx", Prompt: "x", Status: proto.StatusDone,
		Branch: "agent/abc123", CreatedAt: now, EndedAt: &now})
	if ok, _ := d.mirrorSafeToEvict(p, 14*24*time.Hour); ok {
		t.Fatal("stored task branch must be checked after the prefix changed")
	}
}

// gc must skip (not race) a project whose task creation holds the project lock.
func TestEvictionSkipsProjectInUse(t *testing.T) {
	d, src := newTestDaemon(t)
	p, _ := addOriginProject(t, d, src, "busy")
	setLastUsed(t, d, "busy", 30*24*time.Hour)
	l := d.projectLock("busy")
	l.RLock()
	if err := d.evictMirror("busy", time.Hour); !errors.Is(err, errProjectInUse) {
		t.Fatalf("evictMirror under lock: %v", err)
	}
	l.RUnlock()
	if !dirExists(p.Mirror) {
		t.Fatal("mirror evicted while in use")
	}
	if err := d.evictMirror("busy", time.Hour); err != nil {
		t.Fatal(err)
	}
	if dirExists(p.Mirror) {
		t.Fatal("mirror should be evicted once free")
	}
}

func writeGz(t *testing.T, path, content string) {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	zw.Write([]byte(content))
	zw.Close()
	if err := os.WriteFile(path, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// gc-archived logs stay readable (lidless logs, web SSE) and a follow-up restores them.
func TestGzippedLogReadableAndRestored(t *testing.T) {
	d, _ := newTestDaemon(t)
	now := time.Now()
	id := "oldgz"
	os.MkdirAll(d.taskDir(id), 0o755)
	d.st.InsertTask(proto.Task{ID: id, Project: "proj", Prompt: "x", Status: proto.StatusDone, Branch: "lidless/" + id,
		CreatedAt: now, EndedAt: &now})
	writeGz(t, d.logPath(id)+".gz", "{\"a\":1}\n{\"b\":2}\n")
	for _, follow := range []bool{false, true} {
		var lines []string
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := d.tailLog(ctx, id, 0, follow, func(l string) error { lines = append(lines, l); return nil })
		cancel()
		if err != nil || strings.Join(lines, "|") != `{"a":1}|{"b":2}` {
			t.Fatalf("follow=%v: %v %q", follow, err, lines)
		}
	}
	restoreLog(d.logPath(id))
	if b, _ := os.ReadFile(d.logPath(id)); string(b) != "{\"a\":1}\n{\"b\":2}\n" || isFile(d.logPath(id)+".gz") {
		t.Fatalf("restore: %q", b)
	}
}

// The PR URL must already be on the task when its status first reads done, so followers
// (lidless run -f / board_show / web SSE end frame) show it.
func TestPublishCompletesBeforeDone(t *testing.T) {
	d, _, _ := publishEnv(t)
	tk, _, err := d.createRun(proto.Request{Project: "proj", Prompt: "do the thing"})
	if err != nil {
		t.Fatal(err)
	}
	x := waitStatus(t, d, tk.ID, proto.StatusDone)
	if x.PRURL == "" || x.PushedAt == nil {
		t.Fatalf("done before publish finished: %+v", x)
	}
}

func TestWebCardShowsPR(t *testing.T) {
	s := string(web.Index)
	for _, want := range []string{"t.pr_url", "t.publish_error"} {
		if !strings.Contains(s, want) {
			t.Fatalf("index.html does not render %s", want)
		}
	}
}
