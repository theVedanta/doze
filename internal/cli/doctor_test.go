package cli

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/theVedanta/lidless/internal/proto"
	"github.com/theVedanta/lidless/internal/remote"
)

func TestHTTPSFix(t *testing.T) {
	cases := map[string]string{
		"this node does not support getting TLS certs": "https://login.tailscale.com/admin/dns (then wait a minute)",
		"HTTPS is disabled for the tailnet":            "https://login.tailscale.com/admin/dns (then wait a minute)",
		"Access denied: cert access denied":            "sudo tailscale set --operator=lidless",
		"use --operator to allow":                      "sudo tailscale set --operator=lidless",
		"MagicDNS is off":                              "enable MagicDNS",
		"timeout":                                      "sudo systemctl restart lidless",
		"":                                             "sudo systemctl restart lidless",
	}
	for in, want := range cases {
		if got := httpsFix(in); !strings.Contains(got, want) {
			t.Errorf("httpsFix(%q) = %q, want contains %q", in, got, want)
		}
	}
}

func goodStatus() *proto.Status {
	return &proto.Status{
		QVersion: "v1", ClaudeVersion: "2.0", ClaudeAuth: "oauth",
		WebURL: "https://board.ts.net", PushDevices: 1, DiskFreeGB: 20,
	}
}

func fakeProbes(st *proto.Status, sshErr error) doctorProbes {
	return doctorProbes{
		loadConfig: func() (*remote.Config, error) {
			return &remote.Config{Host: "board", User: "lidless", AdminUser: "arduino"}, nil
		},
		ssh: func(_ *remote.Config, script string) (string, error) {
			if sshErr != nil {
				return "", sshErr
			}
			if strings.HasPrefix(script, "tailscale") {
				return "100.64.0.1\n", nil
			}
			return "", nil
		},
		call: func(_ *remote.Config, req proto.Request) (*proto.Response, error) {
			if req.Op == "auth.status" {
				return &proto.Response{OK: true, Auth: &proto.AuthInfo{GHUser: "me"}}, nil
			}
			return &proto.Response{OK: true, Status: st}, nil
		},
		claudeState: func() claudeLaptop { return claudeLaptop{true, true, true, true} },
		version:     "v1",
	}
}

func TestDoctorAllPass(t *testing.T) {
	var buf bytes.Buffer
	if err := runDoctor(&buf, fakeProbes(goodStatus(), nil), false, false); err != nil {
		t.Fatalf("err = %v\n%s", err, buf.String())
	}
	if strings.Contains(buf.String(), "✗") || strings.Contains(buf.String(), "!") {
		t.Fatalf("unexpected problem:\n%s", buf.String())
	}
}

func TestDoctorUnreachable(t *testing.T) {
	var buf bytes.Buffer
	err := runDoctor(&buf, fakeProbes(goodStatus(), errors.New("exit 255")), false, false)
	if !errors.Is(err, ErrSilent) {
		t.Fatalf("err = %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "skipped") || strings.Contains(out, "✓ daemon") || !strings.Contains(out, "connect this laptop to Tailscale") {
		t.Fatalf("bad output:\n%s", out)
	}
}

func TestDoctorVersionMismatchWarnsOnly(t *testing.T) {
	st := goodStatus()
	st.QVersion = "v0"
	var buf bytes.Buffer
	if err := runDoctor(&buf, fakeProbes(st, nil), false, false); err != nil {
		t.Fatalf("err = %v\n%s", err, buf.String())
	}
	out := buf.String()
	if !strings.Contains(out, "! version") || !strings.Contains(out, "fix: lidless upgrade") || strings.Contains(out, "✗") {
		t.Fatalf("bad output:\n%s", out)
	}
}
