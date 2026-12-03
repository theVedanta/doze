package setup

import (
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// Wi-Fi from the laptop: read the network the laptop is on (and its saved password) and
// hand both to the board, so nobody types a password. The password only ever travels in
// memory and on the board's stdin; it is never printed, logged or put in argv.

// laptopWifi returns the laptop's current SSID ("" if unknown) and its other saved networks.
func laptopWifi() (current string, saved []string) {
	switch runtime.GOOS {
	case "darwin":
		dev := macWifiDevice()
		if out, err := run("networksetup", "-getairportnetwork", dev); err == nil {
			current = parseNetworksetup(out)
		}
		if current == "" {
			if out, err := run("ipconfig", "getsummary", dev); err == nil {
				current = parseIpconfigSummary(out)
			}
		}
		if current == "" { // macOS 14+ hides the SSID from the two above without Location access
			if out, err := run("system_profiler", "SPAirPortDataType"); err == nil {
				current = parseSystemProfiler(out)
			}
		}
		if out, err := run("networksetup", "-listpreferredwirelessnetworks", dev); err == nil {
			saved = parsePreferred(out)
		}
	case "linux":
		if out, err := run("nmcli", "-t", "-f", "ACTIVE,SSID", "device", "wifi"); err == nil {
			current = parseNmcliActive(out)
		}
		if out, err := run("nmcli", "-t", "-f", "NAME,TYPE", "connection", "show"); err == nil {
			saved = parseNmcliSaved(out)
		}
	case "windows":
		if out, err := run("netsh", "wlan", "show", "interfaces"); err == nil {
			current = parseNetshField(out, "SSID")
		}
		if out, err := run("netsh", "wlan", "show", "profiles"); err == nil {
			saved = parseNetshProfiles(out)
		}
	}
	return current, without(saved, current)
}

// wifiPasswordNote says what reading the saved password will look like, or "" if there is
// no way to read it on this OS.
func wifiPasswordNote() string {
	switch runtime.GOOS {
	case "darwin":
		return "macOS will ask once for your login password: that lets lidless read this network's saved password from Keychain"
	case "linux":
		return "reading the saved password from NetworkManager (may ask for your password)"
	case "windows":
		return "reading the saved password from Windows"
	}
	return ""
}

// laptopWifiPassword reads the saved password for ssid. On macOS this shows one Keychain prompt.
func laptopWifiPassword(ssid string) (string, error) {
	var out string
	var err error
	switch runtime.GOOS {
	case "darwin":
		out, err = run("security", "find-generic-password", "-D", "AirPort network password", "-wa", ssid)
		if err != nil {
			out, err = run("security", "find-generic-password", "-wa", ssid)
		}
		out = strings.TrimRight(out, "\r\n")
	case "linux":
		out, err = run("nmcli", "-s", "-g", "802-11-wireless-security.psk", "connection", "show", ssid)
		out = strings.TrimRight(out, "\r\n")
	case "windows":
		out, err = run("netsh", "wlan", "show", "profile", "name="+ssid, "key=clear")
		out = parseNetshField(out, "Key Content")
	default:
		return "", errors.New("unsupported OS")
	}
	if err != nil || out == "" {
		return "", errors.New("no saved password found")
	}
	return out, nil
}

func run(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).Output()
	return string(out), err
}

func macWifiDevice() string {
	out, err := run("networksetup", "-listallhardwareports")
	if err == nil {
		if d := parseHardwarePorts(out); d != "" {
			return d
		}
	}
	return "en0"
}

// parseHardwarePorts finds the Wi-Fi device in `networksetup -listallhardwareports`.
func parseHardwarePorts(out string) string {
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "Hardware Port: ") && (strings.Contains(l, "Wi-Fi") || strings.Contains(l, "AirPort")) && i+1 < len(lines) {
			if d, ok := strings.CutPrefix(strings.TrimSpace(lines[i+1]), "Device: "); ok {
				return d
			}
		}
	}
	return ""
}

func parseNetworksetup(out string) string {
	if s, ok := strings.CutPrefix(strings.TrimSpace(out), "Current Wi-Fi Network: "); ok {
		return s
	}
	return ""
}

var summarySSIDRe = regexp.MustCompile(`(?m)^\s+SSID : (.+)$`)

func parseIpconfigSummary(out string) string {
	if m := summarySSIDRe.FindStringSubmatch(out); m != nil && m[1] != "<redacted>" {
		return strings.TrimSpace(m[1])
	}
	return ""
}

// parseSystemProfiler takes the network name under "Current Network Information:".
func parseSystemProfiler(out string) string {
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		if strings.TrimSpace(l) == "Current Network Information:" && i+1 < len(lines) {
			s := strings.TrimSuffix(strings.TrimSpace(lines[i+1]), ":")
			if s != "" && s != "<redacted>" {
				return s
			}
		}
	}
	return ""
}

func parsePreferred(out string) []string {
	var r []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "\t") || strings.HasPrefix(l, " ") {
			if s := strings.TrimSpace(l); s != "" {
				r = append(r, s)
			}
		}
	}
	return r
}

// nmcli -t escapes ':' in values as '\:'.
func nmcliFields(l string) []string {
	var f []string
	var b strings.Builder
	for i := 0; i < len(l); i++ {
		switch {
		case l[i] == '\\' && i+1 < len(l):
			i++
			b.WriteByte(l[i])
		case l[i] == ':':
			f = append(f, b.String())
			b.Reset()
		default:
			b.WriteByte(l[i])
		}
	}
	return append(f, b.String())
}

func parseNmcliActive(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if f := nmcliFields(l); len(f) == 2 && f[0] == "yes" && f[1] != "" {
			return f[1]
		}
	}
	return ""
}

func parseNmcliSaved(out string) []string {
	var r []string
	for _, l := range strings.Split(out, "\n") {
		if f := nmcliFields(l); len(f) == 2 && f[1] == "802-11-wireless" && f[0] != "" {
			r = append(r, f[0])
		}
	}
	return r
}

// parseNetshField returns the value of "  <name>   : value" (first match).
func parseNetshField(out, name string) string {
	for _, l := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(l, ":")
		if ok && strings.TrimSpace(k) == name {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parseNetshProfiles(out string) []string {
	var r []string
	for _, l := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(l, ":"); ok && strings.Contains(k, "All User Profile") {
			if s := strings.TrimSpace(v); s != "" {
				r = append(r, s)
			}
		}
	}
	return r
}

func without(list []string, s string) []string {
	var r []string
	seen := map[string]bool{s: true, "": true}
	for _, x := range list {
		if !seen[x] {
			seen[x] = true
			r = append(r, x)
		}
	}
	return r
}

// joinWifiScript runs on the board (as the admin user, over adb). The SSID is a quoted
// argument; the password arrives on stdin and nmcli --ask reads it from there.
func joinWifiScript(ssid string) string {
	return "nmcli --wait 45 --ask device wifi connect " + shq(ssid) + " >/dev/null"
}

// chooseWifi asks which network the board should join and returns its SSID and password.
func (s *state) chooseWifi() (ssid, pw string, err error) {
	u := s.ui
	cur, saved := laptopWifi()
	if s.o.wifi != "" {
		cur = s.o.wifi
	}
	if cur != "" {
		u.info(fmt.Sprintf("the board isn't on Wi-Fi yet; it can join the network this computer uses: %q", cur))
		if note := wifiPasswordNote(); note != "" {
			u.info(note)
		}
		a, err := s.prompt("  use " + cur + "? [Y/n/o = other network] ")
		if err != nil {
			return "", "", err
		}
		switch strings.ToLower(a) {
		case "", "y", "yes":
			ssid = cur
		case "n", "no":
			return "", "", errors.New("skipped")
		}
	}
	if ssid == "" {
		for i, n := range saved {
			u.info(fmt.Sprintf("%d) %s", i+1, n))
		}
		a, err := s.prompt("  network (number or name): ")
		if err != nil || a == "" {
			return "", "", errors.New("no network chosen")
		}
		ssid = a
		var i int
		if _, e := fmt.Sscanf(a, "%d", &i); e == nil && i >= 1 && i <= len(saved) {
			ssid = saved[i-1]
		}
	}
	pw, err = laptopWifiPassword(ssid)
	if err != nil {
		pw, err = s.promptSecret("  password for " + ssid + " (empty for an open network): ")
	}
	return ssid, pw, err
}

// boardJoinWifi joins the board to ssid over adb and waits for an IPv4 address.
func boardJoinWifi(ssid, pw string) (string, error) {
	cmd := exec.Command(adbBin(), "shell", joinWifiScript(ssid))
	cmd.Stdin = strings.NewReader(pw + "\n")
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := firstLine(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("nmcli: %s", msg)
	}
	for i := 0; i < 30; i++ {
		if ip := adbWlanIP(); ip != "" {
			return ip, nil
		}
		time.Sleep(time.Second)
	}
	return "", errors.New("joined, but no IPv4 address after 30s")
}
