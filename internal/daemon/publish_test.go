package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

func TestHTTPSOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"git@github.com:u/r.git":              "https://github.com/u/r.git",
		"git@github.com:u/r":                  "https://github.com/u/r.git",
		"ssh://git@github.com/u/r.git":        "https://github.com/u/r.git",
		"ssh://git@gitlab.com:2222/g/s/r.git": "https://gitlab.com/g/s/r.git",
		"https://github.com/u/r":              "https://github.com/u/r.git",
		"https://tok:x@github.com/u/r.git":    "https://github.com/u/r.git",
		"/tmp/some/repo":                      "",
		"./rel":                               "",
		"file:///tmp/x":                       "",
		"":                                    "",
	} {
		if got := proto.HTTPSOrigin(in); got != want {
			t.Errorf("HTTPSOrigin(%q)=%q want %q", in, got, want)
		}
	}
}

func TestParseGHStatusAndRepo(t *testing.T) {
	out := "github.com\n  ✓ Logged in to github.com account example-user (keyring)\n  - Active account: true\n  - Token: gho_****\n  - Token scopes: 'gist', 'read:org', 'repo', 'workflow'\n"
	u, sc := parseGHStatus(out)
	if u != "example-user" || strings.Join(sc, ",") != "gist,read:org,repo,workflow" {
		t.Fatalf("got %q %v", u, sc)
	}
	if ghRepoOf("https://github.com/a/b.git") != "github.com/a/b" || ghRepoOf("https://gitlab.com/a/b.git") != "" {
		t.Fatal("ghRepoOf")
	}
	if got := prTitle(proto.Task{Prompt: strings.Repeat("x ", 80)}, []string{"a", "b"}); len(got) != 70 {
		t.Fatalf("title len %d", len(got))
	}
	if prTitle(proto.Task{Prompt: "p"}, []string{"feat: one"}) != "feat: one" {
		t.Fatal("single commit title")
	}
}

func TestIdentityEnv(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	idCache.at = time.Time{}
	if n, e := identity(); n != "lidless agent" || e != "agent@lidless.invalid" {
		t.Fatalf("fallback: %q %q", n, e)
	}
	gc := filepath.Join(t.TempDir(), "gitconfig")
	os.WriteFile(gc, []byte("[user]\n\tname = Real Person\n\temail = real@example.com\n"), 0o644)
	t.Setenv("GIT_CONFIG_GLOBAL", gc)
	idCache.at = time.Time{}
	n, e := identity()
	if n != "Real Person" || e != "real@example.com" {
		t.Fatalf("configured: %q %q", n, e)
	}
	env := strings.Join(gitEnv(), "\n")
	if !strings.Contains(env, "GIT_AUTHOR_NAME=Real Person") || strings.Contains(env, "lidless agent") {
		t.Fatal("gitEnv should carry the configured identity")
	}
	idCache.at = time.Time{}
}

// publishEnv sets up: a HOME with a global gitconfig (identity + insteadOf mapping
// https://github.com/test/repo.git to a local bare origin), a fake gh on PATH, and a daemon
// whose project "proj" has that origin. Returns the daemon, origin path, gh log path.
func publishEnv(t *testing.T) (d *Daemon, origin, ghLog string) {
	t.Helper()
	d, _ = newTestDaemon(t) // sets GIT_CONFIG_GLOBAL=/dev/null etc.
	root := t.TempDir()
	origin = filepath.Join(root, "origin.git")
	sh(t, root, "init", "-q", "--bare", "--initial-branch=main", origin)
	p, _ := d.st.GetProject("proj")
	sh(t, p.Mirror, "push", "-q", origin, "refs/heads/main:refs/heads/main")

	home := filepath.Join(root, "home")
	os.MkdirAll(home, 0o755)
	gc := filepath.Join(home, ".gitconfig")
	os.WriteFile(gc, []byte("[user]\n\tname = Test User\n\temail = test@example.com\n[url \""+origin+"\"]\n\tinsteadOf = https://github.com/test/repo.git\n"), 0o644)
	t.Setenv("GIT_CONFIG_GLOBAL", gc)
	t.Setenv("HOME", home)
	idCache.at = time.Time{}
	t.Cleanup(func() { idCache.at = time.Time{} })

	bin := filepath.Join(root, "bin")
	os.MkdirAll(bin, 0o755)
	ghLog = filepath.Join(root, "gh.log")
	script := `#!/bin/sh
echo "$@" >> "$GHLOG"
case "$1 $2" in
  "auth token") [ -e "$GHLOG.fail" ] && { echo "not logged in" >&2; exit 1; }; echo tok; exit 0 ;;
  "auth status") printf 'github.com\n  ✓ Logged in to github.com account example-user (keyring)\n  - Token scopes: '"'"'gist'"'"', '"'"'repo'"'"'\n'; exit 0 ;;
  "pr create") cat > "$GHLOG.body"; echo "https://github.com/test/repo/pull/7"; exit 0 ;;
  "pr comment") cat > "$GHLOG.comment"; exit 0 ;;
esac
exit 0
`
	os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GHLOG", ghLog)

	// projects.ensure with an ssh-style origin: normalised to https, default branch detected.
	if err := d.dispatchOp(context.Background(), proto.Request{Op: "projects.ensure", Name: "proj", Remote: p.Remote,
		OriginURL: "git@github.com:test/repo.git"}, func(proto.Response) error { return nil }); err != nil {
		t.Fatal(err)
	}
	return d, origin, ghLog
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func readFile(p string) string { b, _ := os.ReadFile(p); return string(b) }

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestPublishPRFlow(t *testing.T) {
	d, origin, ghLog := publishEnv(t)
	p, _ := d.st.GetProject("proj")
	if p.Origin != "https://github.com/test/repo.git" || p.DefaultBranch != "main" {
		t.Fatalf("origin not recorded: %+v", p)
	}
	// advance origin/main so we can check the base is origin's default, not mirror HEAD
	work := filepath.Join(t.TempDir(), "w")
	sh(t, "", "clone", "-q", origin, work)
	os.WriteFile(filepath.Join(work, "NEW"), []byte("x\n"), 0o644)
	sh(t, work, "add", "-A")
	sh(t, work, "commit", "-q", "-m", "chore: advance origin")
	sh(t, work, "push", "-q", "origin", "main")
	originHead := gitOut(t, origin, "rev-parse", "main")

	tk, _, err := d.createRun(proto.Request{Project: "proj", Prompt: "do the thing"})
	if err != nil {
		t.Fatal(err)
	}
	if tk.BaseSHA != originHead {
		t.Fatalf("base %s want origin/main %s", tk.BaseSHA, originHead)
	}
	waitFor(t, "PR url", func() bool { x, _ := d.st.GetTask(tk.ID); return x.PRURL != "" })
	x, _ := d.st.GetTask(tk.ID)
	if x.PRURL != "https://github.com/test/repo/pull/7" || x.PushedAt == nil || x.PublishError != "" {
		t.Fatalf("task: %+v", x)
	}
	if got := gitOut(t, origin, "log", "-1", "--format=%an <%ae>", x.Branch); got != "Test User <test@example.com>" {
		t.Fatalf("author on origin = %q", got)
	}
	log := readFile(ghLog)
	for _, want := range []string{"pr create --repo github.com/test/repo --draft --head " + x.Branch + " --base main --title feat: add hello --body-file -"} {
		if !strings.Contains(log, want) {
			t.Fatalf("gh log missing %q:\n%s", want, log)
		}
	}
	body := readFile(ghLog + ".body")
	if !strings.Contains(body, "Done: created hello.txt") || !strings.Contains(body, "- feat: add hello") || !strings.Contains(body, "Task `"+tk.ID+"`") {
		t.Fatalf("body:\n%s", body)
	}

	// follow-up: pushes again and comments on the PR instead of opening a second one
	waitStatus(t, d, tk.ID, proto.StatusDone)
	if _, _, err := d.createRun(proto.Request{ContinueID: tk.ID, Prompt: "also this"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "PR comment", func() bool { return strings.Contains(readFile(ghLog), "pr comment "+x.PRURL) })
	if n := strings.Count(readFile(ghLog), "pr create"); n != 1 {
		t.Fatalf("pr create ran %d times", n)
	}
	if c := readFile(ghLog + ".comment"); !strings.Contains(c, "also this") {
		t.Fatalf("comment:\n%s", c)
	}
	if n := gitOut(t, origin, "rev-list", "--count", "main.."+x.Branch); n != "2" {
		t.Fatalf("origin branch should have 2 commits ahead, got %s", n)
	}
}

func TestPublishModesAndErrors(t *testing.T) {
	d, origin, ghLog := publishEnv(t)
	// auto-commit gets the agent trailer and the configured identity
	if _, err := d.setProject(proto.Request{Name: "proj", Settings: map[string]string{"publish": "push"}}); err != nil {
		t.Fatal(err)
	}
	tk, _, err := d.createRun(proto.Request{Project: "proj", Prompt: "DIRTY please"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "pushed", func() bool { x, _ := d.st.GetTask(tk.ID); return x.PushedAt != nil })
	x, _ := d.st.GetTask(tk.ID)
	if x.PRURL != "" || strings.Contains(readFile(ghLog), "pr create") {
		t.Fatalf("push mode must not open a PR: %+v", x)
	}
	msg := gitOut(t, origin, "log", "-1", "--format=%B", x.Branch)
	if !strings.Contains(msg, agentTrailer) {
		t.Fatalf("missing trailer: %q", msg)
	}
	if an := gitOut(t, origin, "log", "-1", "--format=%an", x.Branch); an != "Test User" {
		t.Fatalf("author %q", an)
	}

	// off: nothing is pushed
	d.setProject(proto.Request{Name: "proj", Settings: map[string]string{"publish": "off"}})
	tk2, _, _ := d.createRun(proto.Request{Project: "proj", Prompt: "second"})
	waitStatus(t, d, tk2.ID, proto.StatusDone)
	time.Sleep(500 * time.Millisecond)
	if y, _ := d.st.GetTask(tk2.ID); y.PushedAt != nil {
		t.Fatal("publish=off pushed")
	}
	if _, err := d.setProject(proto.Request{Name: "proj", Settings: map[string]string{"publish": "bogus"}}); err == nil {
		t.Fatal("bad publish mode accepted")
	}

	// pr mode with gh logged out: task stays done, publish_error says what to do
	d.setProject(proto.Request{Name: "proj", Settings: map[string]string{"publish": "pr"}})
	os.WriteFile(ghLog+".fail", nil, 0o644)
	tk3, _, _ := d.createRun(proto.Request{Project: "proj", Prompt: "third"})
	waitFor(t, "publish_error", func() bool { y, _ := d.st.GetTask(tk3.ID); return y.PublishError != "" })
	y, _ := d.st.GetTask(tk3.ID)
	if y.Status != proto.StatusDone || !strings.Contains(y.PublishError, "lidless auth push") || y.PushedAt != nil {
		t.Fatalf("%+v", y)
	}
}

func TestAuthStatusOp(t *testing.T) {
	d, _, _ := publishEnv(t)
	var got *proto.AuthInfo
	if err := d.dispatchOp(context.Background(), proto.Request{Op: "auth.status"}, func(r proto.Response) error { got = r.Auth; return nil }); err != nil {
		t.Fatal(err)
	}
	if got == nil || got.GHUser != "example-user" || got.GitName != "Test User" || got.GitEmail != "test@example.com" || len(got.GHScopes) != 2 {
		t.Fatalf("%+v", got)
	}
}

// A task that pushed its own work to the default branch (the request said "merge" or
// "deploy") gets no PR.
func TestPublishSkipsPRWhenAlreadyMerged(t *testing.T) {
	d, origin, ghLog := publishEnv(t)
	tk, _, err := d.createRun(proto.Request{Project: "proj", Prompt: "MERGE it"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "published", func() bool { x, _ := d.st.GetTask(tk.ID); return x.PushedAt != nil || x.PublishError != "" })
	x, _ := d.st.GetTask(tk.ID)
	if x.PRURL != "" || x.PublishError != "" {
		t.Fatalf("task: pr=%q err=%q", x.PRURL, x.PublishError)
	}
	if strings.Contains(readFile(ghLog), "pr create") {
		t.Fatal("no PR should be opened for work already on main")
	}
	if got := gitOut(t, origin, "log", "-1", "--format=%s", "main"); got != "feat: add hello" {
		t.Fatalf("origin main: %q", got)
	}
}
