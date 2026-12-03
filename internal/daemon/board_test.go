package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

func TestParseNmcliWifi(t *testing.T) {
	out := "no:Neighbour:80\nyes:Home\\: 5G\\\\x:67\nno::20\n"
	ssid, sig := parseNmcliWifi(out)
	if ssid != `Home: 5G\x` || sig != 67 {
		t.Fatalf("got %q %d", ssid, sig)
	}
	if s, n := parseNmcliWifi("no:A:10\n"); s != "" || n != 0 {
		t.Fatalf("inactive only: %q %d", s, n)
	}
}

func TestParseTailscaleSelf(t *testing.T) {
	raw := []byte(`{"Self":{"DNSName":"uno-q.tail1.ts.net.","TailscaleIPs":["fd7a:115c::1","100.64.0.7"]}}`)
	if n, ip := parseTailscaleSelf(raw); n != "uno-q.tail1.ts.net" || ip != "100.64.0.7" {
		t.Fatalf("got %q %q", n, ip)
	}
	if n, ip := parseTailscaleSelf([]byte("nope")); n != "" || ip != "" {
		t.Fatal("bad json")
	}
}

func TestGithubURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/me/repo.git": "https://github.com/me/repo",
		"https://github.com/me/repo":     "https://github.com/me/repo",
		"https://gitlab.com/me/repo.git": "",
		"":                               "",
	} {
		if got := githubURL(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
}

func TestBoardSlowCaches(t *testing.T) {
	var d Daemon
	var n atomic.Int32
	d.board.probe = func(context.Context) BoardSlow {
		n.Add(1)
		return BoardSlow{WifiSSID: "home"}
	}
	if d.boardSlow().WifiSSID != "home" || d.boardSlow().WifiSSID != "home" || n.Load() != 1 {
		t.Fatalf("probes: %d", n.Load())
	}
	d.board.mu.Lock()
	d.board.at = time.Now().Add(-time.Hour)
	d.board.mu.Unlock()
	if d.boardSlow().WifiSSID != "home" { // stale value served while refreshing
		t.Fatal("stale")
	}
	for i := 0; i < 100 && n.Load() < 2; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if n.Load() != 2 {
		t.Fatalf("background refresh: %d", n.Load())
	}
}

func getJSON(t *testing.T, url string, v any) int {
	t.Helper()
	r, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if v != nil && r.StatusCode == 200 {
		if err := json.NewDecoder(r.Body).Decode(v); err != nil {
			t.Fatal(err)
		}
	}
	return r.StatusCode
}

func TestWebPagesAPI(t *testing.T) {
	d, _ := newTestDaemon(t)
	d.board.probe = func(context.Context) BoardSlow { return BoardSlow{GHUser: "octo", TSName: "uno-q.ts.net"} }
	srv := httptest.NewServer(d.webHandler())
	defer srv.Close()

	tk, _, err := d.createRun(proto.Request{Op: "run", Project: "proj", Prompt: "hello", Source: "web"})
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, d, tk.ID, proto.StatusDone)
	if err := d.st.AddProjectAllowed("proj", "Bash(make:*)"); err != nil {
		t.Fatal(err)
	}
	sc, err := d.scheduleAdd(proto.Request{Project: "proj", Cron: "@daily", Prompt: "nightly"})
	if err != nil {
		t.Fatal(err)
	}

	var rows []ProjectRow
	getJSON(t, srv.URL+"/api/projects", &rows)
	if len(rows) != 1 || rows[0].Name != "proj" || rows[0].Counts[proto.StatusDone] != 1 || rows[0].LastTaskAt == nil {
		t.Fatalf("projects: %+v", rows)
	}

	var pd ProjectDetail
	if c := getJSON(t, srv.URL+"/api/projects/proj", &pd); c != 200 {
		t.Fatal(c)
	}
	if len(pd.Tasks) != 1 || pd.Tasks[0].ID != tk.ID || len(pd.Schedules) != 1 || pd.Schedules[0].NextRun == nil ||
		len(pd.AllowedExtra) != 1 || pd.AllowedExtra[0] != "Bash(make:*)" {
		t.Fatalf("detail: %+v", pd)
	}
	if c := getJSON(t, srv.URL+"/api/projects/nope", nil); c != 404 {
		t.Fatalf("missing project: %d", c)
	}

	var scs []proto.Schedule
	getJSON(t, srv.URL+"/api/schedules", &scs)
	if len(scs) != 1 || scs[0].ID != sc.ID || scs[0].NextRun == nil {
		t.Fatalf("schedules: %+v", scs)
	}

	d.st.InsertGCEvent(proto.GCEvent{At: time.Now(), Kind: "logs", Target: "x", FreedMB: 3})
	var b BoardInfo
	getJSON(t, srv.URL+"/api/board", &b)
	if b.GHUser != "octo" || b.NProjects != 1 || b.NSched != 1 || len(b.GC) != 1 || b.QVersion == "" || b.DiskTotalGB <= 0 {
		t.Fatalf("board: %+v", b)
	}
	var raw map[string]any
	getJSON(t, srv.URL+"/api/board", &raw)
	for k := range raw {
		if strings.Contains(strings.ToLower(k), "token") {
			t.Fatalf("board exposes %s", k)
		}
	}
}
