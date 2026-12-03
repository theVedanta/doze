package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

func TestRepos(t *testing.T) {
	d, _ := newTestDaemon(t)
	old := listGitHub
	t.Cleanup(func() { listGitHub = old; ghRepos = repoCache{} })
	ghRepos = repoCache{}
	now := time.Now()
	listGitHub = func(context.Context) ([]Repo, error) {
		return []Repo{
			{FullName: "me/old", PushedAt: now.Add(-48 * time.Hour)},
			{FullName: "me/app", PushedAt: now},
		}, nil
	}
	if err := d.st.InsertProject(proto.Project{Name: "app", Remote: "github.com/me/app", Mirror: d.mirrorPath("app"), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	rs, err := d.repos(context.Background(), false)
	if err != nil || len(rs) != 2 {
		t.Fatal(rs, err)
	}
	if rs[0].FullName != "me/app" || rs[0].Project != "app" || rs[1].Project != "" {
		t.Fatalf("order/project marks wrong: %+v", rs)
	}
	for _, in := range []string{"me/app", "https://github.com/me/app.git", "github.com/me/app/"} {
		if name, err := d.projectForRepo(in); err != nil || name != "app" {
			t.Errorf("%q: %q %v", in, name, err)
		}
	}
	for _, bad := range []string{"", "me", "me/../x", "-x/y", "a/b/c"} {
		if _, err := d.projectForRepo(bad); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func TestWebBaseURL(t *testing.T) {
	cases := []struct{ dns, addr, want string }{
		{"uno-q.tail1.ts.net", "100.1.2.3:80", "http://uno-q.tail1.ts.net"},
		{"uno-q.tail1.ts.net", "100.1.2.3:7777", "http://uno-q.tail1.ts.net:7777"},
		{"", "100.1.2.3:80", "http://100.1.2.3"},
		{"", "100.1.2.3:7777", "http://100.1.2.3:7777"},
	}
	for _, c := range cases {
		if got := webBaseURL(c.dns, c.addr); got != c.want {
			t.Errorf("%q %q: %q want %q", c.dns, c.addr, got, c.want)
		}
	}
}
