// Package setup implements `lidless setup`: provision a board from the laptop.
//
// The flow is a checklist of idempotent steps; re-running fixes whatever is missing.
// Every question is asked up front (Wi-Fi, sudo password, Claude token, two y/N), so the
// long part (downloads on the board) runs unattended until the Tailscale login click.
package setup

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/theVedanta/lidless/internal/remote"
)

// Reporter is the checklist the laptop-side hooks print to.
type Reporter interface {
	Start(name string)
	OK(name, detail string)
	Skip(name, note string)
	Fail(name, reason, fix string)
}

// Hooks are the laptop-side steps that live in package cli (it imports setup, not the
// other way round). Nil hooks are skipped.
type Hooks struct {
	// BoardTools installs node, pnpm, gh, ... for the service user (no sudo).
	BoardTools func(cfg *remote.Config, r Reporter)
	// GitHub logs the board's gh in with token and copies the laptop's git identity.
	GitHub func(cfg *remote.Config, token string) (login string, err error)
	// ClaudeInstall adds the MCP server, skill and hooks to the laptop's Claude Code.
	ClaudeInstall func() error
}

type opts struct {
	host, user, ntfyTopic, binary, wifi string
	skipSmoke, usb, yes, verbose        bool
}

type state struct {
	o          opts
	h          Hooks
	ui         *ui
	in         *bufio.Reader
	prev       *remote.Config // laptop config from an earlier run (resume)
	host       string         // how the laptop reaches the board right now
	lanHost    string
	arch       string // board arch: arm64 | amd64
	viaUSB     bool
	pw         string
	sudoNoPass bool
	pub        string
	tokenVar   string
	token      string
	topic      string
	tsIP       string
	tsDNS      string
	tsPending  string // login URL while waiting for the click
	webURL     string
	ghToken    string // laptop gh token, when the user agreed to share it
	wantClaude bool
	// adbAdmin: the laptop can't reach the board over the LAN (e.g. Wi-Fi client
	// isolation), so admin commands go over USB (adb) until Tailscale is up.
	adbAdmin bool
}

var errIncomplete = errors.New("setup incomplete; fix the ✗ above and re-run `lidless setup` (finished steps are skipped)")

// Run is the entry point for `lidless setup`.
func Run(args []string, h Hooks) error {
	var o opts
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.StringVar(&o.host, "host", "", "board address (skips USB/mDNS discovery)")
	fs.StringVar(&o.user, "user", "", "admin user on the board (default: arduino over USB, else your laptop user name)")
	fs.StringVar(&o.wifi, "wifi", "", "Wi-Fi network for the board (default: the one this computer is on)")
	fs.StringVar(&o.ntfyTopic, "ntfy-topic", "", "optional: also send notifications to ntfy.sh/<topic>")
	fs.StringVar(&o.binary, "binary", "", "linux lidless binary to upload (default: matching release or ./dist)")
	fs.BoolVar(&o.skipSmoke, "skip-smoke", false, "skip the claude -p smoke test")
	fs.BoolVar(&o.usb, "usb", false, "use USB (adb) even when the board is reachable on the network")
	fs.BoolVar(&o.yes, "yes", false, "answer yes to the y/N questions")
	fs.BoolVar(&o.verbose, "verbose", false, "show every bootstrap line")
	if err := fs.Parse(args); err != nil {
		return err
	}
	s := &state{o: o, h: h, ui: newUI(), in: bufio.NewReader(os.Stdin)}
	return s.run()
}

func (s *state) run() error {
	start := time.Now()
	s.ui.line(s.ui.paint("1", "lidless setup") + s.ui.paint("2", "  (re-run any time: finished steps are skipped)"))
	steps := []func() bool{
		s.stepBoard, s.stepSSH, s.stepSudo, s.stepAuth, s.stepAsk,
		s.stepUpload, s.stepBootstrap, s.stepTailscale, s.stepSave, s.stepDaemon, s.stepLaptop,
	}
	for _, f := range steps {
		if !f() {
			s.ui.line("")
			return errIncomplete
		}
	}
	s.finish(time.Since(start))
	if s.ui.failed > 0 {
		return errIncomplete
	}
	return nil
}

// ---- prompts ----

func (s *state) interactive() bool { return term.IsTerminal(int(os.Stdin.Fd())) }

func (s *state) prompt(label string) (string, error) {
	s.ui.clear()
	if !s.interactive() {
		return "", errors.New("needs an answer but stdin is not a terminal")
	}
	fmt.Fprint(os.Stdout, label)
	l, err := s.in.ReadString('\n')
	return strings.TrimSpace(l), err
}

func (s *state) promptSecret(label string) (string, error) {
	s.ui.clear()
	if !s.interactive() {
		return "", fmt.Errorf("need a terminal to read a password")
	}
	fmt.Fprint(os.Stdout, label)
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stdout)
	return string(b), err
}

// yes asks a y/N question (default yes). --yes or no terminal answers yes.
func (s *state) yes(q string) bool {
	if s.o.yes || !s.interactive() {
		return true
	}
	a, err := s.prompt("  " + q + " [Y/n] ")
	if err != nil {
		return false
	}
	a = strings.ToLower(a)
	return a == "" || a == "y" || a == "yes"
}

// ---- step: find the board ----

func (s *state) stepBoard() bool {
	u := s.ui
	u.start("find board")
	if c, err := remote.Load(); err == nil {
		s.prev = c
	}
	if s.o.user == "" && s.prev != nil {
		s.o.user = s.prev.AdminUser
	}
	if s.o.host != "" {
		s.host = s.o.host
		return s.boardFound(s.host + ", from --host")
	}
	if s.prev != nil && s.prev.Host != "" && !s.o.usb && s.o.user != "" {
		s.host = s.prev.Host
		if s.keyWorks() {
			return s.boardFound(s.host + ", from the last setup")
		}
	}
	if adbBin() == "" {
		if _, err := platformToolsURL(); err == nil {
			u.start("download adb (Android platform-tools: talks to the board over USB)")
			if err := fetchADB(); err != nil {
				u.info("could not download adb: " + err.Error())
			}
		}
	}
	for i := 0; i < 3 && len(adbDevices()) == 0 && adbBin() != ""; i++ {
		time.Sleep(time.Second) // a just-plugged board takes a moment to enumerate
	}
	if len(adbDevices()) > 0 {
		return s.usbBootstrap()
	}
	if s.o.usb {
		u.fail("find board", "no board on USB", usbHint())
		return false
	}
	u.start("find board (mDNS)")
	if h := discover(); h != "" {
		s.host = h
		return s.boardFound(h + ", mDNS")
	}
	u.fail("find board", "no board on USB or the local network", usbHint()+"; or pass --host <ip>")
	return false
}

func usbHint() string {
	if adbBin() == "" {
		return "install adb (brew install android-platform-tools / sudo apt install adb), plug the board in with a data USB-C cable, re-run"
	}
	return "plug the board in with a data USB-C cable (some cables are charge-only) and wait for it to boot (~1 min), then re-run; `adb devices` should list it"
}

func (s *state) boardFound(detail string) bool {
	if s.o.user == "" {
		def := os.Getenv("USER")
		if def == "" {
			def = "pi"
		}
		s.o.user = def
		if s.interactive() {
			if a, err := s.prompt(fmt.Sprintf("  admin user on the board [%s]: ", def)); err == nil && a != "" {
				s.o.user = a
			}
		}
	}
	s.lanHost = s.host
	s.ui.ok("find board", detail)
	return true
}

func (s *state) usbBootstrap() bool {
	u := s.ui
	s.viaUSB = true
	if s.o.user == "" {
		s.o.user = "arduino"
		if who, err := adbShell("whoami"); err == nil && who != "" && who != "root" && !strings.ContainsAny(who, " \n") {
			s.o.user = who
		}
	}
	ip := adbWlanIP()
	if ip == "" {
		u.ok("find board", "USB")
		ssid, pw, err := s.chooseWifi()
		if err != nil {
			u.fail("board Wi-Fi", err.Error(), "re-run `lidless setup` (or `lidless setup --wifi <name>`)")
			return false
		}
		u.start("board joins " + ssid)
		ip, err = boardJoinWifi(ssid, pw)
		if err != nil {
			u.fail("board Wi-Fi", err.Error(), "check the password, and that it is a WPA2/WPA3-Personal network (not enterprise or a captive portal); re-run")
			return false
		}
		u.ok("board Wi-Fi", ssid+", "+ip)
	} else {
		u.ok("find board", "USB, on Wi-Fi as "+ip)
	}
	u.start("enable ssh over USB")
	// Fresh UNO Q images ship without SSH host keys, so sshd exits with
	// "no hostkeys available". dpkg-reconfigure (NOPASSWD on the UNO Q) generates them.
	if out, _ := adbShell("ls /etc/ssh/ssh_host_ed25519_key 2>/dev/null"); strings.TrimSpace(out) == "" {
		if out, err := adbShell("sudo -n /usr/sbin/dpkg-reconfigure openssh-server"); err != nil {
			u.fail("enable ssh", "generate host keys: "+firstLine(out), "on the board: sudo dpkg-reconfigure openssh-server")
			return false
		}
	}
	for _, c := range []string{"enable ssh", "start ssh", "enable avahi-daemon", "start avahi-daemon"} {
		if out, err := adbShell("sudo -n systemctl " + c); err != nil && strings.Contains(c, "ssh") {
			u.fail("enable ssh", "systemctl "+c+": "+firstLine(out), "on the board: sudo systemctl "+c)
			return false
		}
	}
	host := ip
	if hn, err := adbShell("hostname"); err == nil && hn != "" {
		name := strings.TrimSpace(hn) + ".local"
		for i := 0; i < 4; i++ {
			if resolves(name, 1500*time.Millisecond) {
				host = name
				break
			}
		}
	}
	s.host, s.lanHost = host, host
	u.ok("enable ssh", host)
	return true
}

// ---- step: ssh key ----

func (s *state) sshAs(user string, cmd string) *exec.Cmd {
	if s.adbAdmin && user == s.o.user {
		return exec.Command(adbBin(), "shell", cmd)
	}
	return remote.SSH(user, s.host, false, cmd)
}

func (s *state) keyWorks() bool {
	return s.sshAs(s.o.user, "true").Run() == nil
}

func (s *state) stepSSH() bool {
	u := s.ui
	u.start("ssh key")
	pub, err := pubKey()
	if err != nil {
		u.fail("ssh key", err.Error(), "create one with: ssh-keygen -t ed25519")
		return false
	}
	s.pub = pub
	if s.viaUSB {
		cmd := fmt.Sprintf("mkdir -p ~/.ssh && chmod 700 ~/.ssh && touch ~/.ssh/authorized_keys && { grep -qxF %s ~/.ssh/authorized_keys || echo %s >> ~/.ssh/authorized_keys; } && chmod 600 ~/.ssh/authorized_keys", shq(pub), shq(pub))
		if out, err := adbShell(cmd); err != nil {
			u.fail("ssh key", "adb: "+firstLine(out), "")
			return false
		}
	}
	for i := 0; i < 6; i++ { // ssh may take a moment to start listening
		if s.keyWorks() {
			u.ok("ssh key", s.o.user+"@"+s.host)
			return s.detectArch()
		}
		if !s.viaUSB {
			break
		}
		time.Sleep(time.Second)
	}
	if s.viaUSB {
		// The key is installed, but this network keeps devices apart (client isolation,
		// common on campus/hotel Wi-Fi). Continue over USB; Tailscale is the path later.
		s.adbAdmin = true
		u.ok("ssh key", "installed; this Wi-Fi isolates devices, so setup continues over USB until Tailscale is up")
		return s.detectArch()
	}
	for attempt := 0; attempt < 3; attempt++ {
		pw, err := s.promptSecret(fmt.Sprintf("  password for %s@%s (to install your ssh key): ", s.o.user, s.host))
		if err != nil {
			u.fail("ssh key", err.Error(), "run setup from a terminal, or: ssh-copy-id "+s.o.user+"@"+s.host)
			return false
		}
		u.start("install ssh key")
		if err := installKeyWithPassword(s.o.user, s.host, pw, pub); err != nil {
			u.line(u.paint("31", "  ✗ "+firstLine(err.Error())))
			continue
		}
		s.pw = pw
		if s.keyWorks() {
			u.ok("ssh key", "installed for "+s.o.user+"@"+s.host)
			return s.detectArch()
		}
	}
	u.fail("ssh key", "could not log in", "check the user and password: ssh "+s.o.user+"@"+s.host+" (or pass --user)")
	return false
}

func (s *state) detectArch() bool {
	out, err := s.sshAs(s.o.user, "uname -m").Output()
	s.arch = boardArch(string(out))
	if err != nil || s.arch == "" {
		s.ui.fail("board", "unsupported CPU: "+strings.TrimSpace(string(out)), "lidless runs on 64-bit arm64 or amd64 Linux; on a Pi, flash the 64-bit OS")
		return false
	}
	if out, err := s.sshAs(s.o.user, "command -v systemctl >/dev/null && echo ok").Output(); err != nil || !strings.Contains(string(out), "ok") {
		s.ui.fail("board", "no systemd", "lidless needs a systemd-based Linux (Debian, Raspberry Pi OS, Ubuntu)")
		return false
	}
	return true
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		return strings.TrimSpace(s[i+1:])
	}
	return s
}

// ---- step: sudo ----

func (s *state) sudoCmd(script string) (*exec.Cmd, string) {
	if s.sudoNoPass {
		return s.sshAs(s.o.user, "sudo -n bash -c "+shq(script)), ""
	}
	return s.sshAs(s.o.user, `sudo -S -p "" bash -c `+shq(script)), s.pw + "\n"
}

// rootRun runs a short shell snippet as root, returning combined output.
func (s *state) rootRun(script string) (string, error) {
	cmd, stdin := s.sudoCmd(script)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (s *state) stepSudo() bool {
	u := s.ui
	u.start("admin access")
	if s.sshAs(s.o.user, "sudo -n true").Run() == nil {
		s.sudoNoPass = true
		u.ok("admin access", "passwordless sudo")
		return true
	}
	for attempt := 0; attempt < 3; attempt++ {
		if s.pw == "" {
			pw, err := s.promptSecret(fmt.Sprintf("  board password for %s (sudo; used now, never stored): ", s.o.user))
			if err != nil {
				u.fail("admin access", err.Error(), "run setup from a terminal")
				return false
			}
			s.pw = pw
		}
		u.start("admin access")
		if _, err := s.rootRun("true"); err == nil {
			u.ok("admin access", "sudo verified")
			return true
		}
		u.line(u.paint("31", "  ✗ sudo rejected that password"))
		s.pw = ""
	}
	hint := "the admin user needs sudo; check with: ssh " + s.o.user + "@" + s.host + " sudo -v"
	if s.viaUSB {
		hint = "forgot it? on an UNO Q, `adb shell sudo arduino-passwd` sets a new one"
	}
	u.fail("admin access", "sudo password rejected", hint)
	return false
}

// ---- step: Claude credentials ----

func (s *state) stepAuth() bool {
	u := s.ui
	u.start("claude credentials")
	if k := os.Getenv("CLAUDE_CODE_OAUTH_TOKEN"); k != "" {
		s.tokenVar, s.token = "CLAUDE_CODE_OAUTH_TOKEN", k
		u.ok("claude credentials", "CLAUDE_CODE_OAUTH_TOKEN from your environment")
		return true
	}
	if _, err := s.rootRun(`grep -qE '^(CLAUDE_CODE_OAUTH_TOKEN|ANTHROPIC_API_KEY)=' /etc/lidless/env`); err == nil {
		u.skip("claude credentials", "already on the board")
		return true
	}
	if k := os.Getenv("ANTHROPIC_API_KEY"); k != "" {
		s.tokenVar, s.token = "ANTHROPIC_API_KEY", k
		u.ok("claude credentials", "ANTHROPIC_API_KEY from your environment (billed per token)")
		return true
	}
	if _, err := exec.LookPath("claude"); err == nil && s.interactive() {
		u.info("the board needs its own Claude login: `claude setup-token` opens your browser (uses your Claude subscription)")
		cmd := exec.Command("claude", "setup-token")
		var buf bytes.Buffer
		cmd.Stdin, cmd.Stderr = os.Stdin, os.Stderr
		cmd.Stdout = io.MultiWriter(os.Stdout, &buf)
		if err := cmd.Run(); err == nil {
			if tok := extractToken(buf.String()); tok != "" {
				s.tokenVar, s.token = "CLAUDE_CODE_OAUTH_TOKEN", tok
				u.ok("claude credentials", "subscription token from claude setup-token")
				return true
			}
		}
	}
	tok, err := s.promptSecret("  paste a Claude token (from `claude setup-token`) or an API key (sk-ant-api…): ")
	tok = strings.TrimSpace(tok)
	switch {
	case err != nil || !tokenRE.MatchString(tok):
		u.fail("claude credentials", "no token", "install Claude Code and run `claude setup-token`, or export ANTHROPIC_API_KEY; then re-run")
		return false
	case strings.HasPrefix(tok, "sk-ant-api"):
		s.tokenVar, s.token = "ANTHROPIC_API_KEY", tok
	default:
		s.tokenVar, s.token = "CLAUDE_CODE_OAUTH_TOKEN", tok
	}
	u.ok("claude credentials", "pasted")
	return true
}

// ---- step: the remaining questions, asked now so the rest runs unattended ----

func (s *state) stepAsk() bool {
	u := s.ui
	if s.h.GitHub != nil {
		out, err := exec.Command("gh", "auth", "token", "--hostname", "github.com").Output()
		tok := strings.TrimSpace(string(out))
		switch {
		case err != nil || tok == "":
			u.skip("github", "gh is not logged in on this computer; later: `lidless auth push` (or `lidless auth login`)")
		case s.yes("Let the board push branches and open PRs with your GitHub login (copies `gh auth token`)?"):
			s.ghToken = tok
		default:
			u.skip("github", "not shared; later: `lidless auth push`")
		}
	}
	if s.h.ClaudeInstall != nil {
		if _, err := exec.LookPath("claude"); err == nil {
			s.wantClaude = s.yes("Add lidless to Claude Code on this computer (MCP server + skill), so Claude can hand work to the board?")
		}
	}
	return true
}

// ---- step: upload the binary ----

func (s *state) stepUpload() bool {
	u := s.ui
	u.start("lidless binary for the board")
	bin, err := FindLinuxBinary(s.o.binary, s.arch)
	if err != nil {
		u.fail("lidless binary", err.Error(), "pass --binary <path to lidless-linux-"+s.arch+">")
		return false
	}
	sum, err := FileSHA(bin)
	if err != nil {
		u.fail("lidless binary", err.Error(), "")
		return false
	}
	out, _ := s.sshAs(s.o.user, "sha256sum /usr/local/bin/lidless 2>/dev/null").Output()
	if f := strings.Fields(string(out)); len(f) > 0 && f[0] == sum {
		u.skip("upload lidless", "board already has this build")
		return true
	}
	u.start("upload lidless")
	args := append(remote.SSHOpts(), bin, s.o.user+"@"+s.host+":/tmp/lidless-upload")
	up := exec.Command("scp", args...)
	if s.adbAdmin {
		up = exec.Command(adbBin(), "push", bin, "/tmp/lidless-upload")
	}
	if out, err := up.CombinedOutput(); err != nil {
		u.fail("upload lidless", firstLine(string(out)), "check free space in /tmp on the board and ssh access")
		return false
	}
	u.ok("upload lidless", fmt.Sprintf("%s, %.1f MB", filepath.Base(bin), float64(fileSize(bin))/1e6))
	return true
}

func fileSize(p string) int64 {
	st, err := os.Stat(p)
	if err != nil {
		return 0
	}
	return st.Size()
}

// ---- step: bootstrap the board ----

const bootWrapper = `umask 077; f=$(mktemp /tmp/lidless-boot.XXXXXX); cat >"$f"; bash "$f" </dev/null; rc=$?; rm -f "$f"; exit $rc`

func tsAuthKey() string {
	if k := os.Getenv("LIDLESS_TS_AUTHKEY"); k != "" {
		return k
	}
	return os.Getenv("TS_AUTHKEY")
}

func (s *state) stepBootstrap() bool {
	u := s.ui
	s.topic = s.o.ntfyTopic
	if s.topic == "" && s.prev != nil {
		s.topic = s.prev.NtfyTopic
	}
	script, err := renderBootstrap(bootData{
		Smoke: !s.o.skipSmoke, NtfyTopic: s.topic, TSAuthKey: tsAuthKey(),
		TokenVar: s.tokenVar, Token: s.token, PubKey: s.pub,
	})
	if err != nil {
		u.fail("bootstrap", err.Error(), "")
		return false
	}
	cmd, stdin := s.sudoCmd(bootWrapper)
	cmd.Stdin = strings.NewReader(stdin + script)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		u.fail("bootstrap", err.Error(), "")
		return false
	}
	u.start("configuring the board (first run downloads ~300 MB, a few minutes)")
	if err := cmd.Start(); err != nil {
		u.fail("bootstrap", err.Error(), "")
		return false
	}
	sawDone, fatal := false, false
	sc := bufio.NewScanner(pipe)
	sc.Buffer(make([]byte, 1<<16), 1<<20)
	for sc.Scan() {
		st, ok := parseStep(sc.Text())
		if !ok {
			if s.o.verbose {
				u.line(u.paint("2", "  | "+sc.Text()))
			}
			continue
		}
		if st.Name == "done" {
			sawDone = true
			continue
		}
		if s.handleStep(st) {
			fatal = true
		}
		u.start("configuring the board")
	}
	err = cmd.Wait()
	u.clear()
	if fatal {
		return false
	}
	if err != nil || !sawDone {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" && err != nil {
			msg = err.Error()
		}
		u.fail("bootstrap", firstLine(msg), "re-run `lidless setup` (add --verbose to see every line)")
		return false
	}
	return true
}

// handleStep renders one script step line; returns true if the run must abort.
func (s *state) handleStep(st stepLine) (abort bool) {
	u := s.ui
	label := stepLabels[st.Name]
	if label == "" {
		label = st.Name
	}
	switch st.Status {
	case "ok":
		if st.Name == "tailscale" {
			s.tsIP = st.Detail
		}
		u.ok(label, st.Detail)
	case "skip":
		u.skip(label, st.Detail)
	case "info":
		if s.o.verbose {
			u.info(st.Name + ": " + st.Detail)
		}
	case "url":
		s.tsPending = st.Detail
		u.ok(label, "installed; log in below once the board is configured")
	case "fail":
		if st.Name == "smoke" {
			s.smokeFail(st.Detail)
			return false
		}
		u.fail(label, st.Detail, stepHints[st.Name])
		switch st.Name {
		case "user", "binary", "credentials", "claude":
			return true
		}
	}
	return false
}

func (s *state) smokeFail(detail string) {
	u := s.ui
	if strings.HasPrefix(detail, "timeout") {
		u.fail("claude -p smoke test", "claude -p hung for 90s",
			"known arm64 hang; see docs/TROUBLESHOOTING.md (stdin must be /dev/null, autoupdater off)")
		return
	}
	u.fail("claude -p smoke test", detail, "check the Claude token and the board's internet; see docs/TROUBLESHOOTING.md")
}

// ---- step: tailscale login, https ----

func (s *state) stepTailscale() bool {
	u := s.ui
	if s.tsPending != "" && s.tsIP == "" {
		u.line("")
		u.line(u.paint("1", "Log the board in to Tailscale") + " (free; it lets your phone and laptop reach the board from anywhere).")
		u.line("Open this link, or scan it with your phone, and approve the device:")
		u.line("  " + s.tsPending)
		QR(u.w, s.tsPending)
		u.start("waiting for the Tailscale login")
		deadline := time.Now().Add(10 * time.Minute)
		for time.Now().Before(deadline) && s.tsIP == "" {
			out, _ := s.sshAs(s.o.user, "tailscale ip -4 2>/dev/null").Output()
			if ip := strings.TrimSpace(firstLine(string(out))); ip != "" && !strings.Contains(ip, " ") {
				s.tsIP = ip
				break
			}
			time.Sleep(3 * time.Second)
		}
		if s.tsIP == "" {
			u.fail("tailscale", "login not completed within 10 minutes", "re-run `lidless setup`")
			return false
		}
		u.ok("tailscale", s.tsIP)
	}
	if s.tsIP == "" {
		u.fail("tailscale", "not running on the board", "re-run `lidless setup`; see docs/TROUBLESHOOTING.md")
		return false
	}
	_, _ = s.rootRun("tailscale set --operator=lidless")
	out, err := s.sshAs(s.o.user, "tailscale status --json 2>/dev/null").Output()
	st, perr := parseTSStatus(out)
	if err != nil || perr != nil {
		u.fail("https", "could not read tailscale status", "on the board: tailscale status")
		return true
	}
	s.tsDNS = st.dnsName()
	for problem, fix := st.httpsProblem(); problem != ""; problem, fix = st.httpsProblem() {
		if !s.interactive() || s.o.yes {
			u.fail("https", problem+" (phone notifications need https)", fix)
			s.tsDNS = ""
			return true
		}
		u.line(u.paint("33", "! https: "+problem+" (phone notifications need https)"))
		u.line("    fix: " + fix)
		a, _ := s.prompt("  press Enter once it's on (s to skip): ")
		if strings.ToLower(a) == "s" {
			u.skip("https", "the phone page works over http, without notifications; `lidless doctor` will remind you")
			s.tsDNS = ""
			return true
		}
		out, _ = s.sshAs(s.o.user, "tailscale status --json 2>/dev/null").Output()
		if st, perr = parseTSStatus(out); perr != nil {
			return true
		}
		s.tsDNS = st.dnsName()
	}
	if s.tsDNS != "" {
		_, _ = s.rootRun("systemctl restart lidless") // fetch the certificate now, not at the next hourly retry
		u.ok("https", "https://"+s.tsDNS)
	}
	return true
}

// ---- step: save the laptop config ----

func (s *state) stepSave() bool {
	u := s.ui
	// Prefer the tailnet address when this laptop can use it: it works off-LAN too.
	host := s.lanHost
	if s.tsIP != "" {
		if remote.SSH(s.o.user, s.tsIP, false, "true").Run() == nil {
			host = s.tsIP
		} else if s.adbAdmin || host == "" {
			u.fail("laptop → board", "this computer can't reach the board over this Wi-Fi",
				"install Tailscale here and sign in with the same account (https://tailscale.com/download), then re-run `lidless setup`")
			return false
		} else {
			u.info("tip: install Tailscale on this computer (same account) to reach the board from anywhere, then re-run setup")
		}
	}
	s.host, s.adbAdmin = host, false
	s.webURL = ""
	if s.tsDNS != "" {
		s.webURL = "https://" + s.tsDNS
	} else if s.tsIP != "" {
		s.webURL = "http://" + s.tsIP
	}
	cfg := &remote.Config{Host: host, User: "lidless", AdminUser: s.o.user, NtfyTopic: s.topic, WebURL: s.webURL}
	if err := cfg.Save(); err != nil {
		u.fail("save config", err.Error(), "")
		return false
	}
	u.ok("save config", filepath.Join(remote.Dir(), "config.json")+", board at "+host)
	return true
}

func (s *state) cfg() *remote.Config {
	c, err := remote.Load()
	if err != nil {
		return &remote.Config{Host: s.host, User: "lidless", AdminUser: s.o.user}
	}
	return c
}

// ---- step: daemon answers ----

func (s *state) stepDaemon() bool {
	u := s.ui
	u.start("daemon check")
	var last string
	for i := 0; i < 10; i++ {
		cmd := s.sshAs("lidless", "/usr/local/bin/lidless rpc")
		cmd.Stdin = strings.NewReader(`{"op":"status"}` + "\n")
		out, err := cmd.CombinedOutput()
		if err == nil && strings.Contains(string(out), `"ok":true`) {
			u.ok("daemon running", "")
			return true
		}
		last = strings.TrimSpace(string(out))
		if err != nil && last == "" {
			last = err.Error()
		}
		time.Sleep(time.Second)
	}
	u.fail("daemon running", firstLine(last), "ssh "+s.o.user+"@"+s.host+" journalctl -u lidless -n 30")
	return false
}

// ---- step: laptop-side extras (tools, GitHub, Claude Code) ----

func (s *state) stepLaptop() bool {
	u := s.ui
	cfg := s.cfg()
	if s.h.BoardTools != nil {
		s.h.BoardTools(cfg, u)
	}
	if s.ghToken != "" {
		u.start("github")
		login, err := s.h.GitHub(cfg, s.ghToken)
		s.ghToken = ""
		if err != nil {
			u.fail("github", err.Error(), "`lidless auth push`")
		} else {
			u.ok("github", "board pushes and opens PRs as "+login)
		}
	}
	if s.wantClaude {
		u.start("claude code on this computer")
		if err := s.h.ClaudeInstall(); err != nil {
			u.fail("claude code on this computer", err.Error(), "`lidless claude install`")
		} else {
			u.ok("claude code on this computer", "MCP server + skill added; restart Claude Code")
		}
	}
	return true
}

// ---- the final screen ----

func (s *state) finish(d time.Duration) {
	u := s.ui
	u.line("")
	if u.failed > 0 {
		u.line(u.paint("31", fmt.Sprintf("setup finished with %d problem(s) in %s; fix them and re-run `lidless setup`", u.failed, d.Round(time.Second))))
		return
	}
	u.line(u.paint("32;1", fmt.Sprintf("lidless is ready (%s)", d.Round(time.Second))))
	if s.webURL != "" {
		u.line("")
		u.line(u.paint("1", "On your phone") + " (Tailscale app installed, same account): scan this, then Share → Add to Home Screen,")
		u.line("open it from the home screen → Settings → turn on Notifications.")
		u.line("  " + s.webURL)
		QR(u.w, s.webURL)
	}
	u.line(u.paint("1", "Try it") + " (inside any git repo):")
	u.line(`  lidless "add a README section about how to run the tests"`)
	if s.wantClaude {
		u.line(`  or in Claude Code: "run this on the board: <your task>"`)
	}
	u.line("Something off later? `lidless doctor`")
	if s.topic != "" {
		u.line("Also on ntfy: https://ntfy.sh/" + s.topic)
	}
}
