package daemon

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/theVedanta/lidless/internal/proto"
)

func TestNtfyActions(t *testing.T) {
	const web = "http://100.1.2.3:7777"
	const pr = "https://github.com/u/r/pull/9"
	cases := []struct {
		name    string
		pr      string
		preview bool
		want    string
	}{
		{"pr only no preview", pr, false,
			"view, Open PR, " + pr + "; view, Log, " + web + "/#ab12cd; view, Reply, " + web + "/#ab12cd/reply"},
		{"pr plus preview drops log", pr, true,
			"view, Open PR, " + pr + "; view, Reply, " + web + "/#ab12cd/reply; http, Preview, " + web + "/api/tasks/ab12cd/preview, method=POST"},
		{"no pr with preview keeps log", "", true,
			"view, Log, " + web + "/#ab12cd; view, Reply, " + web + "/#ab12cd/reply; http, Preview, " + web + "/api/tasks/ab12cd/preview, method=POST"},
		{"no pr no preview", "", false,
			"view, Log, " + web + "/#ab12cd; view, Reply, " + web + "/#ab12cd/reply"},
		{"non-https pr ignored", "http://evil", false,
			"view, Log, " + web + "/#ab12cd; view, Reply, " + web + "/#ab12cd/reply"},
	}
	for _, c := range cases {
		got := ntfyActions("ab12cd", c.pr, web+"/", c.preview)
		if got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
		if n := len(strings.Split(got, "; ")); n > 3 {
			t.Errorf("%s: %d actions", c.name, n)
		}
	}
	if got := ntfyActions("x", pr, "", true); got != "view, Open PR, "+pr {
		t.Errorf("no web url: %q", got)
	}
}

func TestAllowRule(t *testing.T) {
	ok := []struct{ tool, in, want string }{
		{"Bash", "python3 - <<'EOF'", "Bash(python3 *)"},
		{"Bash", "  cargo build --release", "Bash(cargo *)"},
		{"Bash", "FOO=1 BAR=2 pnpm test", "Bash(pnpm *)"},
		{"Bash", "./scripts/run.sh --x", "Bash(./scripts/run.sh *)"},
		{"WebFetch", "https://example.com", "WebFetch"},
		{"mcp__srv__tool", "", "mcp__srv__tool"},
	}
	for _, c := range ok {
		got, err := allowRule(c.tool, c.in)
		if err != nil || got != c.want {
			t.Errorf("allowRule(%q,%q) = %q, %v; want %q", c.tool, c.in, got, err, c.want)
		}
	}
	for _, c := range []struct{ tool, in string }{
		{"Bash", ""}, {"Bash", "$(evil) x"}, {"Bash", "FOO=1"}, {"", "x"}, {"Bash(*)", "ls"}, {"Bad Tool", "x"},
	} {
		if got, err := allowRule(c.tool, c.in); err == nil {
			t.Errorf("allowRule(%q,%q) = %q, want error", c.tool, c.in, got)
		}
	}
}

func TestMergeAllowed(t *testing.T) {
	got := mergeAllowed("Read,Bash(git *),Bash(go *)", "Bash(python3 *),Read,Bash(git *)")
	if got != "Read,Bash(git *),Bash(go *),Bash(python3 *)" {
		t.Errorf("merge = %q", got)
	}
	if got := mergeAllowed("Read", ""); got != "Read" {
		t.Errorf("merge = %q", got)
	}
}

func TestSameOrigin(t *testing.T) {
	mk := func(host string, h map[string]string) *http.Request {
		r := httptest.NewRequest("POST", "http://"+host+"/api/run", nil)
		r.Host = host
		for k, v := range h {
			r.Header.Set(k, v)
		}
		return r
	}
	cases := []struct {
		host string
		h    map[string]string
		want bool
	}{
		{"100.1.2.3:7777", nil, true}, // curl / ntfy app
		{"100.1.2.3:7777", map[string]string{"Origin": "http://100.1.2.3:7777"}, true},
		{"100.1.2.3:7777", map[string]string{"Origin": "http://100.9.9.9:8100"}, false},
		{"100.1.2.3:7777", map[string]string{"Origin": "http://100.1.2.3:8100"}, false}, // other port = other origin
		{"100.1.2.3:7777", map[string]string{"Origin": "null"}, false},
		{"100.1.2.3:7777", map[string]string{"Sec-Fetch-Site": "cross-site"}, false},
		{"100.1.2.3:7777", map[string]string{"Sec-Fetch-Site": "same-origin"}, true},
	}
	for i, c := range cases {
		if got := sameOrigin(mk(c.host, c.h)); got != c.want {
			t.Errorf("case %d (%v): got %v want %v", i, c.h, got, c.want)
		}
	}
}

func postJSON(t *testing.T, url, body string, hdr map[string]string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestWebCrossOriginRejected(t *testing.T) {
	d, _ := newTestDaemon(t)
	srv := httptest.NewServer(d.webHandler())
	defer srv.Close()
	for _, p := range []string{"/api/run", "/api/tasks/abc123/stop", "/api/tasks/abc123/allow", "/api/tasks/abc123/preview", "/api/tasks/abc123/preview/stop"} {
		code, body := postJSON(t, srv.URL+p, `{"project":"proj","prompt":"x"}`, map[string]string{"Origin": "http://evil.example:7777"})
		if code != 403 || !strings.Contains(body, "cross-origin") {
			t.Errorf("%s cross-origin: %d %s", p, code, body)
		}
	}
	// same origin (Origin host == Host) is accepted
	code, body := postJSON(t, srv.URL+"/api/run", `{"project":"proj","prompt":"same origin"}`, map[string]string{"Origin": srv.URL})
	if code != 200 {
		t.Fatalf("same-origin run: %d %s", code, body)
	}
	var tk proto.Task
	_ = json.Unmarshal([]byte(body), &tk)
	waitStatus(t, d, tk.ID, proto.StatusDone)
}

func TestWebFollowUpAndAllowRetry(t *testing.T) {
	d, _ := newTestDaemon(t)
	srv := httptest.NewServer(d.webHandler())
	defer srv.Close()
	tk, _, err := d.createRun(proto.Request{Op: "run", Project: "proj", Prompt: "first"})
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, d, tk.ID, proto.StatusDone)

	// follow-up through /api/run continue_id
	code, body := postJSON(t, srv.URL+"/api/run", `{"continue_id":"`+tk.ID+`","prompt":"second"}`, nil)
	if code != 200 {
		t.Fatalf("continue: %d %s", code, body)
	}
	waitStatus(t, d, tk.ID, proto.StatusDone)
	if p := lastFollowupPrompt(d.logPath(tk.ID)); p != "second" {
		t.Errorf("follow-up prompt = %q", p)
	}

	// allow & retry needs a recorded denial
	deny := proto.Denial{Tool: "Bash", Input: "cargo build --release"}
	_, _ = d.st.Mutate(tk.ID, func(x *proto.Task) { x.Denials = []proto.Denial{deny} })
	code, _ = postJSON(t, srv.URL+"/api/tasks/"+tk.ID+"/allow", `{"tool":"Bash","input":"rm -rf /"}`, nil)
	if code != 400 {
		t.Errorf("unrecorded denial accepted: %d", code)
	}
	code, body = postJSON(t, srv.URL+"/api/tasks/"+tk.ID+"/allow", `{"tool":"Bash","input":"cargo build --release"}`, nil)
	if code != 200 || !strings.Contains(body, `"rule":"Bash(cargo *)"`) {
		t.Fatalf("allow: %d %s", code, body)
	}
	waitStatus(t, d, tk.ID, proto.StatusDone)
	if p := lastFollowupPrompt(d.logPath(tk.ID)); p != allowRetryPrompt {
		t.Errorf("retry prompt = %q", p)
	}
	extra, _ := d.st.ProjectAllowedExtra("proj")
	if extra != "Bash(cargo *)" {
		t.Errorf("extra = %q", extra)
	}
	if got := d.allowedToolsFor("proj"); !strings.HasSuffix(got, ",Bash(cargo *)") || !strings.HasPrefix(got, "Read,") {
		t.Errorf("allowedToolsFor = %q", got)
	}
	args := strings.Join(d.claudeArgs(tk, ""), " ")
	if !strings.Contains(args, "Bash(cargo *)") {
		t.Errorf("claude args miss rule: %s", args)
	}
	// idempotent
	_ = d.st.AddProjectAllowed("proj", "Bash(cargo *)")
	if extra, _ = d.st.ProjectAllowedExtra("proj"); extra != "Bash(cargo *)" {
		t.Errorf("duplicate added: %q", extra)
	}
}

func TestWebPreviewNoDevCommand(t *testing.T) {
	d, _ := newTestDaemon(t)
	d.prev.host = "127.0.0.1"
	srv := httptest.NewServer(d.webHandler())
	defer srv.Close()
	tk, _, _ := d.createRun(proto.Request{Op: "run", Project: "proj", Prompt: "x"})
	waitStatus(t, d, tk.ID, proto.StatusDone)
	code, body := postJSON(t, srv.URL+"/api/tasks/"+tk.ID+"/preview", ``, nil)
	if code != 400 || !strings.Contains(body, "no dev command") {
		t.Errorf("preview: %d %s", code, body)
	}
}
