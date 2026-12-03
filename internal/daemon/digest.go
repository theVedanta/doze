package daemon

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

// digest returns the tasks whose state changed (ended, failed, needs input) after since.
// A nil since means the last 24 hours.
func (d *Daemon) digest(since *time.Time) (proto.Digest, error) {
	now := time.Now()
	s := now.Add(-24 * time.Hour)
	if since != nil && !since.IsZero() {
		s = *since
	}
	ts, err := d.st.ListTasks(200)
	if err != nil {
		return proto.Digest{}, err
	}
	return buildDigest(ts, s, now), nil
}

// buildDigest picks the terminal tasks that changed after since (oldest first) and
// formats their summary lines.
func buildDigest(ts []proto.Task, since, now time.Time) proto.Digest {
	dg := proto.Digest{Since: since, Now: now, Tasks: []proto.Task{}, Lines: []string{}}
	for _, t := range ts {
		if !t.Status.Terminal() {
			continue
		}
		at := t.CreatedAt
		if t.EndedAt != nil {
			at = *t.EndedAt
		}
		if at.After(since) {
			dg.Tasks = append(dg.Tasks, t)
		}
	}
	endOf := func(t proto.Task) time.Time {
		if t.EndedAt != nil {
			return *t.EndedAt
		}
		return t.CreatedAt
	}
	sort.SliceStable(dg.Tasks, func(i, j int) bool { return endOf(dg.Tasks[i]).Before(endOf(dg.Tasks[j])) })
	for _, t := range dg.Tasks {
		dg.Lines = append(dg.Lines, DigestLine(t))
	}
	return dg
}

// DigestLine is the one-line summary of a finished task.
func DigestLine(t proto.Task) string {
	name := t.Project + " · " + t.DisplayTitle()
	ref := " (" + t.ID + ")"
	switch t.Status {
	case proto.StatusDone:
		s := "✓ " + name
		switch {
		case t.PRURL != "":
			s += " · PR " + strings.TrimSpace(proto.PRNumber(t.PRURL)+" "+t.PRURL)
		case t.Commits == 0:
			s += " · no changes"
		case t.Commits == 1:
			s += " · 1 commit"
		default:
			s += fmt.Sprintf(" · %d commits", t.Commits)
		}
		if t.PublishError != "" {
			s += " · PR not opened: " + digestOneLine(t.PublishError)
		}
		return s + ref
	case proto.StatusNeedsInput:
		return "? " + name + ref + " needs your answer: " + t.Why()
	case proto.StatusFailed:
		return "✗ " + name + ref + " failed: " + digestOr(t.Why(), "unknown error")
	case proto.StatusStopped:
		return "■ " + name + " · stopped" + ref
	}
	return name + " · " + string(t.Status) + ref
}

func digestOneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func digestOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
