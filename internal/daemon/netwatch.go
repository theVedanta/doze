package daemon

import (
	"context"
	"fmt"
	"log"
	"os/exec"
	"strings"
	"time"
)

// netwatch keeps the board on Wi-Fi without anyone at a keyboard. NetworkManager gives up
// on a profile after a few failed joins (e.g. the AP denies association right after a cold
// boot on wall power), which leaves a headless board unreachable until someone plugs it in.
// The profile is set to retry forever in setup; this loop is the second layer: when the board
// has been offline for a while it rescans and re-activates Wi-Fi, then bounces the radio.

const (
	netCheckEvery = 30 * time.Second
	netGrace      = 60 * time.Second // offline this long before acting
	netActEvery   = 60 * time.Second // min gap between actions
)

// netAction picks the next recovery step. attempts counts actions taken during this outage.
func netAction(offlineFor, sinceLastAct time.Duration, attempts int) string {
	if offlineFor < netGrace || (attempts > 0 && sinceLastAct < netActEvery) {
		return ""
	}
	if attempts%4 == 3 {
		return "radio" // every 4th try: power-cycle the Wi-Fi radio
	}
	return "reconnect"
}

func nmcli(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nmcli", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// netOnline reports NetworkManager's global state; only full connectivity counts.
func netOnline(ctx context.Context) bool {
	s, err := nmcli(ctx, "-t", "-f", "STATE", "general")
	return err == nil && s == "connected"
}

// wifiProfiles lists saved Wi-Fi connections (autoconnect ones), in NM's order.
func wifiProfiles(ctx context.Context) []string {
	out, err := nmcli(ctx, "-t", "-f", "NAME,TYPE,AUTOCONNECT", "connection", "show")
	if err != nil {
		return nil
	}
	var names []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Split(l, ":")
		if len(f) == 3 && f[1] == "802-11-wireless" && f[2] == "yes" {
			names = append(names, f[0])
		}
	}
	return names
}

func (d *Daemon) netRecover(ctx context.Context, action string) {
	switch action {
	case "radio":
		_, _ = nmcli(ctx, "radio", "wifi", "off")
		time.Sleep(3 * time.Second)
		out, err := nmcli(ctx, "radio", "wifi", "on")
		log.Printf("netwatch: wifi radio cycled: %v %s", err, out)
	case "reconnect":
		_, _ = nmcli(ctx, "device", "wifi", "rescan")
		time.Sleep(5 * time.Second)
		for _, p := range wifiProfiles(ctx) {
			out, err := nmcli(ctx, "connection", "up", "id", p)
			log.Printf("netwatch: connection up %q: err=%v %s", p, err, out)
			if err == nil {
				return
			}
		}
	}
}

func (d *Daemon) netwatchLoop(ctx context.Context) {
	if _, err := exec.LookPath("nmcli"); err != nil {
		return // not a NetworkManager host (tests, dev machines)
	}
	var offlineSince, lastAct time.Time
	attempts := 0
	t := time.NewTicker(netCheckEvery)
	defer t.Stop()
	for {
		now := time.Now()
		if netOnline(ctx) {
			if !offlineSince.IsZero() {
				down := now.Sub(offlineSince).Round(time.Second)
				log.Printf("netwatch: back online after %s (%d recovery attempts)", down, attempts)
				if down > 2*time.Minute {
					d.notifyText("lidless: board back online", fmt.Sprintf("Wi-Fi was down for %s; recovered after %d attempts.", down, attempts), "")
				}
			}
			offlineSince, attempts = time.Time{}, 0
		} else {
			if offlineSince.IsZero() {
				offlineSince = now
				log.Printf("netwatch: offline")
			}
			if a := netAction(now.Sub(offlineSince), now.Sub(lastAct), attempts); a != "" {
				d.netRecover(ctx, a)
				lastAct, attempts = time.Now(), attempts+1
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
