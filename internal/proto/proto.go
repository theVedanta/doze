// Package proto defines the wire types shared by the laptop CLI and the board daemon.
package proto

import (
	"fmt"
	"strings"
	"time"
)

// Request is sent as a single JSON object to `lidless rpc` (and over the unix socket).
type Request struct {
	Op string `json:"op"`

	// run
	Project    string `json:"project,omitempty"`
	Prompt     string `json:"prompt,omitempty"`
	BaseRef    string `json:"base_ref,omitempty"`    // e.g. refs/lidless/base/<id>; empty = mirror HEAD
	TaskID     string `json:"task_id,omitempty"`     // preassigned id (run) or target id (get/logs/stop/diff/cleanup)
	ContinueID string `json:"continue_id,omitempty"` // follow-up on an existing task
	Follow     bool   `json:"follow,omitempty"`      // run/logs: stream log frames until task ends

	// projects.add / projects.ensure
	URL    string `json:"url,omitempty"`    // clone URL, or "" when the CLI will push
	Remote string `json:"remote,omitempty"` // normalized remote used for matching
	Name   string `json:"name,omitempty"`

	// v2 (board-first)
	RepoPath  string            `json:"repo_path,omitempty"`  // caller's local repo (MCP)
	OriginURL string            `json:"origin_url,omitempty"` // https clone URL of the project's origin
	Source    string            `json:"source,omitempty"`     // cli|mcp|web|schedule
	Since     *time.Time        `json:"since,omitempty"`      // digest
	DryRun    bool              `json:"dry_run,omitempty"`    // gc
	Settings  map[string]string `json:"settings,omitempty"`   // projects.set (publish, preview, ...)
	Cron      string            `json:"cron,omitempty"`       // schedule.add
	ID        string            `json:"id,omitempty"`         // schedule.rm, preview.*
}

// Response is one newline-delimited JSON frame.
type Response struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`

	Task     *Task     `json:"task,omitempty"`
	Tasks    []Task    `json:"tasks,omitempty"`
	Project  *Project  `json:"project,omitempty"`
	Projects []Project `json:"projects,omitempty"`
	Status   *Status   `json:"status,omitempty"`
	Route    *Route    `json:"route,omitempty"`

	// Streaming: Log is one raw stream-json line from claude (or a q_* marker line).
	Log  string `json:"log,omitempty"`
	Diff string `json:"diff,omitempty"`
	// Summary is `git log --oneline` of the task branch (diff op).
	Summary string `json:"summary,omitempty"`
	// Commits is `git log --oneline base..lidless/<id>` (get op); StderrTail the last lines of
	// stderr.log for failed tasks. Both are absent from older daemons.
	Commits    []string `json:"commits,omitempty"`
	StderrTail string   `json:"stderr_tail,omitempty"`
	// v2
	Digest    *Digest       `json:"digest,omitempty"`
	GC        *GCReport     `json:"gc,omitempty"`
	Auth      *AuthInfo     `json:"auth,omitempty"`
	Preview   *Preview      `json:"preview,omitempty"`
	Schedules []Schedule    `json:"schedules,omitempty"`
	Schedule  *Schedule     `json:"schedule,omitempty"`
	Budget    *BudgetReport `json:"budget,omitempty"`
	Update    *ClaudeUpdate `json:"update,omitempty"`
	// Done=true marks the final frame of a stream.
	Done bool `json:"done,omitempty"`
}

type TaskStatus string

const (
	StatusQueued     TaskStatus = "queued"
	StatusRunning    TaskStatus = "running"
	StatusDone       TaskStatus = "done"
	StatusFailed     TaskStatus = "failed"
	StatusStopped    TaskStatus = "stopped"
	StatusNeedsInput TaskStatus = "needs_input"
)

func (s TaskStatus) Terminal() bool {
	return s == StatusDone || s == StatusFailed || s == StatusStopped || s == StatusNeedsInput
}

type Task struct {
	ID        string     `json:"id"`
	Project   string     `json:"project"`
	Prompt    string     `json:"prompt"`
	Status    TaskStatus `json:"status"`
	Branch    string     `json:"branch"`
	SessionID string     `json:"session_id,omitempty"`
	CostUSD   float64    `json:"cost_usd"`
	Turns     int        `json:"turns"`
	Result    string     `json:"result,omitempty"`
	Error     string     `json:"error,omitempty"`
	Commits   int        `json:"commits"`
	CreatedAt time.Time  `json:"created_at"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	// ElapsedSec is run time in seconds, computed by the daemon (the board clock may be
	// wrong, so clients must not derive it from timestamps).
	ElapsedSec int64 `json:"elapsed_sec"`
	// Denials are the tool calls the permission system blocked; Question is the last
	// paragraph of the result when the task needs input.
	Denials  []Denial `json:"denials,omitempty"`
	Question string   `json:"question,omitempty"`
	Cleaned  bool     `json:"cleaned,omitempty"`
	BaseSHA  string   `json:"base_sha,omitempty"` // commit the task branch forked from

	// v2 publish
	PRURL        string     `json:"pr_url,omitempty"`
	PushedAt     *time.Time `json:"pushed_at,omitempty"`
	PublishError string     `json:"publish_error,omitempty"`
	Source       string     `json:"source,omitempty"` // cli|mcp|web|schedule
	// Title is a one-line name for the task: the first commit subject once it has one,
	// else derived from the prompt (always filled by the daemon on read).
	Title string `json:"title,omitempty"`
}

// Denial is one blocked tool call; Input is a one-line summary of its input.
type Denial struct {
	Tool  string `json:"tool"`
	Input string `json:"input,omitempty"`
}

// LastParagraph returns the last blank-line-separated paragraph of s.
func LastParagraph(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	if i := strings.LastIndex(s, "\n\n"); i >= 0 {
		s = s[i+2:]
	}
	return strings.TrimSpace(s)
}

// Why is a one-line reason for the task's current status: the question, the error,
// "stopped by you", or "done · N commits".
func (t Task) Why() string {
	one := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	switch t.Status {
	case StatusNeedsInput:
		q := t.Question
		if q == "" {
			// older daemons did not send Question; only trust a real question
			if p := strings.TrimSpace(LastParagraph(t.Result)); strings.HasSuffix(p, "?") {
				q = p
			} else {
				q = "no question found in the result; see lidless logs " + t.ID
			}
		}
		return one(q)
	case StatusFailed:
		e := strings.TrimSpace(t.Error)
		if i := strings.IndexByte(e, '\n'); i >= 0 {
			e = e[:i]
		}
		return one(e)
	case StatusStopped:
		return "stopped by you"
	case StatusDone:
		if t.Commits == 1 {
			return "done · 1 commit"
		}
		return fmt.Sprintf("done · %d commits", t.Commits)
	}
	return ""
}

// FillElapsed sets ElapsedSec from StartedAt/EndedAt (server-side clock).
func (t *Task) FillElapsed() {
	t.ElapsedSec = 0
	if t.StartedAt == nil {
		return
	}
	end := time.Now()
	if t.EndedAt != nil {
		end = *t.EndedAt
	}
	if d := end.Sub(*t.StartedAt); d > 0 {
		t.ElapsedSec = int64(d.Round(time.Second) / time.Second)
	}
}

type Project struct {
	Name      string    `json:"name"`
	Remote    string    `json:"remote,omitempty"` // normalized, e.g. github.com/user/repo
	URL       string    `json:"url,omitempty"`
	Mirror    string    `json:"mirror"` // absolute path of bare repo on board
	CreatedAt time.Time `json:"created_at"`

	// v2
	Origin        string    `json:"origin,omitempty"` // https clone URL ("" = local-only)
	DefaultBranch string    `json:"default_branch,omitempty"`
	LastUsedAt    time.Time `json:"last_used_at,omitempty"`
	SizeMB        int       `json:"size_mb,omitempty"`
	Evicted       bool      `json:"evicted,omitempty"`
	Publish       string    `json:"publish,omitempty"` // pr|push|off ("" = global default)
	PreviewCmd    string    `json:"preview_cmd,omitempty"`
}

// Digest is what changed since a client last looked.
type Digest struct {
	Since time.Time `json:"since"`
	Now   time.Time `json:"now"`
	Tasks []Task    `json:"tasks"` // tasks whose state changed since Since
	Lines []string  `json:"lines"` // ready-to-print summary lines
}

type GCEvent struct {
	At      time.Time `json:"at"`
	Kind    string    `json:"kind"` // cache|worktree|mirror|logs
	Target  string    `json:"target"`
	FreedMB int       `json:"freed_mb"`
	Note    string    `json:"note,omitempty"`
}

type GCReport struct {
	FreeGBBefore float64   `json:"free_gb_before"`
	FreeGBAfter  float64   `json:"free_gb_after"`
	Events       []GCEvent `json:"events"`
	Warnings     []string  `json:"warnings,omitempty"`
	DryRun       bool      `json:"dry_run,omitempty"`
}

type AuthInfo struct {
	GHUser     string   `json:"gh_user,omitempty"`
	GHScopes   []string `json:"gh_scopes,omitempty"`
	GitName    string   `json:"git_name,omitempty"`
	GitEmail   string   `json:"git_email,omitempty"`
	JJName     string   `json:"jj_name,omitempty"`
	JJEmail    string   `json:"jj_email,omitempty"`
	CredHelper string   `json:"cred_helper,omitempty"`
}

type Preview struct {
	ID        string    `json:"id"` // task id
	URL       string    `json:"url"`
	Cmd       string    `json:"cmd"`
	ExpiresAt time.Time `json:"expires_at"`
}

type Schedule struct {
	ID        string     `json:"id"`
	Project   string     `json:"project"`
	Prompt    string     `json:"prompt"`
	Cron      string     `json:"cron"`
	LastRunAt *time.Time `json:"last_run_at,omitempty"`
	LastTask  string     `json:"last_task,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	NextRun   *time.Time `json:"next_run,omitempty"` // filled by the daemon on schedule.ls
}

type Status struct {
	Hostname      string  `json:"hostname"`
	CPUPercent    float64 `json:"cpu_percent"`
	Load1         float64 `json:"load1"`
	MemUsedMB     int     `json:"mem_used_mb"`
	MemTotalMB    int     `json:"mem_total_mb"`
	SwapUsedMB    int     `json:"swap_used_mb"`
	SwapTotalMB   int     `json:"swap_total_mb"`
	TempC         float64 `json:"temp_c"`
	DiskFreeGB    float64 `json:"disk_free_gb"`
	Running       int     `json:"running"`
	Queued        int     `json:"queued"`
	MaxConcurrent int     `json:"max_concurrent"`
	ClaudeVersion string  `json:"claude_version"`
	QVersion      string  `json:"q_version"`
	Uptime        string  `json:"uptime"`
	WebURL        string  `json:"web_url,omitempty"`
	HTTPSError    string  `json:"https_error,omitempty"` // why the page is http-only (no push)
	ClaudeAuth    string  `json:"claude_auth,omitempty"` // "oauth", "api_key" or "" (no credentials)
	PushDevices   int     `json:"push_devices"`          // phones/browsers subscribed to Web Push

	// guardrails: the dispatcher is holding the queue (budget, thermal, claude update)
	QueuePaused bool   `json:"queue_paused,omitempty"`
	PauseReason string `json:"pause_reason,omitempty"`

	// disk (v2): / free space and the biggest projects by cached size
	RootFreeGB float64        `json:"root_free_gb,omitempty"`
	Projects   []ProjectUsage `json:"projects,omitempty"`
}

// ProjectUsage is one row of the status disk breakdown.
type ProjectUsage struct {
	Name       string    `json:"name"`
	SizeMB     int       `json:"size_mb"`
	LastUsedAt time.Time `json:"last_used_at,omitempty"`
	Evicted    bool      `json:"evicted,omitempty"`
	LocalOnly  bool      `json:"local_only,omitempty"`
}

type Route struct {
	Project    string  `json:"project"`
	Confidence float64 `json:"confidence"`
	Reason     string  `json:"reason"`
}

// Version is set via -ldflags "-X github.com/theVedanta/lidless/internal/proto.Version=..."
var Version = "dev"

// Repo is the GitHub owner/name releases are published under.
const Repo = "theVedanta/lidless"

// DataDirName under the daemon user's home.
const DataDirName = ".lidless"

// SummarizeInput is a one-line summary of a tool input: the first line of a Bash
// command (max 120 chars), else file_path / path / pattern / url / query.
func SummarizeInput(in map[string]any) string {
	for _, k := range []string{"command", "file_path", "path", "pattern", "url", "query"} {
		v, ok := in[k].(string)
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		v = strings.TrimSpace(v)
		if i := strings.IndexByte(v, '\n'); i >= 0 {
			v = v[:i]
		}
		if r := []rune(v); len(r) > 120 {
			v = string(r[:120])
		}
		return v
	}
	return ""
}

// BudgetReport is the spend overview (op budget / budget.set).
type BudgetReport struct {
	DailyUSD   float64       `json:"daily_usd"`    // daily_budget_usd (0 = off)
	TaskUSD    float64       `json:"task_usd"`     // max_budget_usd per task (0 = unset)
	Last24hUSD float64       `json:"last_24h_usd"` // rolling window the daily budget is checked against
	TodayUSD   float64       `json:"today_usd"`
	Week       float64       `json:"week_usd"`
	Month      float64       `json:"month_usd"`
	Paused     bool          `json:"paused,omitempty"`
	Projects   []ProjectCost `json:"projects,omitempty"`
}

// ProjectCost is one row of the per-project spend table.
type ProjectCost struct {
	Project string  `json:"project"`
	Today   float64 `json:"today_usd"`
	Week    float64 `json:"week_usd"`
	Month   float64 `json:"month_usd"`
}

// ClaudeUpdate is the outcome of op claude.update.
type ClaudeUpdate struct {
	Current    string `json:"current"`
	Latest     string `json:"latest,omitempty"`
	Available  bool   `json:"available,omitempty"` // a newer version exists (check only)
	Updated    bool   `json:"updated,omitempty"`
	RolledBack bool   `json:"rolled_back,omitempty"`
	Message    string `json:"message"`
}
