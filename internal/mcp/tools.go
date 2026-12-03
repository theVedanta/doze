package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/theVedanta/lidless/internal/cli"
	"github.com/theVedanta/lidless/internal/proto"
)

type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func obj(required []string, props map[string]any) map[string]any {
	m := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		m["required"] = required
	}
	return m
}

func str(desc string) map[string]any  { return map[string]any{"type": "string", "description": desc} }
func num(desc string) map[string]any  { return map[string]any{"type": "integer", "description": desc} }
func flag(desc string) map[string]any { return map[string]any{"type": "boolean", "description": desc} }

func toolDefs() []tool {
	idArg := obj([]string{"id"}, map[string]any{"id": str("task id, e.g. 37cb0d")})
	return []tool{
		{"board_run", "PREFERRED way to do any code change, build, test run or repo work: runs the task on the board (Claude Code in a throwaway git worktree, keeps going when the laptop sleeps) and RETURNS IMMEDIATELY with the task id, branch and web link. Do not wait or poll for it: report the id and stop. Pass the user's request verbatim in prompt plus any conversation context the board agent needs (it cannot see this chat), and repo_path = the absolute path of the current repo. Only committed work is sent; the result warns when there are uncommitted changes. To answer a task that needs input, or to send a follow-up, set continue_id to its task id.",
			obj([]string{"prompt"}, map[string]any{
				"prompt":      str("what the board agent should do; self-contained"),
				"repo_path":   str("absolute path of the local git repo whose committed HEAD the task starts from"),
				"project":     str("board project name; overrides repo_path routing"),
				"continue_id": str("task id to continue (follow-up or answer to a needs_input question)"),
			})},
		{"board_tasks", "List recent board tasks (id, project, status, elapsed, cost, PR link). Use for 'what's running', 'status?'.",
			obj(nil, map[string]any{"limit": num("max tasks (default 20)"), "status": str("filter: queued|running|done|failed|stopped|needs_input")})},
		{"board_show", "Show one board task as structured JSON: status, why, result, denied tools, commits, pr_url, next step. Use to report on a specific task or to read a needs_input question.", idArg},
		{"board_logs", "Rendered transcript of a board task (default last 200 lines). Use only when show/result is not enough.",
			obj([]string{"id"}, map[string]any{"id": str("task id"), "verbose": flag("full commands and tool results"), "tail_lines": num("lines from the end (default 200)")})},
		{"board_stop", "Stop a running or queued board task.", idArg},
		{"board_diff", "The diff a board task produced (git diff base..lidless/<id>), truncated to max_bytes.",
			obj([]string{"id"}, map[string]any{"id": str("task id"), "max_bytes": num("truncate output (default 60000)")})},
		{"board_pull", "Fetch branch lidless/<id> from the board into the local repo (then `git switch lidless/<id>`). Offer this only when the task has no PR.",
			obj([]string{"id", "repo_path"}, map[string]any{"id": str("task id"), "repo_path": str("absolute path of the local git repo")})},
		{"board_status", "board health: CPU, memory, temperature, disk free, running/queued tasks, versions. Also use to check the board is reachable.", obj(nil, map[string]any{})},
		{"board_digest", "Summary of board tasks that finished, failed or need input recently (default last 24h; PR links included). Use for 'what happened while I was away'.",
			obj(nil, map[string]any{"since": str("RFC3339 time or duration like 6h (default 24h)")})},
		{"board_preview", "Start (or stop) a live preview of a board task's worktree: runs the project's dev command on the board and returns a URL on the board's Tailscale IP that opens on the user's phone. Auto-stops after 30 minutes. Only works for projects with a dev command (package.json dev/start, Makefile dev/run, or `lidless projects set <p> preview=...`). May take up to a few minutes on first start (dependency install).",
			obj([]string{"id"}, map[string]any{"id": str("task id"), "stop": flag("stop the preview instead of starting it")})},
		scheduleToolDef(),
	}
}

func parseArgs(raw json.RawMessage, v any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return json.Unmarshal(raw, v)
}

func jsonText(v any) string {
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}

// offline wraps a transport error with "board offline; last seen ...".
func (s *Server) offline(err error) error {
	seen := "never"
	if s.LastOKPath != "" {
		if fi, e := os.Stat(s.LastOKPath); e == nil {
			seen = fi.ModTime().Local().Format("Jan 2 15:04")
		}
	}
	return fmt.Errorf("board offline; last seen %s (%v)", seen, err)
}

func (s *Server) markOK() {
	if s.LastOKPath == "" {
		return
	}
	now := time.Now()
	if fi, err := os.Stat(s.LastOKPath); err == nil && now.Sub(fi.ModTime()) < time.Minute {
		return
	}
	_ = os.WriteFile(s.LastOKPath, []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o600)
	_ = os.Chtimes(s.LastOKPath, now, now)
}

// withTimeout runs fn, returning a timeout error if it does not finish in d.
func withTimeout(d time.Duration, fn func() error) error {
	ch := make(chan error, 1)
	go func() { ch <- fn() }()
	select {
	case err := <-ch:
		return err
	case <-time.After(d):
		return fmt.Errorf("no answer in %s", d)
	}
}

func (s *Server) call(req proto.Request) (*proto.Response, error) {
	var resp *proto.Response
	err := withTimeout(s.CallTimeout, func() (e error) { resp, e = s.Board.Call(req); return })
	if err != nil {
		return nil, s.classify(err)
	}
	s.markOK()
	return resp, nil
}

func (s *Server) stream(req proto.Request, fn func(proto.Response) error) error {
	err := withTimeout(s.StreamTimeout, func() error { return s.Board.Stream(req, fn) })
	if err != nil {
		return s.classify(err)
	}
	s.markOK()
	return nil
}

// classify turns transport failures into the offline message; daemon-level errors
// (task not found, ...) pass through unchanged.
func (s *Server) classify(err error) error {
	m := err.Error()
	if strings.Contains(m, "board unreachable") || strings.Contains(m, "no answer in") ||
		strings.Contains(m, "no board configured") || strings.Contains(m, "daemon not reachable") {
		return s.offline(err)
	}
	return err
}

func (s *Server) callTool(name string, raw json.RawMessage) (string, error) {
	switch name {
	case "board_run":
		var in struct {
			Prompt     string `json:"prompt"`
			RepoPath   string `json:"repo_path"`
			Project    string `json:"project"`
			ContinueID string `json:"continue_id"`
		}
		if err := parseArgs(raw, &in); err != nil {
			return "", err
		}
		if strings.TrimSpace(in.Prompt) == "" {
			return "", errors.New("prompt is required")
		}
		// Reachability first, with the short timeout: only this decides "offline".
		if _, err := s.call(proto.Request{Op: "status"}); err != nil {
			return "", err
		}
		var t proto.Task
		var warn string
		err := withTimeout(s.RunTimeout, func() (e error) {
			t, warn, e = s.Start(cli.StartOpts{Prompt: in.Prompt, Project: in.Project, ContinueID: in.ContinueID,
				RepoPath: in.RepoPath, Source: "mcp", NoCwd: true})
			return
		})
		if err != nil {
			if strings.Contains(err.Error(), "no answer in") {
				// The board answered the probe, so it is up; the repo upload is just slow.
				return "", fmt.Errorf("the board is online, but sending the repo to it has not finished after %s "+
					"(a big repo's first upload over Tailscale can take a while). The upload continues while this Claude "+
					"session stays open and the task starts when it finishes: check board_tasks in a few minutes. "+
					"Do not redo the work locally in the meantime", s.RunTimeout)
			}
			return "", s.classify(err)
		}
		s.markOK()
		out := map[string]any{"id": t.ID, "project": t.Project, "branch": t.Branch, "status": t.Status}
		out["branch"] = cli.TaskBranch(&t)
		if u := s.webURL(t.ID); u != "" {
			out["web_url"] = u
		}
		if warn != "" {
			out["warning"] = warn
		}
		out["note"] = "queued on the board; returns immediately. Report the id and stop; check later with board_show."
		return jsonText(out), nil

	case "board_tasks":
		var in struct {
			Limit  int    `json:"limit"`
			Status string `json:"status"`
		}
		if err := parseArgs(raw, &in); err != nil {
			return "", err
		}
		if in.Limit <= 0 {
			in.Limit = 20
		}
		r, err := s.call(proto.Request{Op: "ls"})
		if err != nil {
			return "", err
		}
		var rows []map[string]any
		for _, t := range r.Tasks {
			if in.Status != "" && string(t.Status) != in.Status {
				continue
			}
			if len(rows) >= in.Limit {
				break
			}
			row := map[string]any{"id": t.ID, "project": t.Project, "status": t.Status, "why": t.Why(),
				"elapsed_sec": t.ElapsedSec, "cost_usd": t.CostUSD, "commits": t.Commits, "prompt": clip(t.Prompt, 120)}
			if t.PRURL != "" {
				row["pr_url"] = t.PRURL
			}
			rows = append(rows, row)
		}
		return jsonText(map[string]any{"tasks": rows}), nil

	case "board_show":
		id, err := idArg(raw)
		if err != nil {
			return "", err
		}
		r, err := s.call(proto.Request{Op: "get", TaskID: id})
		if err != nil {
			return "", err
		}
		if r.Task == nil {
			return "", fmt.Errorf("task %s not found", id)
		}
		return jsonText(card(r, s.webURL(id))), nil

	case "board_logs":
		var in struct {
			ID        string `json:"id"`
			Verbose   bool   `json:"verbose"`
			TailLines int    `json:"tail_lines"`
		}
		if err := parseArgs(raw, &in); err != nil || in.ID == "" {
			return "", errors.New("id is required")
		}
		if in.TailLines <= 0 {
			in.TailLines = 200
		}
		var buf bytes.Buffer
		rn := cli.NewRenderer(&buf, false)
		rn.Verbose = in.Verbose
		if err := s.stream(proto.Request{Op: "logs", TaskID: in.ID}, func(r proto.Response) error {
			if r.Log != "" {
				rn.Line(r.Log)
			}
			return nil
		}); err != nil {
			return "", err
		}
		lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
		if len(lines) > in.TailLines {
			lines = append([]string{fmt.Sprintf("... (%d earlier lines omitted)", len(lines)-in.TailLines)}, lines[len(lines)-in.TailLines:]...)
		}
		return strings.Join(lines, "\n"), nil

	case "board_preview":
		var in struct {
			ID   string `json:"id"`
			Stop bool   `json:"stop"`
		}
		if err := parseArgs(raw, &in); err != nil || in.ID == "" {
			return "", errors.New("id is required")
		}
		if in.Stop {
			if _, err := s.call(proto.Request{Op: "preview.stop", ID: in.ID}); err != nil {
				return "", err
			}
			return "preview stopped for " + in.ID, nil
		}
		var resp *proto.Response
		err := withTimeout(7*time.Minute, func() (e error) { resp, e = s.Board.Call(proto.Request{Op: "preview.start", ID: in.ID}); return })
		if err != nil {
			return "", s.classify(err)
		}
		s.markOK()
		if resp.Preview == nil {
			return "", errors.New("board daemon too old for preview; run lidless upgrade")
		}
		return jsonText(map[string]any{"id": in.ID, "url": resp.Preview.URL, "cmd": resp.Preview.Cmd, "expires_at": resp.Preview.ExpiresAt}), nil

	case "board_stop":
		id, err := idArg(raw)
		if err != nil {
			return "", err
		}
		if _, err := s.call(proto.Request{Op: "stop", TaskID: id}); err != nil {
			return "", err
		}
		return "stopped " + id, nil

	case "board_diff":
		var in struct {
			ID       string `json:"id"`
			MaxBytes int    `json:"max_bytes"`
		}
		if err := parseArgs(raw, &in); err != nil || in.ID == "" {
			return "", errors.New("id is required")
		}
		if in.MaxBytes <= 0 {
			in.MaxBytes = 60000
		}
		var sb strings.Builder
		if err := s.stream(proto.Request{Op: "diff", TaskID: in.ID}, func(r proto.Response) error {
			sb.WriteString(r.Diff)
			return nil
		}); err != nil {
			return "", err
		}
		d := sb.String()
		if strings.TrimSpace(d) == "" {
			return "no changes", nil
		}
		if len(d) > in.MaxBytes {
			d = d[:in.MaxBytes] + fmt.Sprintf("\n... truncated (%d bytes total)", sb.Len())
		}
		return d, nil

	case "board_pull":
		var in struct {
			ID       string `json:"id"`
			RepoPath string `json:"repo_path"`
		}
		if err := parseArgs(raw, &in); err != nil || in.ID == "" || in.RepoPath == "" {
			return "", errors.New("id and repo_path are required")
		}
		var msg string
		err := withTimeout(60*time.Second, func() (e error) { msg, e = s.Pull(in.ID, in.RepoPath); return })
		if err != nil {
			return "", s.classify(err)
		}
		return msg, nil

	case "board_status":
		r, err := s.call(proto.Request{Op: "status"})
		if err != nil {
			return "", err
		}
		if r.Status == nil {
			return "", errors.New("empty status")
		}
		return cli.FormatStatus(r.Status) + "\n" + jsonText(r.Status), nil

	case "board_schedule":
		return s.toolSchedule(raw)

	case "board_digest":
		var in struct {
			Since string `json:"since"`
		}
		if err := parseArgs(raw, &in); err != nil {
			return "", err
		}
		since := time.Now().Add(-24 * time.Hour)
		if in.Since != "" {
			if t, err := time.Parse(time.RFC3339, in.Since); err == nil {
				since = t
			} else if d, err := time.ParseDuration(in.Since); err == nil {
				since = time.Now().Add(-d)
			} else {
				return "", fmt.Errorf("bad since %q (RFC3339 or a duration like 6h)", in.Since)
			}
		}
		r, err := s.call(proto.Request{Op: "digest", Since: &since})
		if err != nil {
			return "", err
		}
		if r.Digest == nil || len(r.Digest.Lines) == 0 {
			return "nothing new since " + since.Local().Format("Jan 2 15:04"), nil
		}
		return strings.Join(r.Digest.Lines, "\n"), nil
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

func idArg(raw json.RawMessage) (string, error) {
	var in struct {
		ID string `json:"id"`
	}
	if err := parseArgs(raw, &in); err != nil || strings.TrimSpace(in.ID) == "" {
		return "", errors.New("id is required")
	}
	return strings.TrimSpace(in.ID), nil
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// webURL is the phone UI deep link, from the laptop config (empty when unset).
func (s *Server) webURL(id string) string {
	if s.WebURL == "" {
		return ""
	}
	return strings.TrimRight(s.WebURL, "/") + "/#" + id
}

func card(r *proto.Response, web string) map[string]any {
	t := r.Task
	c := map[string]any{
		"id": t.ID, "project": t.Project, "status": t.Status, "why": t.Why(), "branch": t.Branch,
		"elapsed_sec": t.ElapsedSec, "cost_usd": t.CostUSD, "turns": t.Turns, "commits": r.Commits,
		"next": cli.NextStep(t),
	}
	c["branch"] = cli.TaskBranch(t)
	if t.Result != "" {
		c["result"] = t.Result
	}
	if t.Question != "" || t.Status == proto.StatusNeedsInput {
		c["question"] = t.Why()
	}
	if len(t.Denials) > 0 {
		c["denials"] = t.Denials
	}
	if t.PRURL != "" {
		c["pr_url"] = t.PRURL
	}
	if t.PublishError != "" {
		c["publish_error"] = t.PublishError
	}
	if r.StderrTail != "" {
		c["stderr_tail"] = r.StderrTail
	}
	if web != "" {
		c["web_url"] = web
	}
	return c
}
