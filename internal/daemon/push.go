package daemon

// The phone page as an installable PWA with Web Push: static PWA files, the
// /api/push/* endpoints, and the notifier every board notification goes through.

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/theVedanta/lidless/internal/web"
)

type pushState struct {
	once sync.Once
	key  *vapidKey
	err  error

	client *http.Client // tests override; nil = 15s-timeout default
}

// vapid loads (or creates on first use) <data>/vapid.pem.
func (d *Daemon) vapid() (*vapidKey, error) {
	d.push.once.Do(func() {
		d.push.key, d.push.err = loadOrCreateVAPID(filepath.Join(d.dir, "vapid.pem"))
		if d.push.err != nil {
			log.Printf("push: vapid key: %v", d.push.err)
		}
	})
	return d.push.key, d.push.err
}

func (d *Daemon) pushClient() *http.Client {
	if d.push.client != nil {
		return d.push.client
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// pushContact is the VAPID "sub" claim: the board's https URL when it has one (push
// services want a mailto: or https: URL to reach the operator).
func (d *Daemon) pushContact() string {
	if u := d.webBase(); strings.HasPrefix(u, "https://") {
		return u
	}
	return "https://github.com/theVedanta/lidless"
}

// send is the one notifier: Web Push to every subscribed device, plus ntfy when a
// ntfy_topic is configured (optional fallback). Never fatal, never blocks.
func (d *Daemon) send(m ntfyMsg) {
	d.pushAll(m)
	d.ntfySend(m)
}

// notifyEnabled says whether a notification would reach anyone.
func (d *Daemon) notifyEnabled() bool {
	return d.config().NtfyTopic != "" || d.st.PushSubCount() > 0
}

func (d *Daemon) pushPayload(m ntfyMsg) []byte {
	p := pushPayload{Title: m.Title, Body: firstN(m.Body, 1500), URL: m.Click, Tag: m.Group}
	if p.URL == "" {
		p.URL = d.webBase()
	}
	b, _ := json.Marshal(p)
	return b
}

func pushUrgency(m ntfyMsg) string {
	if m.Priority == "high" || m.Priority == "urgent" || m.Priority == "max" {
		return "high"
	}
	return "normal"
}

// pushAll delivers m to all subscriptions in the background.
func (d *Daemon) pushAll(m ntfyMsg) {
	subs, err := d.st.ListPushSubs()
	if err != nil || len(subs) == 0 {
		return
	}
	go func() {
		for _, s := range subs {
			if err := d.pushOne(context.Background(), s, m); err != nil && !errors.Is(err, errPushGone) {
				log.Printf("push: %s: %v", pushHost(s.Endpoint), err)
			}
		}
	}()
}

// pushOne sends m to one subscription and forgets it when the push service says it is
// gone (errPushGone).
func (d *Daemon) pushOne(ctx context.Context, s pushSub, m ntfyMsg) error {
	k, err := d.vapid()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	err = webPush(ctx, d.pushClient(), k, s, d.pushPayload(m), d.pushContact(), pushUrgency(m))
	if errors.Is(err, errPushGone) {
		_ = d.st.DeletePushSub(s.Endpoint)
		log.Printf("push: dropped expired subscription on %s", pushHost(s.Endpoint))
	}
	return err
}

func pushHost(endpoint string) string {
	h := strings.TrimPrefix(endpoint, "https://")
	h, _, _ = strings.Cut(h, "/")
	return h
}

// registerPush adds the PWA files and push endpoints to the web mux.
func (d *Daemon) registerPush(mux *http.ServeMux) {
	jsonOut := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	bad := func(w http.ResponseWriter, code int, err error) {
		jsonOut(w, code, map[string]string{"error": err.Error()})
	}
	static := func(path, ctype string, body []byte) {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", ctype)
			w.Header().Set("Cache-Control", "no-cache") // always revalidate: never a stale UI
			_, _ = w.Write(body)
		})
	}
	static("/manifest.webmanifest", "application/manifest+json", web.Manifest)
	static("/sw.js", "text/javascript; charset=utf-8", web.ServiceWorker)
	static("/push.js", "text/javascript; charset=utf-8", web.PushJS)
	for _, ic := range []struct {
		path string
		size int
	}{{"/icon-180.png", 180}, {"/apple-touch-icon.png", 180}, {"/icon-192.png", 192}, {"/icon-512.png", 512}} {
		static(ic.path, "image/png", web.Icon(ic.size))
	}

	mux.HandleFunc("GET /api/push/key", func(w http.ResponseWriter, r *http.Request) {
		k, err := d.vapid()
		if err != nil {
			bad(w, http.StatusInternalServerError, err)
			return
		}
		jsonOut(w, 200, map[string]any{
			"key":           k.PublicB64(),
			"subscriptions": d.st.PushSubCount(),
			"https_url":     d.httpsURL(),
			"https_error":   d.httpsError(),
		})
	})
	readSub := func(w http.ResponseWriter, r *http.Request) (pushSub, bool) {
		var s pushSub
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&s); err != nil {
			bad(w, http.StatusBadRequest, err)
			return s, false
		}
		return s, true
	}
	mux.HandleFunc("POST /api/push/subscribe", func(w http.ResponseWriter, r *http.Request) {
		s, ok := readSub(w, r)
		if !ok {
			return
		}
		if err := s.validate(); err != nil {
			bad(w, http.StatusBadRequest, err)
			return
		}
		if err := d.st.SavePushSub(s, r.UserAgent()); err != nil {
			bad(w, http.StatusInternalServerError, err)
			return
		}
		jsonOut(w, 200, map[string]any{"ok": true, "subscriptions": d.st.PushSubCount()})
	})
	mux.HandleFunc("POST /api/push/unsubscribe", func(w http.ResponseWriter, r *http.Request) {
		s, ok := readSub(w, r)
		if !ok {
			return
		}
		if err := d.st.DeletePushSub(s.Endpoint); err != nil {
			bad(w, http.StatusInternalServerError, err)
			return
		}
		jsonOut(w, 200, map[string]any{"ok": true, "subscriptions": d.st.PushSubCount()})
	})
}
