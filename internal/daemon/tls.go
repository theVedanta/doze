package daemon

// HTTPS on the board's MagicDNS name. Browsers only allow service workers and Web Push on
// a secure origin, and iOS only delivers push to a home-screen web app, so the phone page
// needs a real certificate. Tailscale issues one for <host>.<tailnet>.ts.net (Let's
// Encrypt) via `tailscale cert`, which needs HTTPS certificates enabled for the tailnet and
// the lidless user to be a Tailscale operator (`tailscale set --operator=lidless`).

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	certCheckEvery = 24 * time.Hour // tailscale renews when a third of the lifetime is left
	certRetryEvery = time.Hour
	httpsPort      = "443"
)

type tlsState struct {
	cert atomic.Pointer[tls.Certificate]
	on   atomic.Bool  // the 443 listener is serving
	host atomic.Value // string: MagicDNS name on the certificate

	mu      sync.Mutex
	err     string // why https is off (shown on the page and in lidless status)
	lastLog string
}

// httpsError is the reason https is unavailable, "" when it is up (or not attempted).
func (d *Daemon) httpsError() string {
	d.tlsx.mu.Lock()
	defer d.tlsx.mu.Unlock()
	return d.tlsx.err
}

func (d *Daemon) setHTTPSError(err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	d.tlsx.mu.Lock()
	d.tlsx.err = msg
	changed := msg != d.tlsx.lastLog
	d.tlsx.lastLog = msg
	d.tlsx.mu.Unlock()
	if changed && msg != "" {
		log.Printf("web: https off: %s", msg)
	}
}

// httpsURL is https://<magicdns> once the TLS listener is up, else "".
func (d *Daemon) httpsURL() string {
	if !d.tlsx.on.Load() {
		return ""
	}
	h, _ := d.tlsx.host.Load().(string)
	return "https://" + h
}

// httpsRedirect sends plain-http requests to the https origin while TLS is up.
func (d *Daemon) httpsRedirect(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u := d.httpsURL(); u != "" {
			http.Redirect(w, r, u+r.URL.RequestURI(), http.StatusTemporaryRedirect)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// serveTLS obtains (and keeps renewing) the Tailscale certificate and serves h on
// ip:443 once one is available. Failures are recorded for the page and retried hourly;
// plain http keeps working meanwhile.
func (d *Daemon) serveTLS(ctx context.Context, ip string, h http.Handler) {
	up := false
	for {
		wait := certCheckEvery
		if err := d.tlsStep(ctx, ip, h, &up); err != nil {
			d.setHTTPSError(err)
			wait = certRetryEvery
		} else {
			d.setHTTPSError(nil)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (d *Daemon) tlsStep(ctx context.Context, ip string, h http.Handler, up *bool) error {
	name := tailscaleDNSName()
	if name == "" {
		return errors.New("no MagicDNS name for this board (is MagicDNS enabled for the tailnet?)")
	}
	cert, err := d.obtainCert(ctx, name)
	if err != nil {
		return err
	}
	d.tlsx.cert.Store(cert)
	if *up {
		return nil
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, httpsPort))
	if err != nil {
		return fmt.Errorf("listen on port %s: %w", httpsPort, err)
	}
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				return d.tlsx.cert.Load(), nil
			},
		},
		ErrorLog: log.New(tlsLogFilter{}, "", 0),
	}
	go func() { <-ctx.Done(); srv.Close() }()
	go func() {
		err := srv.ServeTLS(ln, "", "")
		d.tlsx.on.Store(false)
		if ctx.Err() == nil {
			d.setHTTPSError(fmt.Errorf("https server stopped: %v", err))
		}
	}()
	*up = true
	d.tlsx.host.Store(name)
	d.tlsx.on.Store(true)
	if d.config().WebURL == "" {
		d.webURL.Store("https://" + name)
	}
	log.Printf("web UI on https://%s (%s)", name, ln.Addr())
	return nil
}

// obtainCert runs `tailscale cert` into <data>/tls and loads the result. When renewal
// fails but the files on disk are still valid, those are used (and the error logged).
func (d *Daemon) obtainCert(ctx context.Context, name string) (*tls.Certificate, error) {
	dir := filepath.Join(d.dir, "tls")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	crt, key := filepath.Join(dir, name+".crt"), filepath.Join(dir, name+".key")
	cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(cctx, "tailscale", "cert", "--cert-file", crt, "--key-file", key, name).CombinedOutput()
	if err != nil {
		reason := certErrReason(string(out), err)
		if c, lerr := loadCert(crt, key); lerr == nil {
			log.Printf("web: certificate renewal failed (%s); using the one on disk until %s", reason, c.Leaf.NotAfter.Format(time.DateOnly))
			return c, nil
		}
		return nil, errors.New(reason)
	}
	return loadCert(crt, key)
}

// loadCert loads a key pair and rejects it when expired (or about to).
func loadCert(crt, key string) (*tls.Certificate, error) {
	c, err := tls.LoadX509KeyPair(crt, key)
	if err != nil {
		return nil, err
	}
	if c.Leaf == nil {
		if c.Leaf, err = x509.ParseCertificate(c.Certificate[0]); err != nil {
			return nil, err
		}
	}
	if time.Until(c.Leaf.NotAfter) < time.Hour {
		return nil, fmt.Errorf("certificate expired %s", c.Leaf.NotAfter.Format(time.DateOnly))
	}
	return &c, nil
}

// certErrReason turns `tailscale cert` output into one line with the fix when known.
func certErrReason(out string, err error) string {
	if errors.Is(err, exec.ErrNotFound) {
		return "tailscale is not installed"
	}
	line := ""
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			line = l
			break
		}
	}
	if line == "" {
		line = err.Error()
	}
	line = "tailscale cert: " + firstN(line, 200)
	low := strings.ToLower(out)
	switch {
	case strings.Contains(low, "access denied") || strings.Contains(low, "permission denied") || strings.Contains(low, "operator"):
		return line + " (fix: sudo tailscale set --operator=lidless)"
	case strings.Contains(low, "https certificates") || strings.Contains(low, "does not support") || strings.Contains(low, "not enabled"):
		return line + " (fix: enable HTTPS certificates in the Tailscale admin console, DNS page)"
	}
	return line
}

// tlsLogFilter drops the TLS handshake noise of clients that reach :443 by IP.
type tlsLogFilter struct{}

func (tlsLogFilter) Write(p []byte) (int, error) {
	if !strings.Contains(string(p), "TLS handshake error") {
		log.Print(strings.TrimRight(string(p), "\n"))
	}
	return len(p), nil
}
