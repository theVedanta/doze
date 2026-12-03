package daemon

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestDetectPreview(t *testing.T) {
	pkg := func(scripts string) string { return `{"scripts":` + scripts + `}` }
	cases := []struct {
		name     string
		files    map[string]string
		override string
		wantOK   bool
		cmd      string // full command for 100.1.2.3:8100
		install  bool
	}{
		{"vite npm", map[string]string{"package.json": pkg(`{"dev":"vite"}`), "package-lock.json": "{}"}, "", true,
			"npm run dev -- --host 100.1.2.3 --port 8100", true},
		{"vite pnpm", map[string]string{"package.json": pkg(`{"dev":"vite --open"}`), "pnpm-lock.yaml": "x"}, "", true,
			"pnpm run dev --host 100.1.2.3 --port 8100", true},
		{"next yarn", map[string]string{"package.json": pkg(`{"dev":"next dev"}`), "yarn.lock": "x"}, "", true,
			"yarn run dev -H 100.1.2.3 -p 8100", true},
		{"next npm", map[string]string{"package.json": pkg(`{"dev":"next dev"}`)}, "", true,
			"npm run dev -- -H 100.1.2.3 -p 8100", true},
		{"plain npm dev", map[string]string{"package.json": pkg(`{"dev":"node server.js"}`)}, "", true,
			"npm run dev", true},
		{"start fallback", map[string]string{"package.json": pkg(`{"start":"node app.js","build":"x"}`), "yarn.lock": "x"}, "", true,
			"yarn run start", true},
		{"dev beats start", map[string]string{"package.json": pkg(`{"start":"a","dev":"b"}`)}, "", true,
			"npm run dev", true},
		{"node_modules present", map[string]string{"package.json": pkg(`{"dev":"vite"}`), "node_modules/.keep": ""}, "", true,
			"npm run dev -- --host 100.1.2.3 --port 8100", false},
		{"no dev script, makefile", map[string]string{"package.json": pkg(`{"build":"x"}`), "Makefile": "dev:\n\techo hi\n"}, "", true,
			"make dev", false},
		{"makefile dev", map[string]string{"Makefile": "all:\n\techo\n\ndev: deps\n\tgo run .\n"}, "", true, "make dev", false},
		{"makefile run", map[string]string{"Makefile": "build:\n\tgo build\nrun:\n\tgo run .\n"}, "", true, "make run", false},
		{"makefile dev beats run", map[string]string{"Makefile": "run:\n\tx\ndev:\n\ty\n"}, "", true, "make dev", false},
		{"makefile target prefix not matched", map[string]string{"Makefile": "devtools:\n\tx\n"}, "", false, "", false},
		{"override wins", map[string]string{"package.json": pkg(`{"dev":"vite"}`)}, "  python3 -m http.server $PORT ", true,
			"python3 -m http.server $PORT", false},
		{"override without files", nil, "./serve.sh", true, "./serve.sh", false},
		{"nothing", map[string]string{"README.md": "x"}, "", false, "", false},
		{"bad package.json falls to makefile", map[string]string{"package.json": "{", "Makefile": "run:\n\tx\n"}, "", true, "make run", false},
	}
	for _, c := range cases {
		dir := writeFiles(t, c.files)
		spec, ok := detectPreview(dir, c.override)
		if ok != c.wantOK {
			t.Errorf("%s: ok=%v want %v", c.name, ok, c.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if got := spec.command("100.1.2.3", 8100); got != c.cmd {
			t.Errorf("%s: cmd %q want %q", c.name, got, c.cmd)
		}
		if spec.NeedInstall != c.install {
			t.Errorf("%s: NeedInstall=%v want %v", c.name, spec.NeedInstall, c.install)
		}
	}
}

func TestPickPort(t *testing.T) {
	// find a base port that is free, then hold it
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip("no loopback")
	}
	base := l.Addr().(*net.TCPAddr).Port
	l.Close()
	hold, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(base)))
	if err != nil {
		t.Skip("port raced")
	}
	defer hold.Close()
	p, err := pickPort("127.0.0.1", base, base+10, nil)
	if err != nil || p == base {
		t.Fatalf("held port picked: %d %v", p, err)
	}
	if p2, _ := pickPort("127.0.0.1", base, base+10, func(n int) bool { return n == p }); p2 == p || p2 == base {
		t.Errorf("skip ignored: %d", p2)
	}
	if _, err := pickPort("127.0.0.1", base, base, nil); err == nil {
		t.Error("exhausted range should fail")
	}
}

func TestPreviewLifecycle(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	d, _ := newTestDaemon(t)
	d.prev.host = "127.0.0.1"
	d.prev.wait = 20 * time.Second
	if err := d.st.SetProjectPreview("proj", `python3 -m http.server "$PORT" --bind "$HOST"`); err != nil {
		t.Fatal(err)
	}
	tk, _, err := d.createRun(proto.Request{Op: "run", Project: "proj", Prompt: "x"})
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, d, tk.ID, proto.StatusDone)

	// cleaned task: the worktree is recreated from the task branch
	if _, err := d.cleanup(tk.ID); err != nil {
		t.Fatal(err)
	}
	if dirExists(d.worktree(tk.ID)) {
		t.Fatal("worktree should be gone")
	}
	pv, err := d.startPreview(context.Background(), tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.stopPreview(tk.ID) })
	if !dirExists(d.worktree(tk.ID)) {
		t.Error("worktree not recreated")
	}
	if got, _ := d.st.GetTask(tk.ID); got.Cleaned {
		t.Error("task still marked cleaned")
	}
	resp, err := http.Get(pv.URL + "/hello.txt")
	if err != nil {
		t.Fatalf("preview not serving %s: %v", pv.URL, err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("hello.txt: %d (worktree files should be served)", resp.StatusCode)
	}
	if pv.ExpiresAt.Before(time.Now().Add(25 * time.Minute)) {
		t.Errorf("expiry %v", pv.ExpiresAt)
	}
	// second start returns the same running preview
	if pv2, err := d.startPreview(context.Background(), tk.ID); err != nil || pv2.URL != pv.URL {
		t.Errorf("second start: %v %v", pv2.URL, err)
	}

	d.stopPreview(tk.ID)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && func() bool {
		c, err := net.DialTimeout("tcp", pv.URL[len("http://"):], 300*time.Millisecond)
		if err == nil {
			c.Close()
		}
		return err == nil
	}() {
		time.Sleep(100 * time.Millisecond)
	}
	if c, err := net.DialTimeout("tcp", pv.URL[len("http://"):], 300*time.Millisecond); err == nil {
		c.Close()
		t.Error("preview still listening after stop")
	}
}

func TestPreviewExits(t *testing.T) {
	d, _ := newTestDaemon(t)
	d.prev.host = "127.0.0.1"
	d.prev.wait = 10 * time.Second
	_ = d.st.SetProjectPreview("proj", `echo boom >&2; exit 3`)
	tk, _, _ := d.createRun(proto.Request{Op: "run", Project: "proj", Prompt: "x"})
	waitStatus(t, d, tk.ID, proto.StatusDone)
	_, err := d.startPreview(context.Background(), tk.ID)
	if err == nil || !strings.Contains(err.Error(), "exited") || !strings.Contains(err.Error(), "boom") {
		t.Errorf("err = %v", err)
	}
}
