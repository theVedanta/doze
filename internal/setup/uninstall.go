package setup

import (
	"bufio"
	"flag"
	"os"
	"strings"

	"github.com/theVedanta/lidless/internal/remote"
)

// uninstallScript runs as root on the board. It removes what bootstrap added for lidless
// and leaves shared things alone (Tailscale, packages, swap, Go/Node in the deleted home).
func uninstallScript(keepData bool) string {
	s := `set -u
systemctl disable --now lidless >/dev/null 2>&1
loginctl terminate-user lidless >/dev/null 2>&1
loginctl disable-linger lidless >/dev/null 2>&1
rm -f /etc/systemd/system/lidless.service /etc/sudoers.d/lidless /usr/local/bin/lidless
rm -rf /etc/lidless
systemctl daemon-reload
command -v tailscale >/dev/null 2>&1 && tailscale set --operator= >/dev/null 2>&1
`
	if !keepData {
		s += `id lidless >/dev/null 2>&1 && { pkill -u lidless >/dev/null 2>&1; sleep 1; userdel -r lidless >/dev/null 2>&1 || userdel lidless; }
`
	}
	return s + "echo removed\n"
}

// Uninstall is `lidless uninstall`: removes lidless from the board (as the admin user,
// with sudo) and, via laptop, from this computer.
func Uninstall(args []string, laptop func() error) error {
	var keepData, boardOnly, laptopOnly, yes bool
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	fs.BoolVar(&keepData, "keep-data", false, "keep the lidless user and its home (repos, task history) on the board")
	fs.BoolVar(&boardOnly, "board-only", false, "only remove lidless from the board")
	fs.BoolVar(&laptopOnly, "laptop-only", false, "only remove lidless from this computer")
	fs.BoolVar(&yes, "yes", false, "don't ask for confirmation")
	if err := fs.Parse(args); err != nil {
		return err
	}
	s := &state{ui: newUI(), in: bufio.NewReader(os.Stdin)}
	s.o.yes = yes
	u := s.ui
	cfg, cfgErr := remote.Load()
	what := "this computer (config, Claude Code integration)"
	if !laptopOnly && cfgErr == nil {
		what = "the board at " + cfg.Host + " (service, credentials, sudo rule"
		if !keepData {
			what += ", the lidless user with every repo, worktree and unpushed task branch"
		}
		what += ")"
		if !boardOnly {
			what += " and this computer"
		}
	}
	u.line("This removes lidless from " + what + ".")
	if !yes && !s.confirm() {
		return errIncomplete
	}
	if !laptopOnly {
		if cfgErr != nil {
			u.fail("board", "no board configured on this computer", "remove it on the board by hand: see docs/TROUBLESHOOTING.md")
		} else {
			s.host, s.o.user = cfg.Host, cfg.AdminUser
			if !s.keyWorks() && len(adbDevices()) > 0 {
				s.adbAdmin = true
			}
			if !s.keyWorks() {
				u.fail("board", "can't reach "+cfg.AdminUser+"@"+cfg.Host, "connect to the board's network/Tailscale or plug it in over USB, then re-run")
			} else if s.stepSudo() {
				u.start("remove lidless from the board")
				if out, err := s.rootRun(uninstallScript(keepData)); err != nil || !strings.Contains(out, "removed") {
					u.fail("board", firstLine(out), "re-run `lidless uninstall --board-only`")
				} else {
					u.ok("board", "service, credentials and sudo rule removed"+map[bool]string{true: "; lidless user kept", false: "; lidless user and data removed"}[keepData])
					u.info("Tailscale stays installed; to drop the board from your tailnet: ssh " + cfg.AdminUser + "@" + cfg.Host + " sudo tailscale logout")
				}
			}
		}
	}
	if !boardOnly {
		if laptop != nil {
			if err := laptop(); err != nil {
				u.fail("claude code on this computer", err.Error(), "`lidless claude uninstall`")
			} else {
				u.ok("claude code on this computer", "MCP server, skill and hooks removed")
			}
		}
		if err := os.RemoveAll(remote.Dir()); err != nil {
			u.fail("laptop config", err.Error(), "")
		} else {
			u.ok("laptop config", remote.Dir()+" removed; delete the lidless binary itself with: rm \"$(command -v lidless)\"")
		}
	}
	if u.failed > 0 {
		return errIncomplete
	}
	return nil
}

func (s *state) confirm() bool {
	if !s.interactive() {
		s.ui.line("not a terminal: pass --yes to confirm")
		return false
	}
	a, err := s.prompt("  continue? [y/N] ")
	a = strings.ToLower(a)
	return err == nil && (a == "y" || a == "yes")
}
