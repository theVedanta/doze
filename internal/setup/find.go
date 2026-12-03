package setup

import (
	"context"
	"net"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/grandcat/zeroconf"
)

// discover looks for the board via mDNS (2.5s). Returns "" if nothing found.
func discover() string {
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	found := make(chan string, 8)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for _, h := range []string{"uno-q.local", "raspberrypi.local"} {
			if addrs, err := net.DefaultResolver.LookupHost(ctx, h); err == nil && len(addrs) > 0 {
				found <- h
			}
		}
	}()

	if res, err := zeroconf.NewResolver(nil); err == nil {
		for _, svc := range []string{"_ssh._tcp", "_arduino._tcp"} {
			entries := make(chan *zeroconf.ServiceEntry, 16)
			if err := res.Browse(ctx, svc, "local.", entries); err != nil {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				for e := range entries {
					if h := entryHost(e); h != "" {
						found <- h
					}
				}
			}()
		}
	}
	go func() { wg.Wait(); close(found) }()

	select {
	case h, ok := <-found:
		if ok {
			return h
		}
	case <-ctx.Done():
	}
	return ""
}

func entryHost(e *zeroconf.ServiceEntry) string {
	id := strings.ToLower(e.Instance + " " + e.HostName)
	if !strings.Contains(id, "arduino") && !strings.Contains(id, "uno-q") && !strings.Contains(id, "unoq") && !strings.Contains(id, "raspberrypi") {
		return ""
	}
	if h := strings.TrimSuffix(e.HostName, "."); strings.HasSuffix(h, ".local") {
		return h
	}
	if len(e.AddrIPv4) > 0 {
		return e.AddrIPv4[0].String()
	}
	return ""
}

// --- adb --------------------------------------------------------------

func adbDevices() []string {
	if adbBin() == "" {
		return nil
	}
	out, err := exec.Command(adbBin(), "devices").Output()
	if err != nil {
		return nil
	}
	return parseAdbDevices(string(out))
}

func parseAdbDevices(out string) []string {
	var devs []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) == 2 && f[1] == "device" {
			devs = append(devs, f[0])
		}
	}
	return devs
}

func adbShell(cmd string) (string, error) {
	out, err := exec.Command(adbBin(), "shell", cmd).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

var inetRE = regexp.MustCompile(`inet (\d+\.\d+\.\d+\.\d+)/`)

func parseInet(out string) string {
	if m := inetRE.FindStringSubmatch(out); m != nil {
		return m[1]
	}
	return ""
}

func adbWlanIP() string {
	out, _ := adbShell("ip -4 -o addr show wlan0")
	return parseInet(out)
}

// resolves reports whether name resolves within d.
func resolves(name string, d time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	a, err := net.DefaultResolver.LookupHost(ctx, name)
	return err == nil && len(a) > 0
}
