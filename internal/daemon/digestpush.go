package daemon

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

const digestWindow = 3 * time.Hour // a missed morning push is still sent this long after

// parseHHMM parses "08:30" (also "8:30").
func parseHHMM(s string) (h, m int, ok bool) {
	if _, err := fmt.Sscanf(strings.TrimSpace(s), "%d:%d", &h, &m); err != nil {
		return 0, 0, false
	}
	return h, m, h >= 0 && h < 24 && m >= 0 && m < 60
}

// digestDue says whether the morning digest should be sent at now: digest_time has
// passed today in loc (but not by more than digestWindow) and today's was not sent yet.
// lastSent is the local date ("2006-01-02") of the previous push. day is today's date key.
func digestDue(now time.Time, hhmm string, loc *time.Location, lastSent string) (due bool, day string) {
	h, m, ok := parseHHMM(hhmm)
	if !ok {
		return false, ""
	}
	ln := now.In(loc)
	day = ln.Format("2006-01-02")
	sched := time.Date(ln.Year(), ln.Month(), ln.Day(), h, m, 0, 0, loc)
	if ln.Before(sched) || ln.Sub(sched) >= digestWindow || lastSent == day {
		return false, day
	}
	return true, day
}

// nextDigestAt is the next scheduled digest time strictly after now.
func nextDigestAt(now time.Time, hhmm string, loc *time.Location) (time.Time, bool) {
	h, m, ok := parseHHMM(hhmm)
	if !ok {
		return time.Time{}, false
	}
	ln := now.In(loc)
	t := time.Date(ln.Year(), ln.Month(), ln.Day(), h, m, 0, 0, loc)
	if !t.After(ln) {
		t = time.Date(ln.Year(), ln.Month(), ln.Day()+1, h, m, 0, 0, loc)
	}
	return t, true
}

// digestMessage builds the morning push for the last 24h, ok=false when nothing changed.
func digestMessage(dg proto.Digest, web string) (ntfyMsg, bool) {
	if len(dg.Lines) == 0 {
		return ntfyMsg{}, false
	}
	const maxLines = 12
	lines := dg.Lines
	more := 0
	if len(lines) > maxLines {
		more = len(lines) - maxLines
		lines = lines[:maxLines]
	}
	body := strings.Join(lines, "\n")
	if more > 0 {
		body += fmt.Sprintf("\n+%d more", more)
	}
	title := fmt.Sprintf("lidless morning digest · %d task", len(dg.Lines))
	if len(dg.Lines) != 1 {
		title += "s"
	}
	return ntfyMsg{Title: title, Body: body, Tags: "sunrise", Click: web, Group: "q-digest"}, true
}

// digestLoop sends the morning digest at config digest_time. It polls every 30s (the
// board clock can jump, and config is reloaded by `lidless config push`).
func (d *Daemon) digestLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
		c := d.config()
		if c.DigestTime == "" || !d.notifyEnabled() {
			continue
		}
		due, day := digestDue(time.Now(), c.DigestTime, d.loc(), d.st.phoneKVGet("digest_last_sent"))
		if !due {
			continue
		}
		_ = d.st.phoneKVSet("digest_last_sent", day) // mark first: never push twice
		now := time.Now()
		since := now.Add(-24 * time.Hour)
		dg, err := d.digest(&since)
		if err != nil {
			log.Printf("digest: %v", err)
			continue
		}
		if m, ok := digestMessage(dg, d.webBase()); ok {
			d.send(m)
		}
	}
}
