package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/theVedanta/lidless/internal/proto"
)

func TestSelfUpdateNeedsRepo(t *testing.T) {
	d, _ := newTestDaemon(t)
	if _, err := d.selfUpdate(context.Background(), false); err == nil || !strings.Contains(err.Error(), "self_repo") {
		t.Fatalf("want self_repo error, got %v", err)
	}
	srv := httptest.NewServer(d.webHandler())
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/api/self-update", "application/json", nil)
	if err != nil || resp.StatusCode != 400 {
		t.Fatal(err, resp.StatusCode)
	}
}

func TestSelfUpdatePromptOnlyWithRepo(t *testing.T) {
	d, _ := newTestDaemon(t)
	d.webURL.Store("https://uno.example")
	args := strings.Join(d.claudeArgs(proto.Task{ID: "x", Branch: "lidless/x", Prompt: "hi"}, ""), " ")
	if strings.Contains(args, "self-update") || !strings.Contains(args, "not limited to PRs") {
		t.Fatalf("args: %s", args)
	}
	d.cfgMu.Lock()
	d.cfg.SelfRepo = "https://github.com/me/q.git"
	d.cfgMu.Unlock()
	args = strings.Join(d.claudeArgs(proto.Task{ID: "x", Branch: "lidless/x", Prompt: "hi"}, ""), " ")
	if !strings.Contains(args, "This board runs lidless from https://github.com/me/q.git") {
		t.Fatalf("args: %s", args)
	}
}

func TestIsSelfProject(t *testing.T) {
	d, _ := newTestDaemon(t)
	d.cfgMu.Lock()
	d.cfg.SelfRepo = "https://github.com/me/q.git"
	d.cfgMu.Unlock()
	if !d.isSelfProject(proto.Project{Origin: "https://github.com/me/q"}) || d.isSelfProject(proto.Project{Origin: "https://github.com/me/other.git"}) {
		t.Fatal("isSelfProject")
	}
}
