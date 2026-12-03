package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

func TestFormatAuth(t *testing.T) {
	out := formatAuth(&proto.AuthInfo{GHUser: "me", GHScopes: []string{"repo", "workflow"}, GitName: "A B", GitEmail: "a@b.c", CredHelper: "https://github.com: !gh auth git-credential"}, false)
	for _, w := range []string{"me  scopes: repo, workflow", "A B <a@b.c>", "not set", "gh auth git-credential"} {
		if !strings.Contains(out, w) {
			t.Errorf("missing %q in\n%s", w, out)
		}
	}
	if !strings.Contains(formatAuth(&proto.AuthInfo{}, false), "not logged in") {
		t.Error("logged-out hint")
	}
}

func TestCardShowsPR(t *testing.T) {
	now := time.Now()
	tk := &proto.Task{ID: "abc", Project: "p", Status: proto.StatusDone, Branch: "lidless/abc", PRURL: "https://github.com/a/b/pull/3", PushedAt: &now}
	if out := formatCard(tk, nil, "", false, true); !strings.Contains(out, "PR: https://github.com/a/b/pull/3") {
		t.Fatalf("no PR line:\n%s", out)
	}
	tk.PRURL, tk.PublishError = "", "push failed: nope"
	if out := formatCard(tk, nil, "", false, true); !strings.Contains(out, "publish failed: push failed: nope") {
		t.Fatalf("no error line:\n%s", out)
	}
}
