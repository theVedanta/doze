package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
	"github.com/theVedanta/lidless/internal/web"
)

func (d *Daemon) webHandler() http.Handler {
	mux := http.NewServeMux()
	jsonOut := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	fail := func(w http.ResponseWriter, err error) {
		code := http.StatusBadRequest
		if errors.Is(err, ErrNotFound) {
			code = http.StatusNotFound
		}
		jsonOut(w, code, map[string]string{"error": err.Error()})
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(web.Index)
	})
	mux.HandleFunc("GET /api/tasks", func(w http.ResponseWriter, r *http.Request) {
		ts, err := d.st.ListTasks(50)
		if err != nil {
			fail(w, err)
			return
		}
		if ts == nil {
			ts = []proto.Task{}
		}
		jsonOut(w, 200, ts)
	})
	mux.HandleFunc("GET /api/tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		t, err := d.st.GetTask(r.PathValue("id"))
		if err != nil {
			fail(w, err)
			return
		}
		commits, tail := d.taskDetail(t)
		jsonOut(w, 200, struct {
			proto.Task
			CommitList []string `json:"commit_list"`
			StderrTail string   `json:"stderr_tail,omitempty"`
		}{t, commits, tail})
	})
	mux.HandleFunc("GET /api/tasks/{id}/log", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if _, err := d.st.GetTask(id); err != nil {
			fail(w, err)
			return
		}
		fl, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", 500)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		err := d.tailLog(r.Context(), id, 0, true, func(line string) error {
			if _, err := fmt.Fprintf(w, "data: %s\n\n", line); err != nil {
				return err
			}
			fl.Flush()
			return nil
		})
		if err == nil {
			t, _ := d.st.GetTask(id)
			fmt.Fprintf(w, "event: end\ndata: %s\n\n", t.Status)
			fl.Flush()
		}
	})
	mux.HandleFunc("POST /api/run", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Project    string `json:"project"`
			Repo       string `json:"repo"` // GitHub owner/name; cloned on first use
			Prompt     string `json:"prompt"`
			ContinueID string `json:"continue_id"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			fail(w, err)
			return
		}
		if req.ContinueID == "" && req.Repo != "" && strings.TrimSpace(req.Prompt) != "" {
			name, err := d.projectForRepo(req.Repo)
			if err != nil {
				fail(w, err)
				return
			}
			req.Project = name
		}
		if req.ContinueID == "" && req.Project == "" && strings.TrimSpace(req.Prompt) != "" {
			if rt, err := d.route(r.Context(), req.Prompt); err == nil {
				req.Project = rt.Project
			}
		}
		t, _, err := d.createRun(proto.Request{Op: "run", Project: req.Project, Prompt: req.Prompt, ContinueID: req.ContinueID, Source: "web"})
		if err != nil {
			fail(w, err)
			return
		}
		jsonOut(w, 200, t)
	})
	mux.HandleFunc("POST /api/tasks/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		t, err := d.stopTask(r.PathValue("id"))
		if err != nil {
			fail(w, err)
			return
		}
		jsonOut(w, 200, t)
	})
	mux.HandleFunc("POST /api/tasks/{id}/allow", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tool  string `json:"tool"`
			Input string `json:"input"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
			fail(w, err)
			return
		}
		t, rule, err := d.allowAndRetry(r.PathValue("id"), req.Tool, req.Input)
		if err != nil {
			fail(w, err)
			return
		}
		jsonOut(w, 200, struct {
			proto.Task
			Rule string `json:"rule"`
		}{t, rule})
	})
	mux.HandleFunc("POST /api/tasks/{id}/preview", func(w http.ResponseWriter, r *http.Request) {
		pv, err := d.previewOp(r.Context(), proto.Request{Op: "preview.start", ID: r.PathValue("id")})
		if err != nil {
			fail(w, err)
			return
		}
		if r.Header.Get("Origin") == "" { // not the web UI (e.g. the ntfy button): push the link
			d.notifyPreview(*pv)
		}
		jsonOut(w, 200, pv)
	})
	mux.HandleFunc("POST /api/tasks/{id}/preview/stop", func(w http.ResponseWriter, r *http.Request) {
		if _, err := d.previewOp(r.Context(), proto.Request{Op: "preview.stop", ID: r.PathValue("id")}); err != nil {
			fail(w, err)
			return
		}
		jsonOut(w, 200, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /api/projects", func(w http.ResponseWriter, r *http.Request) {
		ps, err := d.projectRows() // proto.Project plus GitHub link, publish mode, task counts
		if err != nil {
			fail(w, err)
			return
		}
		jsonOut(w, 200, ps)
	})
	mux.HandleFunc("GET /api/projects/{name}", func(w http.ResponseWriter, r *http.Request) {
		pd, err := d.projectDetail(r.PathValue("name"))
		if err != nil {
			fail(w, err)
			return
		}
		jsonOut(w, 200, pd)
	})
	mux.HandleFunc("GET /api/schedules", func(w http.ResponseWriter, r *http.Request) {
		scs, err := d.scheduleList()
		if err != nil {
			fail(w, err)
			return
		}
		if scs == nil {
			scs = []proto.Schedule{}
		}
		jsonOut(w, 200, scs)
	})
	mux.HandleFunc("GET /api/board", func(w http.ResponseWriter, r *http.Request) {
		jsonOut(w, 200, d.boardInfo())
	})
	mux.HandleFunc("GET /api/repos", func(w http.ResponseWriter, r *http.Request) {
		rs, err := d.repos(r.Context(), r.URL.Query().Get("refresh") != "")
		if err != nil {
			fail(w, err)
			return
		}
		jsonOut(w, 200, rs)
	})
	mux.HandleFunc("POST /api/self-update", func(w http.ResponseWriter, r *http.Request) {
		res, err := d.selfUpdate(r.Context(), r.URL.Query().Get("force") != "")
		if err != nil {
			jsonOut(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "result": res})
			return
		}
		jsonOut(w, 200, res)
	})
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		jsonOut(w, 200, d.status())
	})
	d.registerPush(mux) // PWA files and /api/push/* (push.go)
	return csrfGuard(mux)
}

// csrfGuard refuses state-changing requests that a browser sends from another origin.
func csrfGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
		default:
			if !sameOrigin(r) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"cross-origin request refused"}` + "\n"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

const fallbackWebPort = 7777

// tailscaleDNSName is this node's MagicDNS name ("uno-q.tailXXXX.ts.net"), or "".
func tailscaleDNSName() string {
	out, err := exec.Command("tailscale", "status", "--json", "--peers=false").Output()
	if err != nil {
		return ""
	}
	var st struct{ Self struct{ DNSName string } }
	if json.Unmarshal(out, &st) != nil {
		return ""
	}
	return strings.TrimSuffix(st.Self.DNSName, ".")
}

// webBaseURL is the link put in notifications: the MagicDNS name when known (the IP
// otherwise), without a port when it is 80.
func webBaseURL(dnsName, listenAddr string) string {
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return "http://" + listenAddr
	}
	if dnsName != "" {
		host = dnsName
	}
	if port == "80" {
		return "http://" + host
	}
	return "http://" + net.JoinHostPort(host, port)
}

// tailscaleIP returns this node's Tailscale IPv4, or "".
func tailscaleIP() string {
	out, err := exec.Command("tailscale", "ip", "-4").Output()
	if err != nil {
		return ""
	}
	f := strings.Fields(string(out))
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

// serveWeb binds to the Tailscale IPv4 only (retrying every 30s until found), or to
// --web-addr when given. Returns when ctx is cancelled.
func (d *Daemon) serveWeb(ctx context.Context) {
	addr := d.webAddr
	for addr == "" {
		if ip := tailscaleIP(); ip != "" {
			addr = net.JoinHostPort(ip, fmt.Sprint(d.config().WebPort))
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil && d.webAddr == "" && d.config().WebPort == 80 {
		// No CAP_NET_BIND_SERVICE on this install (older lidless.service): keep the old port.
		log.Printf("web: listen %s: %v; falling back to port %d", addr, err, fallbackWebPort)
		h, _, _ := net.SplitHostPort(addr)
		addr = net.JoinHostPort(h, fmt.Sprint(fallbackWebPort))
		ln, err = net.Listen("tcp", addr)
	}
	if err != nil {
		log.Printf("web: listen %s: %v", addr, err)
		return
	}
	if d.config().WebURL == "" {
		d.webURL.Store(webBaseURL(tailscaleDNSName(), ln.Addr().String()))
	}
	log.Printf("web UI on http://%s", ln.Addr())
	h := d.webHandler()
	if d.webAddr == "" { // on the tailnet: also https on :443 (tls.go)
		ip, _, _ := net.SplitHostPort(ln.Addr().String())
		go d.serveTLS(ctx, ip, h)
	}
	srv := &http.Server{Handler: d.httpsRedirect(h), ReadHeaderTimeout: 10 * time.Second}
	go func() { <-ctx.Done(); srv.Close() }()
	_ = srv.Serve(ln)
}
