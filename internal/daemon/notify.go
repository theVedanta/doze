package daemon

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

// ntfyMsg is one notification. Tags and Actions only apply to ntfy; Group is the Web
// Push notification tag (a newer one with the same group replaces the older).
type ntfyMsg struct {
	Title, Body, Tags, Click, Actions, Priority, Group string
}

// ntfySend posts m to the configured topic in the background (optional fallback to
// Web Push; see send in push.go). Never fatal.
func (d *Daemon) ntfySend(m ntfyMsg) {
	topic := d.config().NtfyTopic
	if topic == "" {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, "POST", d.ntfyBase+"/"+topic, strings.NewReader(m.Body))
		if err != nil {
			return
		}
		req.Header.Set("Title", m.Title)
		if m.Tags != "" {
			req.Header.Set("Tags", m.Tags)
		}
		if m.Click != "" {
			req.Header.Set("Click", m.Click)
		}
		if m.Actions != "" {
			req.Header.Set("Actions", m.Actions)
		}
		if m.Priority != "" {
			req.Header.Set("Priority", m.Priority)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			log.Printf("ntfy: %v", err)
			return
		}
		resp.Body.Close()
	}()
}

func (d *Daemon) webBase() string {
	u, _ := d.webURL.Load().(string)
	return strings.TrimRight(u, "/")
}

// notify sends a notification for done/failed/needs_input. Never fatal.
//
// Layout, so it reads at a glance on a lock screen:
//
//	title: demo-app · Add contributing section
//	body:  Done in 24s · 1 commit · $0.21 · from Claude
//	       PR #2 · lidless/04b6be
//	       <first lines of the agent's summary, or the question / error>
func (d *Daemon) notify(t proto.Task) {
	if !d.notifyEnabled() {
		return
	}
	m, ok := notifyMsg(t, d.webBase())
	if !ok {
		return
	}
	if d.config().NtfyTopic != "" {
		m.Actions = ntfyActions(t.ID, t.PRURL, d.webBase(), t.Status == proto.StatusDone && d.previewAvailable(t))
	}
	d.send(m)
}

func notifyMsg(t proto.Task, web string) (ntfyMsg, bool) {
	var tag, head, prio string
	took := ""
	if t.ElapsedSec > 0 {
		took = " " + fmtDur(t.ElapsedSec)
	}
	switch t.Status {
	case proto.StatusDone:
		tag, head = "white_check_mark", "Done"
		if took != "" {
			head += " in" + took
		}
	case proto.StatusFailed:
		tag, head, prio = "x", "Failed", "high"
		if took != "" {
			head += " after" + took
		}
	case proto.StatusNeedsInput:
		tag, head, prio = "question", "Needs your answer", "high"
	default:
		return ntfyMsg{}, false
	}
	facts := []string{head}
	switch {
	case t.Commits == 1:
		facts = append(facts, "1 commit")
	case t.Commits > 1:
		facts = append(facts, fmt.Sprintf("%d commits", t.Commits))
	case t.Status == proto.StatusDone:
		facts = append(facts, "no changes")
	}
	if t.CostUSD > 0 {
		facts = append(facts, fmt.Sprintf("$%.2f", t.CostUSD))
	}
	if s := proto.SourceLabel(t.Source); s != "" {
		facts = append(facts, s)
	}
	lines := []string{strings.Join(facts, " · ")}

	branch := firstNonEmpty(t.Branch, "lidless/"+t.ID)
	switch {
	case t.PRURL != "":
		lines = append(lines, strings.TrimSpace("PR "+proto.PRNumber(t.PRURL)+" · "+branch))
	case t.Commits > 0 && t.PushedAt != nil:
		lines = append(lines, "Pushed "+branch)
	case t.Commits > 0:
		lines = append(lines, "On the board as "+branch+" (not pushed)")
	}
	if len(t.Denials) > 0 {
		tag += ",warning"
		lines = append(lines, fmt.Sprintf("%d tool call(s) blocked · tap Log to allow", len(t.Denials)))
	}
	if t.PublishError != "" {
		lines = append(lines, "PR not opened: "+firstN(oneLine(t.PublishError), 160))
	}
	var detail string
	switch t.Status {
	case proto.StatusNeedsInput, proto.StatusFailed:
		detail = t.Why()
		if t.Status == proto.StatusFailed && t.Result != "" {
			detail += "\n" + summary(t.Result, 200)
		}
	default:
		detail = summary(t.Result, 260)
	}
	if detail = strings.TrimSpace(detail); detail != "" {
		lines = append(lines, "", detail)
	}
	m := ntfyMsg{
		Title:    t.Project + " · " + t.DisplayTitle(),
		Body:     strings.Join(lines, "\n"),
		Tags:     tag,
		Priority: prio,
		Click:    t.PRURL,
		Group:    "lidless-" + t.ID,
	}
	if m.Click == "" && web != "" {
		m.Click = web + "/#" + t.ID
	}
	return m, true
}

var reMDNoise = regexp.MustCompile("[*`#>]+")

// summary is the first paragraph of an agent result, markdown noise removed, clipped.
func summary(s string, n int) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "\n\n"); i > 0 {
		s = s[:i]
	}
	s = reMDNoise.ReplaceAllString(s, "")
	s = oneLine(s)
	if r := []rune(s); len(r) > n {
		s = strings.TrimRight(string(r[:n]), " ,.;:") + "…"
	}
	return s
}

func fmtDur(sec int64) string {
	switch {
	case sec < 60:
		return fmt.Sprintf("%ds", sec)
	case sec < 3600:
		return fmt.Sprintf("%dm%02ds", sec/60, sec%60)
	}
	return fmt.Sprintf("%dh%02dm", sec/3600, sec%3600/60)
}

// notifyPreview tells the phone where a freshly started preview lives (tap to open).
func (d *Daemon) notifyPreview(pv proto.Preview) {
	title := "Preview ready"
	if t, err := d.st.GetTask(pv.ID); err == nil {
		title = t.Project + " · preview: " + t.DisplayTitle()
	}
	d.send(ntfyMsg{Title: title, Body: "Tap to open " + pv.URL + "\nStops in 30 min", Tags: "eyes", Click: pv.URL, Group: "q-preview-" + pv.ID})
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func firstN(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// backfillTitles gives tasks that finished before titles existed their first commit
// subject as title. Runs once (kv flag); branches live in the project mirror.
func (d *Daemon) backfillTitles() {
	const key = "titles_backfilled_v1"
	if d.st.phoneKVGet(key) != "" {
		return
	}
	ts, err := d.st.ListTasks(1000)
	if err != nil {
		return
	}
	n := 0
	for _, t := range ts {
		if t.Commits == 0 || t.BaseSHA == "" || !t.Status.Terminal() {
			continue
		}
		p, err := d.st.GetProject(t.Project)
		if err != nil || p.Mirror == "" {
			continue
		}
		out, err := gitT(p.Mirror, "log", "--reverse", "--format=%s", t.BaseSHA+".."+firstNonEmpty(t.Branch, "lidless/"+t.ID))
		if err != nil {
			continue
		}
		first, _, _ := strings.Cut(out, "\n")
		if strings.TrimSpace(first) == "" || strings.HasPrefix(first, "chore(lidless):") {
			continue
		}
		title := proto.TitleFromCommit(first)
		if _, err := d.st.Mutate(t.ID, func(x *proto.Task) { x.Title = title }); err == nil {
			n++
		}
	}
	log.Printf("titles: backfilled %d task titles from commits", n)
	_ = d.st.phoneKVSet(key, time.Now().UTC().Format(time.RFC3339))
}
