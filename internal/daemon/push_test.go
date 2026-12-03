package daemon

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// fakePushService records what the daemon POSTs to push endpoints.
type fakePushService struct {
	mu     sync.Mutex
	status int
	reqs   []*http.Request
	bodies [][]byte
}

func (f *fakePushService) client() *http.Client {
	return &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.reqs = append(f.reqs, r)
		f.bodies = append(f.bodies, b)
		return &http.Response{StatusCode: f.status, Status: http.StatusText(f.status), Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	})}
}

func (f *fakePushService) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.reqs) }

func (f *fakePushService) wait(t *testing.T, n int) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline) && f.count() < n; {
		time.Sleep(10 * time.Millisecond)
	}
	if got := f.count(); got != n {
		t.Fatalf("push requests: got %d want %d", got, n)
	}
}

func newPushDaemon(t *testing.T) (*Daemon, *fakePushService) {
	t.Helper()
	off := false
	d, err := newDaemon(t.TempDir(), Config{MaxConcurrent: 1, UseSystemd: &off})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.st.Close() })
	fp := &fakePushService{status: 201}
	d.push.client = fp.client()
	d.ntfyBase = "http://ntfy.invalid" // must never be used without a topic
	d.webURL.Store("https://uno-q.tail1.ts.net")
	return d, fp
}

func TestPushAPIAndNotifier(t *testing.T) {
	d, fp := newPushDaemon(t)
	srv := httptest.NewServer(d.webHandler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/push/key")
	if err != nil {
		t.Fatal(err)
	}
	var key struct {
		Key           string `json:"key"`
		Subscriptions int    `json:"subscriptions"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&key)
	resp.Body.Close()
	if len(key.Key) != 87 || key.Subscriptions != 0 {
		t.Fatalf("key %+v", key)
	}

	sub, ua, auth := testSub(t, "https://web.push.apple.com/QGsub1")
	sb, _ := json.Marshal(sub)
	if code, _ := postJSON(t, srv.URL+"/api/push/subscribe", string(sb), map[string]string{"Origin": "http://evil.example"}); code != 403 {
		t.Fatalf("cross-origin subscribe: %d", code)
	}
	if code, body := postJSON(t, srv.URL+"/api/push/subscribe", `{"endpoint":"http://x/y","keys":{}}`, nil); code != 400 {
		t.Fatalf("bad subscribe: %d %s", code, body)
	}
	if code, body := postJSON(t, srv.URL+"/api/push/subscribe", string(sb), map[string]string{"Origin": srv.URL}); code != 200 || !strings.Contains(body, `"subscriptions":1`) {
		t.Fatalf("subscribe: %d %s", code, body)
	}

	// every notification goes through send: push only (no ntfy topic), urgency mapped
	if !d.notifyEnabled() {
		t.Fatal("a subscription should enable notifications")
	}
	d.send(ntfyMsg{Title: "p · Fix it", Body: "Failed after 3s", Priority: "high", Click: "https://uno-q.tail1.ts.net/#ab1", Group: "q-ab1"})
	fp.wait(t, 1)
	if fp.reqs[0].URL.String() != sub.Endpoint {
		t.Fatalf("posted to %s", fp.reqs[0].URL)
	}
	if u := fp.reqs[0].Header.Get("Urgency"); u != "high" {
		t.Fatalf("urgency %q", u)
	}
	plain, err := decryptPayload(t, fp.bodies[0], ua.Bytes(), auth)
	if err != nil {
		t.Fatal(err)
	}
	var p pushPayload
	_ = json.Unmarshal(plain, &p)
	if p.Title != "p · Fix it" || p.URL != "https://uno-q.tail1.ts.net/#ab1" || p.Tag != "q-ab1" {
		t.Fatalf("payload %+v", p)
	}
	d.notifyText("lidless: board back online", "Wi-Fi was down", "")
	fp.wait(t, 2)
	if u := fp.reqs[1].Header.Get("Urgency"); u != "normal" {
		t.Fatalf("urgency %q", u)
	}

	// the push service forgot the subscription: it is dropped
	fp.mu.Lock()
	fp.status = 410
	fp.mu.Unlock()
	d.send(ntfyMsg{Title: "x"})
	fp.wait(t, 3)
	for deadline := time.Now().Add(2 * time.Second); d.st.PushSubCount() != 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if n := d.st.PushSubCount(); n != 0 {
		t.Fatalf("expired subscription kept (%d)", n)
	}
	if d.notifyEnabled() {
		t.Fatal("no subscription and no topic: notifications should be off")
	}

	// unsubscribe
	_ = d.st.SavePushSub(sub, "")
	if code, body := postJSON(t, srv.URL+"/api/push/unsubscribe", `{"endpoint":"`+sub.Endpoint+`"}`, nil); code != 200 || !strings.Contains(body, `"subscriptions":0`) {
		t.Fatalf("unsubscribe: %d %s", code, body)
	}
}

func TestPushAlongsideNtfy(t *testing.T) {
	d, fp := newPushDaemon(t)
	rec := withNtfy(t, d) // ntfy_topic set: ntfy is kept as a fallback
	sub, _, _ := testSub(t, "https://fcm.googleapis.com/fcm/send/abc")
	if err := d.st.SavePushSub(sub, ""); err != nil {
		t.Fatal(err)
	}
	d.notifyText("lidless: board disk low", "1.0 GB free", "warning")
	fp.wait(t, 1)
	waitCount(t, rec, 1)
}

func TestPWAFiles(t *testing.T) {
	d, _ := newPushDaemon(t)
	srv := httptest.NewServer(d.webHandler())
	defer srv.Close()
	for path, ctype := range map[string]string{
		"/manifest.webmanifest": "application/manifest+json", "/sw.js": "text/javascript",
		"/push.js": "text/javascript", "/apple-touch-icon.png": "image/png", "/icon-512.png": "image/png",
	} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), ctype) || len(b) == 0 {
			t.Errorf("%s: %d %s (%d bytes)", path, resp.StatusCode, resp.Header.Get("Content-Type"), len(b))
		}
		if path == "/icon-512.png" && string(b[1:4]) != "PNG" {
			t.Errorf("icon is not a PNG")
		}
	}
	var m map[string]any
	resp, _ := http.Get(srv.URL + "/manifest.webmanifest")
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil || m["name"] != "lidless" || m["display"] != "standalone" {
		t.Fatalf("manifest %v %v", m, err)
	}
	resp.Body.Close()
}
