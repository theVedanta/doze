package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/theVedanta/lidless/internal/proto"
	"github.com/theVedanta/lidless/internal/remote"
)

// claudeLaptop is the laptop's Claude Code integration state.
type claudeLaptop struct {
	OnPath, MCP, Skill, Hooks bool
}

// doctorProbes are the side effects the checks need (injectable in tests).
type doctorProbes struct {
	loadConfig  func() (*remote.Config, error)
	ssh         func(cfg *remote.Config, script string) (string, error) // runs script on the board as cfg.User
	call        func(cfg *remote.Config, req proto.Request) (*proto.Response, error)
	claudeState func() claudeLaptop
	version     string
}

func realDoctorProbes() doctorProbes {
	return doctorProbes{
		loadConfig: load,
		ssh: func(cfg *remote.Config, script string) (string, error) {
			cmd := remote.SSH(cfg.User, cfg.Host, false, script)
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			err := cmd.Run()
			return strings.TrimSpace(out.String()), err
		},
		call:        func(cfg *remote.Config, req proto.Request) (*proto.Response, error) { return cfg.Call(req) },
		claudeState: realClaudeState,
		version:     proto.Version,
	}
}

func realClaudeState() claudeLaptop {
	var s claudeLaptop
	_, err := exec.LookPath("claude")
	s.OnPath = err == nil
	ch, err := claudeHome()
	if err != nil {
		return s
	}
	h, _ := os.UserHomeDir()
	if b, err := os.ReadFile(filepath.Join(h, ".claude.json")); err == nil {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			servers, _ := m["mcpServers"].(map[string]any)
			_, s.MCP = servers["lidless"]
		}
	}
	_, skillErr := os.Stat(filepath.Join(ch, "skills", "lidless", "SKILL.md"))
	s.Skill = skillErr == nil
	st, _ := readSettings(filepath.Join(ch, "settings.json"))
	s.Hooks = hookInstalled(st) && hookSpecInstalled(st, promptHook) && hookSpecInstalled(st, toolHook)
	return s
}

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	verbose := fs.Bool("verbose", false, "")
	if _, err := parseFlags(fs, args); err != nil {
		return err
	}
	return runDoctor(os.Stdout, realDoctorProbes(), colorEnabled(), *verbose)
}

type doctorRun struct {
	w       io.Writer
	color   bool
	verbose bool
	failed  bool
}

func (d *doctorRun) ok(name, detail string) {
	fmt.Fprintf(d.w, "%s %s  %s\n", paint(d.color, cGreen, "✓"), name, detail)
}

func (d *doctorRun) warn(name, problem, fix string) {
	fmt.Fprintf(d.w, "%s %s  %s\n", paint(d.color, cYellow, "!"), name, problem)
	if fix != "" {
		fmt.Fprintf(d.w, "    fix: %s\n", fix)
	}
}

func (d *doctorRun) fail(name, problem, fix string) {
	d.failed = true
	fmt.Fprintf(d.w, "%s %s  %s\n", paint(d.color, cRed, "✗"), name, problem)
	if fix != "" {
		fmt.Fprintf(d.w, "    fix: %s\n", fix)
	}
}

func (d *doctorRun) skip(name, why string) {
	fmt.Fprintf(d.w, "%s\n", paint(d.color, cDim, "· "+name+"  skipped ("+why+")"))
}

func (d *doctorRun) note(s string) {
	if d.verbose && s != "" {
		fmt.Fprintf(d.w, "    %s\n", paint(d.color, cDim, oneLineStr(s)))
	}
}

// httpsFix maps a daemon HTTPS error to the one-line action that resolves it.
func httpsFix(errText string) string {
	return httpsFixFor(errText, "<admin>", "<host>")
}

func httpsFixFor(errText, admin, host string) string {
	t := strings.ToLower(errText)
	switch {
	case strings.Contains(t, "does not support getting tls certs"),
		strings.Contains(t, "https") && (strings.Contains(t, "disabled") || strings.Contains(t, "not enabled")):
		return "enable HTTPS certificates: https://login.tailscale.com/admin/dns (then wait a minute)"
	case strings.Contains(t, "access denied"), strings.Contains(t, "operator"):
		return "ssh " + admin + "@" + host + " sudo tailscale set --operator=lidless"
	case strings.Contains(t, "magicdns"):
		return "enable MagicDNS: https://login.tailscale.com/admin/dns"
	}
	return "ssh " + admin + "@" + host + " sudo systemctl restart lidless" // the daemon retries hourly
}

func runDoctor(w io.Writer, p doctorProbes, color, verbose bool) error {
	d := &doctorRun{w: w, color: color, verbose: verbose}
	finish := func() error {
		if d.failed {
			return ErrSilent
		}
		return nil
	}
	laptop := func() {
		cs := p.claudeState()
		switch {
		case !cs.OnPath:
			d.warn("laptop claude", "Claude Code not installed on this laptop (only needed for the MCP integration)", "")
		case cs.MCP && cs.Skill && cs.Hooks:
			d.ok("laptop claude", "MCP server, skill and hooks installed")
		default:
			var miss []string
			if !cs.MCP {
				miss = append(miss, "MCP server")
			}
			if !cs.Skill {
				miss = append(miss, "skill")
			}
			if !cs.Hooks {
				miss = append(miss, "hooks")
			}
			d.fail("laptop claude", "missing: "+strings.Join(miss, ", "), "lidless claude install")
		}
	}
	boardChecks := []string{"daemon", "version", "claude on board", "github", "tailscale", "https", "notifications", "disk", "queue"}
	skipFrom := func(from int, why string) {
		for _, n := range boardChecks[from:] {
			d.skip(n, why)
		}
	}

	// 1. config
	cfg, err := p.loadConfig()
	if err != nil {
		d.fail("config", err.Error(), "lidless setup")
		skipFrom(0, "no config")
		d.skip("board reachable", "no config")
		d.skip("laptop claude", "no config")
		return finish()
	}
	d.ok("config", cfg.Host)

	// 2. board reachable
	if out, err := p.ssh(cfg, "true"); err != nil {
		d.fail("board reachable", "cannot ssh as "+cfg.User+"@"+cfg.Host,
			"laptop can't reach "+cfg.Host+": connect this laptop to Tailscale (same account as the board) or the board's Wi-Fi, then re-run; or `lidless setup` over USB")
		d.note(out)
		skipFrom(0, "board unreachable")
		laptop()
		return finish()
	}
	d.ok("board reachable", cfg.User+"@"+cfg.Host)
	admin := cfg.AdminUser
	target := admin + "@" + cfg.Host

	// 3. daemon
	var st *proto.Status
	resp, err := p.call(cfg, proto.Request{Op: "status"})
	if err == nil && (resp == nil || resp.Status == nil) {
		err = errors.New("empty status response")
	}
	if err != nil {
		d.fail("daemon", err.Error(), "ssh "+target+" sudo systemctl restart lidless  (logs: ssh "+target+" journalctl -u lidless -n 50)")
	} else {
		st = resp.Status
		d.ok("daemon", "running")
	}

	if st == nil {
		for _, n := range []string{"version", "claude on board", "github"} {
			d.skip(n, "daemon not responding")
		}
	} else {
		// 4. version
		if st.QVersion == p.version {
			d.ok("version", p.version)
		} else {
			d.warn("version", "laptop "+p.version+" vs board "+firstNonEmptyStr(st.QVersion, "unknown"), "lidless upgrade")
		}
		// 5. claude on board
		switch {
		case st.ClaudeVersion == "":
			d.fail("claude on board", "Claude Code not installed on the board", "lidless setup")
		case st.ClaudeAuth == "":
			d.fail("claude on board", st.ClaudeVersion+", no credentials", "lidless setup (it asks for a token)")
		default:
			d.ok("claude on board", st.ClaudeVersion+" ("+st.ClaudeAuth+")")
		}
		// 6. github
		ar, err := p.call(cfg, proto.Request{Op: "auth.status"})
		switch {
		case err != nil || ar == nil || ar.Auth == nil:
			d.warn("github", "could not read the board's GitHub login", "lidless auth status")
		case ar.Auth.GHUser == "":
			d.warn("github", "board not logged in to GitHub", "lidless auth push")
		default:
			d.ok("github", ar.Auth.GHUser)
		}
	}

	// 7. tailscale
	tsOut, tsErr := p.ssh(cfg, "tailscale ip -4")
	tsIP := ""
	if tsErr == nil {
		for _, f := range strings.Fields(tsOut) {
			if a, err := netip.ParseAddr(f); err == nil && a.Is4() {
				tsIP = f
				break
			}
		}
	}
	if tsIP == "" {
		d.fail("tailscale", "no Tailscale IPv4 on the board", "lidless setup (logs the board into Tailscale)")
		d.note(tsOut)
	} else {
		d.ok("tailscale", tsIP)
	}

	if st == nil {
		for _, n := range []string{"https", "notifications", "disk", "queue"} {
			d.skip(n, "daemon not responding")
		}
		laptop()
		return finish()
	}

	// 8. https
	if strings.HasPrefix(st.WebURL, "https://") && st.HTTPSError == "" {
		d.ok("https", st.WebURL)
	} else {
		prob := firstNonEmptyStr(st.HTTPSError, "page is served over http only")
		d.fail("https", oneLineStr(prob), httpsFixFor(st.HTTPSError, admin, cfg.Host))
	}
	// 9. notifications
	if st.PushDevices > 0 {
		d.ok("notifications", fmt.Sprintf("%d device(s)", st.PushDevices))
	} else {
		d.warn("notifications", "no phone subscribed",
			"open "+st.WebURL+" on your phone → Share → Add to Home Screen → open it → Settings → Notifications on")
	}
	// 10. disk
	if st.DiskFreeGB < 3 {
		d.warn("disk", fmt.Sprintf("only %.1f GB free", st.DiskFreeGB), "lidless gc")
	} else {
		d.ok("disk", fmt.Sprintf("%.1f GB free", st.DiskFreeGB))
	}
	// 11. queue
	if st.QueuePaused {
		d.warn("queue", "paused: "+firstNonEmptyStr(st.PauseReason, "no reason given"), "")
	} else {
		d.ok("queue", "running")
	}
	// 12. laptop claude
	laptop()
	return finish()
}
