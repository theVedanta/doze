package setup

import (
	"encoding/json"
	"strings"
)

// tsStatus is the part of `tailscale status --json` setup cares about.
type tsStatus struct {
	BackendState   string
	CertDomains    []string
	CurrentTailnet *struct {
		MagicDNSEnabled bool
	}
	Self *struct {
		DNSName      string
		TailscaleIPs []string
	}
}

const tsAdminDNS = "https://login.tailscale.com/admin/dns"

func parseTSStatus(b []byte) (tsStatus, error) {
	var s tsStatus
	err := json.Unmarshal(b, &s)
	return s, err
}

// ipv4 is the node's first tailnet IPv4, or "".
func (s tsStatus) ipv4() string {
	if s.Self == nil {
		return ""
	}
	for _, ip := range s.Self.TailscaleIPs {
		if strings.Count(ip, ".") == 3 {
			return ip
		}
	}
	return ""
}

func (s tsStatus) dnsName() string {
	if s.Self == nil {
		return ""
	}
	return strings.TrimSuffix(s.Self.DNSName, ".")
}

// httpsProblem says what keeps the phone page off https (and so off Web Push), with the
// fix, or "" when certificates can be issued.
func (s tsStatus) httpsProblem() (problem, fix string) {
	if s.CurrentTailnet != nil && !s.CurrentTailnet.MagicDNSEnabled {
		return "MagicDNS is off for your tailnet", "turn on MagicDNS and HTTPS Certificates: " + tsAdminDNS
	}
	if len(s.CertDomains) == 0 {
		return "HTTPS certificates are off for your tailnet", "turn on HTTPS Certificates (one click, bottom of the page): " + tsAdminDNS
	}
	return "", ""
}
