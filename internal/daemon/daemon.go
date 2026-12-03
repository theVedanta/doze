// Package daemon implements the board-side lidless daemon, the `lidless rpc` bridge and the web UI server.
package daemon

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

var idRe = regexp.MustCompile(`^[a-z0-9]{3,16}$`)
var nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// Daemon holds all board-side state.
type Daemon struct {
	dir   string
	cfg   Config
	cfgMu sync.RWMutex
	st    *Store

	queue chan string
	sem   chan struct{}
	runs  sync.WaitGroup // in-flight runTask goroutines

	mu       sync.Mutex
	pids     map[string]int  // running task id -> pid (process group leader)
	stopReq  map[string]bool // stop requested for task id
	systemd  bool
	webURL   atomic.Value // string
	ntfyBase string
	webAddr  string // --web-addr override

	gcx gcState // disk self-management (gc.go)

	clk   func() time.Time // test clock (nil = time.Now)
	grd   guardState       // budget / thermal / update holds (guard.go)
	sched schedState       // scheduled tasks (schedule.go)
	upd   updState         // claude update (claudeupdate.go)

	prev  previewState // phone previews (preview.go)
	board boardCache   // slow facts for the web Board page (board.go)
	tlsx  tlsState     // https on the MagicDNS name (tls.go)
	push  pushState    // web push subscriptions (push.go)

	verMu     sync.Mutex
	claudeVer string
	verAt     time.Time
}

func defaultDataDir() string {
	if d := os.Getenv("LIDLESS_DATA_DIR"); d != "" {
		return d
	}
	h, _ := os.UserHomeDir()
	return filepath.Join(h, proto.DataDirName)
}

func newDaemon(dir string, cfg Config) (*Daemon, error) {
	for _, sub := range []string{"", "mirrors", "worktrees", "tasks"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return nil, err
		}
	}
	st, err := OpenStore(filepath.Join(dir, "lidless.db"))
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	d := &Daemon{
		dir: dir, cfg: cfg, st: st,
		queue:    make(chan string, 4096),
		sem:      make(chan struct{}, cfg.MaxConcurrent),
		pids:     map[string]int{},
		stopReq:  map[string]bool{},
		ntfyBase: "https://ntfy.sh",
	}
	d.webURL.Store(cfg.WebURL)
	switch {
	case cfg.UseSystemd != nil:
		d.systemd = *cfg.UseSystemd
	default:
		d.systemd = probeSystemd()
		if !d.systemd {
			log.Printf("warning: transient user services unavailable; running claude without resource limits")
		}
	}
	return d, nil
}

// probeSystemd checks that transient user services can be created.
func probeSystemd() bool {
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "systemd-run", "--user", "--collect", "--quiet", "--wait", "true").Run() == nil
}

func (d *Daemon) taskDir(id string) string  { return filepath.Join(d.dir, "tasks", id) }
func (d *Daemon) logPath(id string) string  { return filepath.Join(d.taskDir(id), "log.jsonl") }
func (d *Daemon) worktree(id string) string { return filepath.Join(d.dir, "worktrees", id) }

// Run is `lidless daemon [--data-dir DIR] [--web-addr ADDR]`.
func Run(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	dir := fs.String("data-dir", defaultDataDir(), "data directory")
	webAddr := fs.String("web-addr", "", "listen address for the web UI (default: tailscale IPv4:web_port)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		return err
	}
	// The systemd unit's PATH lacks ~/.local/bin, where config push installs gh, jj,
	// node, etc. exec.Command resolves binaries against this process's PATH, so set it.
	_ = os.Setenv("PATH", taskPath())
	cfg, err := loadConfig(*dir)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	d, err := newDaemon(*dir, cfg)
	if err != nil {
		return err
	}
	d.webAddr = *webAddr
	defer d.st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	d.start(ctx)
	go d.serveWeb(ctx)
	log.Printf("lidless daemon %s ready (data %s, max_concurrent %d, systemd %v)", proto.Version, d.dir, cfg.MaxConcurrent, d.systemd)
	return d.serveSocket(ctx) // returns on ctx cancel; running tasks live on as systemd units
}

// start launches the dispatcher and reconciles tasks left from a previous daemon.
func (d *Daemon) start(ctx context.Context) {
	d.reconcile()
	go d.backfillTitles()
	go d.dispatch(ctx)
	go d.gcLoop(ctx)
	go d.scheduleLoop(ctx)
	go d.guardLoop(ctx)
	go d.netwatchLoop(ctx) // re-joins Wi-Fi on a headless board (netwatch.go)
	go d.claudeUpdateLoop(ctx)
	go d.digestLoop(ctx) // morning digest (digestpush.go)
}
