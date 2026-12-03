package setup

import (
	"os/exec"
	"strings"
	"testing"
)

func TestParseStep(t *testing.T) {
	cases := []struct {
		in   string
		want stepLine
		ok   bool
	}{
		{"STEP user ok created lidless (/home/arduino/lidless)", stepLine{"user", "ok", "created lidless (/home/arduino/lidless)"}, true},
		{"STEP swap skip", stepLine{"swap", "skip", ""}, true},
		{"  STEP tailscale url https://login.tailscale.com/a/abc123 \n", stepLine{"tailscale", "url", "https://login.tailscale.com/a/abc123"}, true},
		{"STEP smoke fail timeout 90s", stepLine{"smoke", "fail", "timeout 90s"}, true},
		{"random noise", stepLine{}, false},
		{"STEP", stepLine{}, false},
	}
	for _, c := range cases {
		got, ok := parseStep(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("parseStep(%q) = %+v,%v want %+v,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestExtractToken(t *testing.T) {
	out := "\x1b[32mOpen browser...\x1b[0m\nYour token: sk-ant-oat01-AbC_d-123456789012345678901234\nUse it with CLAUDE_CODE_OAUTH_TOKEN\n"
	if got := extractToken(out); got != "sk-ant-oat01-AbC_d-123456789012345678901234" {
		t.Errorf("got %q", got)
	}
	two := "sk-ant-aaaaaaaaaaaaaaaaaaaaaaaa first\nsk-ant-oat01-zzzzzzzzzzzzzzzzzzzzzzzz last\n"
	if got := extractToken(two); !strings.HasSuffix(got, "zzzzzzzzzzzzzzzzzzzzzzzz") {
		t.Errorf("want last, got %q", got)
	}
	if extractToken("nothing sk-ant-x here") != "" {
		t.Error("short match should be ignored")
	}
}

func TestParseInet(t *testing.T) {
	if got := parseInet("3: wlan0    inet 192.168.1.42/24 brd 192.168.1.255 scope global dynamic wlan0"); got != "192.168.1.42" {
		t.Errorf("got %q", got)
	}
	if parseInet("") != "" {
		t.Error("empty")
	}
}

func TestParseAdbDevices(t *testing.T) {
	d := parseAdbDevices("List of devices attached\n3530782606\tdevice\nXYZ\tunauthorized\n\n")
	if len(d) != 1 || d[0] != "3530782606" {
		t.Errorf("got %v", d)
	}
}

func TestRenderBootstrap(t *testing.T) {
	for _, ts := range []string{"", "tskey-auth-kAbc123-XYZ"} {
		for _, tok := range []string{"", "sk-ant-oat01-abcDEF_123-xyz"} {
			for _, smoke := range []bool{false, true} {
				d := bootData{TSAuthKey: ts, Smoke: smoke, NtfyTopic: "q-abc1234567", PubKey: "ssh-ed25519 AAAA me@it's"}
				if tok != "" {
					d.Token, d.TokenVar = tok, "CLAUDE_CODE_OAUTH_TOKEN"
				}
				s, err := renderBootstrap(d)
				if err != nil {
					t.Fatal(err)
				}
				if (tok != "") != strings.Contains(s, "CLAUDE_CODE_OAUTH_TOKEN="+tok) {
					t.Errorf("token presence mismatch (tok=%q)", tok)
				}
				if strings.Contains(s, "ANTHROPIC_API_KEY=") {
					t.Error("must not write ANTHROPIC_API_KEY with oauth token")
				}
				if !strings.Contains(s, "tailscale up") || (ts != "") != strings.Contains(s, "--auth-key=file:") {
					t.Errorf("tailscale mismatch ts=%q", ts)
				}
				if smoke != strings.Contains(s, "STEP smoke") && smoke != strings.Contains(s, "step smoke") {
					t.Errorf("smoke mismatch")
				}
				if strings.Contains(s, "{{") {
					t.Error("unrendered template action")
				}
				cmd := exec.Command("bash", "-n")
				cmd.Stdin = strings.NewReader(s)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("bash -n failed (ts=%q tok=%q smoke=%v): %v\n%s", ts, tok, smoke, err, out)
				}
			}
		}
	}
}

func TestRenderRejectsBadToken(t *testing.T) {
	if _, err := renderBootstrap(bootData{Token: "a b\nrm -rf /", TokenVar: "ANTHROPIC_API_KEY"}); err == nil {
		t.Error("expected error")
	}
	if _, err := renderBootstrap(bootData{Token: "abc", TokenVar: "PATH"}); err == nil {
		t.Error("expected error for bad var")
	}
}

func TestShq(t *testing.T) {
	if got := shq("it's"); got != `'it'\''s'` {
		t.Errorf("got %s", got)
	}
}

func TestRenderRejectsBadAuthKey(t *testing.T) {
	if _, err := renderBootstrap(bootData{TSAuthKey: "x\nTSKEY\nrm -rf /"}); err == nil {
		t.Error("expected error")
	}
}

func TestWifiParsers(t *testing.T) {
	if got := parseNetworksetup("Current Wi-Fi Network: Home Net\n"); got != "Home Net" {
		t.Errorf("networksetup %q", got)
	}
	if got := parseNetworksetup("You are not associated with an AirPort network.\n"); got != "" {
		t.Errorf("networksetup unassociated %q", got)
	}
	if got := parseIpconfigSummary("<dictionary> {\n  BSSID : x\n  SSID : Cafe\n}"); got != "Cafe" {
		t.Errorf("ipconfig %q", got)
	}
	if got := parseIpconfigSummary("  SSID : <redacted>\n"); got != "" {
		t.Errorf("ipconfig redacted %q", got)
	}
	sp := "Wi-Fi:\n  Interfaces:\n    en0:\n      Current Network Information:\n        Home Net:\n          PHY Mode: 802.11ax\n"
	if got := parseSystemProfiler(sp); got != "Home Net" {
		t.Errorf("system_profiler %q", got)
	}
	if got := parseHardwarePorts("Hardware Port: Ethernet\nDevice: en1\n\nHardware Port: Wi-Fi\nDevice: en0\n"); got != "en0" {
		t.Errorf("hardware ports %q", got)
	}
	if got := parsePreferred("Preferred networks on en0:\n\tHome Net\n\tCafe\n"); len(got) != 2 || got[1] != "Cafe" {
		t.Errorf("preferred %v", got)
	}
	if got := parseNmcliActive("no:Other\nyes:My\\:Net\n"); got != "My:Net" {
		t.Errorf("nmcli active %q", got)
	}
	if got := parseNmcliSaved("Wired:802-3-ethernet\nHome:802-11-wireless\n"); len(got) != 1 || got[0] != "Home" {
		t.Errorf("nmcli saved %v", got)
	}
	netsh := "    Name                   : Wi-Fi\n    SSID                   : Home Net\n    BSSID                  : aa:bb\n"
	if got := parseNetshField(netsh, "SSID"); got != "Home Net" {
		t.Errorf("netsh ssid %q", got)
	}
	if got := parseNetshProfiles("User profiles\n    All User Profile     : Home Net\n    All User Profile     : Cafe\n"); len(got) != 2 {
		t.Errorf("netsh profiles %v", got)
	}
	if got := without([]string{"a", "b", "a", ""}, "b"); len(got) != 1 || got[0] != "a" {
		t.Errorf("without %v", got)
	}
}

func TestJoinWifiScriptKeepsPasswordOffArgv(t *testing.T) {
	s := joinWifiScript("it's home")
	if !strings.Contains(s, "--ask") || !strings.Contains(s, `'it'\''s home'`) {
		t.Errorf("script %q", s)
	}
}

func TestTSStatus(t *testing.T) {
	js := `{"BackendState":"Running","CertDomains":["box.tail1234.ts.net"],"CurrentTailnet":{"MagicDNSEnabled":true},
	"Self":{"DNSName":"box.tail1234.ts.net.","TailscaleIPs":["100.64.0.7","fd7a::7"]}}`
	st, err := parseTSStatus([]byte(js))
	if err != nil || st.ipv4() != "100.64.0.7" || st.dnsName() != "box.tail1234.ts.net" {
		t.Fatalf("%+v %v", st, err)
	}
	if p, _ := st.httpsProblem(); p != "" {
		t.Errorf("unexpected problem %q", p)
	}
	st.CertDomains = nil
	if p, fix := st.httpsProblem(); !strings.Contains(p, "HTTPS certificates") || !strings.Contains(fix, tsAdminDNS) {
		t.Errorf("certs off: %q %q", p, fix)
	}
	st.CurrentTailnet.MagicDNSEnabled = false
	if p, _ := st.httpsProblem(); !strings.Contains(p, "MagicDNS") {
		t.Errorf("magicdns off: %q", p)
	}
}

func TestBoardArch(t *testing.T) {
	for in, want := range map[string]string{"aarch64\n": "arm64", "x86_64": "amd64", "armv7l": ""} {
		if got := boardArch(in); got != want {
			t.Errorf("%q: %q want %q", in, got, want)
		}
	}
}

func TestQR(t *testing.T) {
	var b strings.Builder
	if !QR(&b, "https://box.tail1234.ts.net") {
		t.Fatal("encode failed")
	}
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	if len(lines) < 12 || !strings.Contains(b.String(), "█") {
		t.Errorf("qr output too small:\n%s", b.String())
	}
}

func TestUninstallScript(t *testing.T) {
	for _, keep := range []bool{false, true} {
		s := uninstallScript(keep)
		if strings.Contains(s, "userdel") == keep {
			t.Errorf("keep=%v: userdel presence wrong", keep)
		}
		for _, want := range []string{"systemctl disable --now lidless", "/etc/sudoers.d/lidless", "rm -rf /etc/lidless", "echo removed"} {
			if !strings.Contains(s, want) {
				t.Errorf("missing %q", want)
			}
		}
		cmd := exec.Command("bash", "-n")
		cmd.Stdin = strings.NewReader(s)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("bash -n: %v %s", err, out)
		}
	}
}
