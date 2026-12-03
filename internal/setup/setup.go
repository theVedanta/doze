// Package setup implements `lidless setup`: bootstrap a board from the laptop.
package setup

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/your-org/lidless/internal/remote"
)

type opts struct {
	host, user, ntfyTopic, binary               string
	tailscale, apiKey, tokenEnv, skipSmoke, usb bool
}

type state struct {
	o          opts
	ui         *ui
	host       string
	viaUSB     bool
	pw         string
	sudoNoPass bool
	pub        string
	tokenVar   string
	token      string
	topic      string
	webURL     string
	localBin   string
	in         *bufio.Reader
	tsPending  bool
	// adbAdmin: the laptop can't reach the board over the LAN (e.g. Wi-Fi client
	// isolation), so admin commands go over USB (adb) until Tailscale is up.
	adbAdmin bool
}

var errIncomplete = errors.New("setup incomplete")

// Run is the entry point for `lidless setup`.
func Run(args []string) error {
	var o opts
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.StringVar(&o.host, "host", "", "board host (skips discovery)")
	fs.StringVar(&o.user, "user", "arduino", "admin user on the board")
	fs.BoolVar(&o.tailscale, "tailscale", false, "install tailscale and log in")
	fs.StringVar(&o.ntfyTopic, "ntfy-topic", "", "optional ntfy topic (notifications also go there)")
	fs.BoolVar(&o.apiKey, "api-key", false, "use ANTHROPIC_API_KEY from env instead of setup-token")
	fs.BoolVar(&o.tokenEnv, "token-env", false, "read CLAUDE_CODE_OAUTH_TOKEN from env")
	fs.StringVar(&o.binary, "binary", "", "linux/arm64 lidless binary to upload")
	fs.BoolVar(&o.skipSmoke, "skip-smoke", false, "skip the claude -p smoke test")
	fs.BoolVar(&o.usb, "usb", false, "force the adb (USB) bootstrap path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	s := &state{o: o, ui: newUI(), in: bufio.NewReader(os.Stdin)}
	return s.run()
}

func (s *state) run() error {
	u := s.ui
	start := time.Now()
	steps := []func() bool{s.stepBoard, s.stepKey, s.stepSudo, s.stepAuth, s.stepUpload, s.stepBootstrap, s.stepTailscaleWait, s.stepSave, s.stepRPC}
	for _, f := range steps {
		if !f() {
			u.line("")
			return errIncomplete
		}
	}
	s.summary(time.Since(start))
	if u.failed > 0 {
		return errIncomplete
	}
	return nil
}

// ---- prompts ----

func (s *state) interactive() bool { return term.IsTerminal(int(os.Stdin.Fd())) }

func (s *state) prompt(label string) (string, error) {
	s.ui.clear()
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

// ---- step 1: find board ----

func (s *state) stepBoard() bool {
	u := s.ui
	u.start("find board")
	if s.o.usb {
		return s.usbBootstrap()
	}
	if s.o.host != "" {
		s.host = s.o.host
		u.ok("find board", s.host+", from --host")
		return true
	}
	if h := discover(); h != "" {
		s.host = h
		u.ok("find board", h+", mDNS")
		return true
	}
	if len(adbDevices()) > 0 {
		return s.usbBootstrap()
	}
	u.fail("find board", "no board found via mDNS or USB", "pass --host <ip>, or connect the board by USB and re-run")
	return false
}

func (s *state) usbBootstrap() bool {
	u := s.ui
	if len(adbDevices()) == 0 {
		u.fail("find board", "no adb device", "connect the board over USB (check `adb devices`)")
		return false
	}
	s.viaUSB = true
	ip := adbWlanIP()
	if ip == "" {
		if !s.interactive() {
			u.fail("find board", "board is on USB but not on Wi-Fi",
				"run: adb shell nmcli device wifi connect \"<SSID>\" password \"<pw>\"")
			return false
		}
		u.line("  board is on USB but not on Wi-Fi; let's connect it")
		ssid, err := s.prompt("  Wi-Fi SSID: ")
		if err != nil || ssid == "" {
			u.fail("find board", "board is on USB but not on Wi-Fi", "run: adb shell nmcli device wifi connect \"<SSID>\" password \"<pw>\"")
			return false
		}
		wpw, err := s.promptSecret("  Wi-Fi password: ")
		if err != nil {
			u.fail("find board", err.Error(), "")
			return false
		}
		u.start("connect Wi-Fi")
		out, err := adbShell("nmcli device wifi connect " + shq(ssid) + " password " + shq(wpw))
		if err != nil {
			u.fail("connect Wi-Fi", out, "polkit may block nmcli for user arduino; run it manually: adb shell sudo nmcli device wifi connect \""+ssid+"\" password \"<pw>\"")
			return false
		}
		// ath10k Wi-Fi power save cuts throughput ~15x on this board (measured
		// 0.3 vs 4.6 MB/s). Disable it on the saved connection; reconnect applies it.
		if _, err := adbShell("nmcli con mod " + shq(ssid) + " 802-11-wireless.powersave 2 && nmcli con up " + shq(ssid)); err != nil {
			u.info("could not disable Wi-Fi power save (slower downloads)")
		}
		for i := 0; i < 20 && ip == ""; i++ {
			time.Sleep(time.Second)
			ip = adbWlanIP()
		}
		if ip == "" {
			u.fail("connect Wi-Fi", "connected but no IPv4 address on wlan0", "check `adb shell nmcli dev status`")
			return false
		}
		u.ok("connect Wi-Fi", ssid)
	}
	u.start("enable ssh over adb")
	// Fresh UNO Q images ship without SSH host keys, so sshd exits with
	// "no hostkeys available". dpkg-reconfigure (NOPASSWD on this board) generates them.
	if out, _ := adbShell("ls /etc/ssh/ssh_host_ed25519_key 2>/dev/null"); strings.TrimSpace(out) == "" {
		if out, err := adbShell("sudo -n /usr/sbin/dpkg-reconfigure openssh-server"); err != nil {
			u.fail("enable ssh over adb", "generate host keys: "+out, "run on the board: sudo dpkg-reconfigure openssh-server")
			return false
		}
	}
	for _, c := range []string{"enable ssh", "start ssh", "enable avahi-daemon", "start avahi-daemon"} {
		if out, err := adbShell("sudo -n systemctl " + c); err != nil {
			u.fail("enable ssh over adb", "systemctl "+c+": "+out, "run on the board: sudo systemctl "+c)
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
	s.host = host
	u.ok("find board", host+", USB bootstrap, wlan0 "+ip)
	return true
}

// ---- step 2: ssh key ----

func (s *state) sshAs(user string, cmd string) *exec.Cmd {
	if s.adbAdmin && user == s.o.user {
		return exec.Command("adb", "shell", cmd)
	}
	return remote.SSH(user, s.host, false, cmd)
}

func (s *state) keyWorks() bool {
	return s.sshAs(s.o.user, "true").Run() == nil
}

func (s *state) stepKey() bool {
	u := s.ui
	u.start("ssh key")
	pub, err := pubKey()
	if err != nil {
		u.fail("ssh key", err.Error(), "create one with ssh-keygen -t ed25519")
		return false
	}
	s.pub = pub
	if s.viaUSB {
		cmd := fmt.Sprintf("mkdir -p ~/.ssh && chmod 700 ~/.ssh && touch ~/.ssh/authorized_keys && { grep -qxF %s ~/.ssh/authorized_keys || echo %s >> ~/.ssh/authorized_keys; } && chmod 600 ~/.ssh/authorized_keys", shq(pub), shq(pub))
		if out, err := adbShell(cmd); err != nil {
			u.fail("ssh key", "adb push failed: "+out, "")
			return false
		}
	}
	// ssh may take a moment to start listening
	for i := 0; i < 6; i++ {
		if s.keyWorks() {
			u.ok("ssh key", s.o.user+"@"+s.host)
			return true
		}
		if !s.viaUSB {
			break
		}
		time.Sleep(time.Second)
	}
	if s.viaUSB {
		// Key is installed (via adb) but ssh can't reach the board: the network
		// isolates clients. Keep going over USB; Tailscale provides the path later.
		s.adbAdmin = true
		if s.o.tailscale {
			u.ok("ssh key", "installed; LAN blocks laptop→board, continuing over USB until Tailscale is up")
		} else {
			u.ok("ssh key", "installed; LAN blocks laptop→board — re-run with --tailscale for remote access")
		}
		return true
	}
	for attempt := 0; attempt < 3; attempt++ {
		pw, err := s.promptSecret(fmt.Sprintf("  %s@%s password: ", s.o.user, s.host))
		if err != nil {
			u.fail("ssh key", err.Error(), "run setup from a terminal, or install your key manually: ssh-copy-id "+s.o.user+"@"+s.host)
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
			return true
		}
	}
	u.fail("ssh key", "could not log in", "check the password and that ssh is reachable: ssh "+s.o.user+"@"+s.host)
	return false
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		return strings.TrimSpace(s[i+1:])
	}
	return s
}

// ---- step 3: sudo ----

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
			pw, err := s.promptSecret(fmt.Sprintf("  sudo password for %s: ", s.o.user))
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
	u.fail("admin access", "sudo password rejected", "the admin user needs sudo; check with: ssh "+s.o.user+"@"+s.host+" sudo -v")
	return false
}

// ---- step 4: auth ----

func (s *state) stepAuth() bool {
	u := s.ui
	u.start("claude credentials")
	switch {
	case s.o.apiKey:
		k := os.Getenv("ANTHROPIC_API_KEY")
		if k == "" {
			u.fail("claude credentials", "ANTHROPIC_API_KEY is not set", "export ANTHROPIC_API_KEY=... and re-run")
			return false
		}
		s.tokenVar, s.token = "ANTHROPIC_API_KEY", k
		u.ok("claude credentials", "ANTHROPIC_API_KEY from env")
		return true
	case s.o.tokenEnv:
		k := os.Getenv("CLAUDE_CODE_OAUTH_TOKEN")
		if k == "" {
			u.fail("claude credentials", "CLAUDE_CODE_OAUTH_TOKEN is not set", "run `claude setup-token` and export the token")
			return false
		}
		s.tokenVar, s.token = "CLAUDE_CODE_OAUTH_TOKEN", k
		u.ok("claude credentials", "CLAUDE_CODE_OAUTH_TOKEN from env")
		return true
	}
	if _, err := s.rootRun(`grep -qE '^(CLAUDE_CODE_OAUTH_TOKEN|ANTHROPIC_API_KEY)=' /etc/lidless/env`); err == nil {
		u.skip("claude credentials", "already in /etc/lidless/env")
		return true
	}
	if _, err := exec.LookPath("claude"); err != nil {
		u.fail("claude credentials", "`claude` is not installed on this machine",
			"install Claude Code, or re-run with --api-key / --token-env")
		return false
	}
	u.line("  running `claude setup-token` (follow the browser prompt)")
	cmd := exec.Command("claude", "setup-token")
	var buf bytes.Buffer
	cmd.Stdin = os.Stdin
	cmd.Stderr = os.Stderr
	cmd.Stdout = io.MultiWriter(os.Stdout, &buf)
	if err := cmd.Run(); err != nil {
		u.fail("claude credentials", "claude setup-token failed: "+err.Error(), "re-run, or use --api-key")
		return false
	}
	tok := extractToken(buf.String())
	if tok == "" {
		var err error
		tok, err = s.promptSecret("  could not find the token in the output; paste it here: ")
		tok = strings.TrimSpace(tok)
		if err != nil || !tokenRE.MatchString(tok) {
			u.fail("claude credentials", "no token captured", "re-run, or use --token-env")
			return false
		}
	}
	s.tokenVar, s.token = "CLAUDE_CODE_OAUTH_TOKEN", tok
	u.ok("claude credentials", "OAuth token captured")
	return true
}

// ---- step 5: upload ----

func (s *state) resolveBinary() (string, error) { return FindLinuxBinary(s.o.binary) }

// FindLinuxBinary locates the linux/arm64 lidless binary to ship to the board.
// explicit (if non-empty) wins; otherwise it looks next to the running binary and in ./dist.
func FindLinuxBinary(explicit string) (string, error) {
	if explicit != "" {
		if _, err := os.Stat(explicit); err != nil {
			return "", err
		}
		return explicit, nil
	}
	var cands []string
	if exe, err := os.Executable(); err == nil {
		cands = append(cands, filepath.Join(filepath.Dir(exe), "lidless-linux-arm64"))
	}
	cands = append(cands, filepath.Join("dist", "lidless-linux-arm64"))
	for _, c := range cands {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	if runtime.GOOS == "linux" && runtime.GOARCH == "arm64" {
		return os.Executable()
	}
	return "", errors.New("no linux/arm64 lidless binary found")
}

// FileSHA returns the hex sha256 of a file.
func FileSHA(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *state) stepUpload() bool {
	u := s.ui
	u.start("upload lidless binary")
	bin, err := s.resolveBinary()
	if err != nil {
		u.fail("upload lidless binary", err.Error(), "run `make dist`, or pass --binary dist/lidless-linux-arm64")
		return false
	}
	sum, err := FileSHA(bin)
	if err != nil {
		u.fail("upload lidless binary", err.Error(), "")
		return false
	}
	out, _ := s.sshAs(s.o.user, "sha256sum /usr/local/bin/lidless 2>/dev/null").Output()
	if f := strings.Fields(string(out)); len(f) > 0 && f[0] == sum {
		u.skip("upload lidless binary", "board already has this build")
		return true
	}
	args := append(remote.SSHOpts(), bin, s.o.user+"@"+s.host+":/tmp/lidless-upload")
	up := exec.Command("scp", args...)
	if s.adbAdmin {
		up = exec.Command("adb", "push", bin, "/tmp/lidless-upload")
	}
	if out, err := up.CombinedOutput(); err != nil {
		u.fail("upload lidless binary", firstLine(string(out)), "check disk space on the board (/tmp) and ssh access")
		return false
	}
	u.ok("upload lidless binary", fmt.Sprintf("%s, %.1f MB", filepath.Base(bin), float64(fileSize(bin))/1e6))
	return true
}

func fileSize(p string) int64 {
	st, err := os.Stat(p)
	if err != nil {
		return 0
	}
	return st.Size()
}

// ---- step 6: bootstrap ----

const bootWrapper = `umask 077; f=$(mktemp /tmp/lidless-boot.XXXXXX); cat >"$f"; bash "$f" </dev/null; rc=$?; rm -f "$f"; exit $rc`

func (s *state) stepBootstrap() bool {
	u := s.ui
	// ntfy topic (optional; phone notifications are Web Push): flag > existing laptop config
	s.topic = s.o.ntfyTopic
	if s.topic == "" {
		if c, err := remote.Load(); err == nil && c.NtfyTopic != "" {
			s.topic = c.NtfyTopic
		}
	}
	script, err := renderBootstrap(bootData{
		Tailscale: s.o.tailscale, Smoke: !s.o.skipSmoke, NtfyTopic: s.topic,
		TokenVar: s.tokenVar, Token: s.token, PubKey: s.pub,
	})
	if err != nil {
		u.fail("bootstrap", err.Error(), "")
		return false
	}
	var cmd *exec.Cmd
	var stdin string
	if s.sudoNoPass {
		cmd = s.sshAs(s.o.user, "sudo -n bash -c "+shq(bootWrapper))
		stdin = script
	} else {
		cmd = s.sshAs(s.o.user, `sudo -S -p "" bash -c `+shq(bootWrapper))
		stdin = s.pw + "\n" + script
	}
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		u.fail("bootstrap", err.Error(), "")
		return false
	}
	u.start("configuring board")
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
			continue
		}
		if st.Name == "done" {
			sawDone = true
			continue
		}
		if s.handleStep(st) {
			fatal = true
		}
		u.start("configuring board")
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
		u.fail("bootstrap", firstLine(msg), "re-run `lidless setup` (it is idempotent)")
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
			s.useTailscaleIP(st.Detail)
		}
		u.ok(label, st.Detail)
	case "skip":
		u.skip(label, st.Detail)
	case "url":
		u.ok(label, "login needed")
		u.info("authorize this device: " + st.Detail)
		s.tsPending = true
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
	u.fail("claude -p smoke test", detail, "check credentials and internet on the board; see docs/TROUBLESHOOTING.md")
}

// ---- step 7: tailscale wait ----

func (s *state) stepTailscaleWait() bool {
	if !s.tsPending {
		return true
	}
	u := s.ui
	u.start("waiting for tailscale login")
	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		out, _ := s.sshAs(s.o.user, "tailscale ip -4 2>/dev/null").Output()
		if ip := strings.TrimSpace(firstLine(string(out))); ip != "" && !strings.Contains(ip, " ") {
			s.useTailscaleIP(ip)
			u.ok("tailscale", ip)
			return true
		}
		time.Sleep(3 * time.Second)
	}
	u.fail("tailscale", "login not completed within 5 minutes", "re-run `lidless setup --tailscale`")
	return true // non-fatal
}

// useTailscaleIP records the board's tailnet address. With --tailscale the CLI
// talks to the board over it, so it works off-LAN and on client-isolated Wi-Fi.
func (s *state) useTailscaleIP(ip string) {
	ip = strings.TrimSpace(ip)
	if ip == "" || strings.Contains(ip, " ") {
		return
	}
	s.webURL = "http://" + ip
	s.host = ip
	s.adbAdmin = false
}

// ---- step 8: save config ----

func (s *state) stepSave() bool {
	u := s.ui
	cfg := &remote.Config{Host: s.host, User: "lidless", AdminUser: s.o.user, NtfyTopic: s.topic, WebURL: s.webURL}
	if err := cfg.Save(); err != nil {
		u.fail("save config", err.Error(), "")
		return false
	}
	u.ok("save config", filepath.Join(remote.Dir(), "config.json"))
	return true
}

// ---- step 9: rpc ----

func (s *state) stepRPC() bool {
	u := s.ui
	u.start("daemon check")
	var last string
	for i := 0; i < 8; i++ {
		cmd := s.sshAs("lidless", "/usr/local/bin/lidless rpc")
		cmd.Stdin = strings.NewReader(`{"op":"status"}` + "\n")
		out, err := cmd.CombinedOutput()
		if err == nil && strings.Contains(string(out), `"ok":true`) {
			u.ok("daemon running", "ssh q@"+s.host+" lidless rpc")
			return true
		}
		last = strings.TrimSpace(string(out))
		if err != nil && last == "" {
			last = err.Error()
		}
		time.Sleep(time.Second)
	}
	u.fail("daemon running", firstLine(last), "ssh q@"+s.host+" and check `systemctl status lidless`")
	return true
}

func (s *state) summary(d time.Duration) {
	u := s.ui
	u.line("")
	if u.failed == 0 {
		u.line(u.paint("32", fmt.Sprintf("lidless is ready (%s)", d.Round(time.Second))))
	} else {
		u.line(u.paint("31", fmt.Sprintf("setup finished with %d problem(s)", u.failed)))
	}
	u.line("")
	u.line("next:")
	u.line(`  lidless -p demo "add a README"`)
	if s.webURL != "" {
		u.line("  web UI (over Tailscale): " + s.webURL + " (redirects to https://<board>.<tailnet>.ts.net when HTTPS certificates are on)")
	}
	u.line("  phone alerts: open the https page in Safari, Add to Home Screen, then tap Notifications in the app")
	if s.topic != "" {
		u.line("  also on ntfy: https://ntfy.sh/" + s.topic)
	}
}
