package cli

import (
	"fmt"
	"strings"

	"github.com/theVedanta/lidless/internal/proto"
)

// fmtSec formats elapsed seconds: 42s, 12m05s, 1h02m.
func fmtSec(s int64) string {
	switch {
	case s <= 0:
		return "-"
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm%02ds", s/60, s%60)
	}
	return fmt.Sprintf("%dh%02dm", s/3600, s%3600/60)
}

func statusColor(s proto.TaskStatus) string {
	switch s {
	case proto.StatusRunning:
		return cYellow
	case proto.StatusDone:
		return cGreen
	case proto.StatusFailed:
		return cRed
	case proto.StatusNeedsInput:
		return cYellow
	}
	return cDim
}

func pad(s string, n int) string {
	if l := len([]rune(s)); l < n {
		return s + strings.Repeat(" ", n-l)
	}
	return s
}

// formatTasks renders the `lidless ls` table.
func formatTasks(tasks []proto.Task, color bool) string {
	if len(tasks) == 0 {
		return "no tasks\n"
	}
	wp := len("PROJECT")
	for _, t := range tasks {
		if l := len([]rune(t.Project)); l > wp {
			wp = l
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s  %s  %s  %s  %s  %s\n", pad("ID", 6), pad("PROJECT", wp), pad("STATUS", 11), pad("ELAPSED", 7), pad("COST", 8), "TITLE")
	for _, t := range tasks {
		st := paint(color, statusColor(t.Status), pad(string(t.Status), 11))
		fmt.Fprintf(&b, "%s  %s  %s  %s  %s  %s\n", pad(t.ID, 6), pad(t.Project, wp), st,
			pad(fmtSec(t.ElapsedSec), 7), pad(fmt.Sprintf("$%.4f", t.CostUSD), 8), truncate(t.DisplayTitle(), 60))
	}
	return b.String()
}

func formatStatus(s *proto.Status, color bool) string {
	temp := fmt.Sprintf("%.0f°C", s.TempC)
	switch {
	case s.TempC > 80:
		temp = paint(color, cRed, temp)
	case s.TempC > 70:
		temp = paint(color, cYellow, temp)
	}
	var b strings.Builder
	row := func(k, v string) { fmt.Fprintf(&b, "%s  %s\n", pad(k, 8), v) }
	row("host", s.Hostname+"  up "+s.Uptime)
	row("cpu", fmt.Sprintf("%.0f%%  load %.2f", s.CPUPercent, s.Load1))
	row("ram", fmt.Sprintf("%d/%d MB", s.MemUsedMB, s.MemTotalMB))
	row("swap", fmt.Sprintf("%d/%d MB", s.SwapUsedMB, s.SwapTotalMB))
	row("temp", temp)
	row("disk", fmt.Sprintf("%.1f GB free", s.DiskFreeGB))
	if s.RootFreeGB > 0 && s.RootFreeGB < 1 {
		row("", paint(color, cRed, fmt.Sprintf("warning: / has only %.1f GB free", s.RootFreeGB)))
	}
	for _, p := range s.Projects {
		note := ""
		switch {
		case p.Evicted:
			note = "  evicted"
		case p.LocalOnly:
			note = "  local-only"
		}
		row("", fmt.Sprintf("%s %s  used %s%s", pad(p.Name, 16), pad(fmtMBs(p.SizeMB), 8), fmtAgo(p.LastUsedAt), note))
	}
	row("tasks", fmt.Sprintf("%d running · %d queued · max %d", s.Running, s.Queued, s.MaxConcurrent))
	if s.QueuePaused {
		row("queue", paint(color, cYellow, "paused: "+s.PauseReason))
	}
	row("claude", s.ClaudeVersion)
	row("lidless", s.QVersion+" (laptop "+proto.Version+")")
	if s.WebURL != "" {
		row("web", s.WebURL)
	}
	if s.HTTPSError != "" {
		row("https", paint(color, cYellow, "off: "+s.HTTPSError))
	}
	return b.String()
}

const usage = `lidless - run Claude Code tasks on an always-on board (Arduino UNO Q, Raspberry Pi, mini PC)

usage:
  lidless "<prompt>" [-p project] [--continue <id>] [-d|--detach]
  lidless ls                        list tasks
  lidless show <id>                 task card: status, why, result, denials, commits
  lidless logs <id> [-f] [-v]       show task log (-v: full commands and tool output)
  lidless attach <id>               follow a task live
  lidless stop <id>                 stop a task
  lidless diff <id>                 show task diff
  lidless pull <id> [--force]       fetch branch lidless/<id> into this repo
  lidless preview <id> [--stop]     serve the task on your phone (Tailscale URL, stops after 30m)
  lidless projects add <url|.>      register a project
  lidless projects ls               list projects
  lidless projects set <p> k=v..    publish=pr|push|off, preview=<cmd>, origin=<url>
  lidless auth push|login|status    give the board your GitHub login and git identity
  lidless doctor                    check every piece end to end and print fixes
  lidless status                    board health, disk free, biggest projects
  lidless gc [--dry-run] [--log]    free board disk now (LRU eviction); --log shows history
  lidless schedule add|ls|rm        recurring tasks: add <project> "<cron>" "<prompt>"
  lidless budget [set daily=$ task=$]  spend per project; daily/per-task limits
  lidless update-claude [--check]   update Claude Code on the board (smoke-tested, rolls back)
  lidless setup                     set up a board plugged in over USB-C (re-run to repair)
  lidless uninstall [--keep-data]   remove lidless from the board and this computer
  lidless claude install|uninstall  add/remove lidless in Claude Code on this computer
  lidless config push [--dry-run]   mirror ~/.claude (CLAUDE.md, skills, plugins, settings) to the board
  lidless upgrade                   ship this build to the board; running tasks survive the daemon restart
  lidless daemon                    run the daemon (on the board)
  lidless version | help
`

func fmtCost(c float64) string { return fmt.Sprintf("$%.2f", c) }

// formatCard renders `lidless show`: header, why, result (full only), denials, commits, next step.
// full=false is the summary printed after a followed run (the result was just streamed).
// Fields an older daemon does not send (denials, question, commits) are simply absent.
func formatCard(t *proto.Task, commits []string, stderrTail string, color, full bool) string {
	var b strings.Builder
	parts := []string{t.ID, t.Project, paint(color, statusColor(t.Status), string(t.Status))}
	if t.ElapsedSec > 0 {
		parts = append(parts, fmtSec(t.ElapsedSec))
	}
	if t.CostUSD > 0 {
		parts = append(parts, fmtCost(t.CostUSD))
	}
	if t.Turns > 0 {
		parts = append(parts, fmt.Sprintf("%d turns", t.Turns))
	}
	if t.Branch != "" {
		parts = append(parts, t.Branch)
	}
	b.WriteString(strings.Join(parts, " · ") + "\n")
	b.WriteString(paint(color, cBold, t.DisplayTitle()) + "\n")

	switch t.Status {
	case proto.StatusNeedsInput:
		if w := t.Why(); w != "" {
			fmt.Fprintf(&b, "\n%s %s\n", paint(color, cYellow, "needs input:"), w)
		}
	case proto.StatusFailed:
		fmt.Fprintf(&b, "\n%s %s\n", paint(color, cRed, "failed:"), firstNonEmptyStr(t.Why(), "unknown error"))
		if stderrTail != "" {
			fmt.Fprintln(&b, paint(color, cDim, indent(stderrTail, "  ")))
		}
	case proto.StatusStopped:
		fmt.Fprintf(&b, "\n%s\n", paint(color, cDim, "stopped by you"))
	}

	if full && strings.TrimSpace(t.Result) != "" {
		fmt.Fprintf(&b, "\n%s\n", strings.TrimSpace(t.Result))
	}
	if t.PRURL != "" {
		fmt.Fprintf(&b, "\n%s %s\n", paint(color, cGreen, "PR:"), t.PRURL)
	} else if t.PushedAt != nil && t.Status == proto.StatusDone {
		fmt.Fprintf(&b, "\n%s\n", paint(color, cDim, "pushed to origin as "+firstNonEmptyStr(t.Branch, "lidless/"+t.ID)))
	}
	if t.PublishError != "" {
		fmt.Fprintf(&b, "\n%s %s\n", paint(color, cYellow, "publish failed:"), oneLineStr(t.PublishError))
	}
	if len(t.Denials) > 0 {
		b.WriteString("\n")
		for _, d := range t.Denials {
			b.WriteString(paint(color, cYellow, blockedLine(d.Tool, d.Input)) + "\n")
		}
	}
	if len(commits) > 0 {
		b.WriteString("\n" + paint(color, cDim, fmt.Sprintf("commits on %s:", firstNonEmptyStr(t.Branch, "lidless/"+t.ID))) + "\n")
		for _, c := range commits {
			b.WriteString("  " + c + "\n")
		}
	}
	if n := nextSteps(t); n != "" {
		b.WriteString("\n" + paint(color, cDim, "next: "+n) + "\n")
	}
	return b.String()
}

func oneLineStr(s string) string { return strings.Join(strings.Fields(s), " ") }

func firstNonEmptyStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func nextSteps(t *proto.Task) string {
	switch t.Status {
	case proto.StatusDone:
		if t.PRURL != "" {
			return fmt.Sprintf("review the PR  ·  lidless diff %s", t.ID)
		}
		return fmt.Sprintf("lidless pull %s  ·  lidless diff %s", t.ID, t.ID)
	case proto.StatusNeedsInput:
		return fmt.Sprintf("lidless \"<answer>\" --continue %s", t.ID)
	case proto.StatusFailed, proto.StatusStopped:
		return fmt.Sprintf("lidless logs %s", t.ID)
	}
	return ""
}
