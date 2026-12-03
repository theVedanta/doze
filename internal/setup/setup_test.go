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
	for _, ts := range []bool{false, true} {
		for _, tok := range []string{"", "sk-ant-oat01-abcDEF_123-xyz"} {
			for _, smoke := range []bool{false, true} {
				d := bootData{Tailscale: ts, Smoke: smoke, NtfyTopic: "q-abc1234567", PubKey: "ssh-ed25519 AAAA me@it's"}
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
				if ts != strings.Contains(s, "tailscale up") {
					t.Errorf("tailscale mismatch ts=%v", ts)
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
					t.Fatalf("bash -n failed (ts=%v tok=%q smoke=%v): %v\n%s", ts, tok, smoke, err, out)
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
