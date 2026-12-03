package daemon

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
)

func TestCertErrReason(t *testing.T) {
	cases := []struct{ out, want string }{
		{"Access denied: cert access denied\n\nUse 'sudo tailscale cert' or 'tailscale up --operator=$USER'", "set --operator=lidless"},
		{"500 Internal Server Error: your Tailscale account does not support getting TLS certs\n", "admin console"},
		{"something odd\n", "tailscale cert: something odd"},
	}
	for _, c := range cases {
		if got := certErrReason(c.out, errors.New("exit status 1")); !strings.Contains(got, c.want) {
			t.Errorf("%q -> %q, want %q", c.out, got, c.want)
		}
	}
	if got := certErrReason("", exec.ErrNotFound); got != "tailscale is not installed" {
		t.Errorf("not found -> %q", got)
	}
}

func TestHTTPSRedirect(t *testing.T) {
	d := &Daemon{}
	h := d.httpsRedirect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "http://uno-q/api/status?x=1", nil))
	if rec.Code != 204 {
		t.Fatalf("tls off: %d", rec.Code)
	}
	d.tlsx.host.Store("uno-q.tail1.ts.net")
	d.tlsx.on.Store(true)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "http://uno-q/api/tasks/ab1/preview?x=1", nil))
	if rec.Code != http.StatusTemporaryRedirect || rec.Header().Get("Location") != "https://uno-q.tail1.ts.net/api/tasks/ab1/preview?x=1" {
		t.Fatalf("tls on: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}
