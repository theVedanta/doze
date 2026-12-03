package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// `lidless guard prompt|tool` are Claude Code hooks that make the board the default place
// where code work runs, so the laptop can sleep:
//
//   - UserPromptSubmit (`guard prompt`): inside a repo, adds a short instruction to every
//     prompt: delegate with board_run, report the id, end the turn.
//   - PreToolUse on Edit|Write|MultiEdit|NotebookEdit (`guard tool`): denies local file
//     edits inside a repo, with a reason that points back at board_run.
//
// Saying "locally" (or "on this laptop/mac") switches the session to local mode until the
// user says "on the board"/"use the uno". Hooks fail open: any error allows the action.

var (
	reLocal = regexp.MustCompile(`(?i)\blocally\b|\bon (this|my) (laptop|mac|machine|computer)\b|\bdon'?t use the (board|uno)\b`)
	// Only an explicit request switches back; a question that mentions "on the board" must not.
	reBoard = regexp.MustCompile(`(?i)\b(switch|go|move)( back)? to the (board|uno)\b|\b(use|do it on|run it on) the (board|uno)\b|\bboard mode\b`)
)

type hookInput struct {
	SessionID string         `json:"session_id"`
	Cwd       string         `json:"cwd"`
	Prompt    string         `json:"prompt"`
	ToolName  string         `json:"tool_name"`
	ToolInput map[string]any `json:"tool_input"`
}

func guardDir() string {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".lidless", "guard")
}

func sessionFile(id string) string {
	id = strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return r
		}
		return -1
	}, id)
	if id == "" {
		return ""
	}
	return filepath.Join(guardDir(), id+".local")
}

func sessionLocal(id string) bool {
	f := sessionFile(id)
	if f == "" {
		return false
	}
	_, err := os.Stat(f)
	return err == nil
}

// guardRepoRoot walks up from p (or its nearest existing parent) to a dir holding .git or .jj.
func guardRepoRoot(p string) string {
	if p == "" {
		return ""
	}
	p = filepath.Clean(p)
	for {
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			break
		}
		parent := filepath.Dir(p)
		if parent == p {
			return ""
		}
		p = parent
	}
	for {
		for _, m := range []string{".git", ".jj"} {
			if _, err := os.Stat(filepath.Join(p, m)); err == nil {
				return p
			}
		}
		parent := filepath.Dir(p)
		if parent == p {
			return ""
		}
		p = parent
	}
}

// guardExempt: paths that are never code work even if they sit in a repo.
var guardTempDirs = []string{os.TempDir(), "/tmp", "/private/tmp", "/private/var/folders"}

func guardExempt(p string) bool {
	h, _ := os.UserHomeDir()
	for _, base := range append([]string{filepath.Join(h, ".claude"), filepath.Join(h, ".lidless")}, guardTempDirs...) {
		if base != "" && (p == base || strings.HasPrefix(p, strings.TrimRight(base, "/")+"/")) {
			return true
		}
	}
	return false
}

func boardContext(root string) string {
	return fmt.Sprintf(`[lidless board mode] Code work in this repo runs on the board so the laptop can sleep.
For anything that edits files, runs builds/tests/installs, or does repo work: call the board_run tool with repo_path=%q and a self-contained prompt (the board agent cannot see this chat), reply with the task id in one line, and end your turn. Do not also do the work locally and do not poll; the user gets a phone notification when it finishes.
Local Edit/Write in this repo is blocked. Read-only questions about the code may be answered locally. If the user wants local work they say "locally".`, root)
}

func cmdGuard(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: lidless guard prompt|tool  (Claude Code hooks; reads hook JSON on stdin)")
	}
	b, err := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	if err != nil {
		return nil
	}
	var in hookInput
	if json.Unmarshal(b, &in) != nil {
		return nil
	}
	var out map[string]any
	switch args[0] {
	case "prompt":
		out = guardPrompt(in)
	case "tool":
		out = guardTool(in)
	default:
		return fmt.Errorf("unknown guard hook %q", args[0])
	}
	if out != nil {
		_ = json.NewEncoder(os.Stdout).Encode(out)
	}
	return nil
}

func guardPrompt(in hookInput) map[string]any {
	gcGuardFiles()
	if f := sessionFile(in.SessionID); f != "" {
		switch {
		case reLocal.MatchString(in.Prompt):
			_ = os.MkdirAll(guardDir(), 0o755)
			_ = os.WriteFile(f, []byte(time.Now().Format(time.RFC3339)+"\n"), 0o644)
		case reBoard.MatchString(in.Prompt):
			_ = os.Remove(f)
		}
	}
	root := guardRepoRoot(in.Cwd)
	if root == "" || guardExempt(root) {
		return nil
	}
	ctx := boardContext(root)
	if sessionLocal(in.SessionID) {
		ctx = `[q] Local mode for this session (the user said "locally"): work on this laptop as usual. Saying "on the board" switches back.`
	}
	return map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName":     "UserPromptSubmit",
		"additionalContext": ctx,
	}}
}

func guardTool(in hookInput) map[string]any {
	if sessionLocal(in.SessionID) {
		return nil
	}
	p, _ := in.ToolInput["file_path"].(string)
	if p == "" {
		p, _ = in.ToolInput["notebook_path"].(string)
	}
	if p == "" {
		return nil
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(in.Cwd, p)
	}
	if guardExempt(p) {
		return nil
	}
	root := guardRepoRoot(filepath.Dir(p))
	if root == "" {
		return nil
	}
	return map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName":            "PreToolUse",
		"permissionDecision":       "deny",
		"permissionDecisionReason": fmt.Sprintf("lidless board mode: don't edit %s locally. Send the work to the board with board_run (repo_path=%q), report the task id, and end your turn. If the user explicitly wants this done on the laptop, they say \"locally\".", filepath.Base(p), root),
	}}
}

// gcGuardFiles drops session flags older than 3 days.
func gcGuardFiles() {
	ents, err := os.ReadDir(guardDir())
	if err != nil {
		return
	}
	for _, e := range ents {
		if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > 72*time.Hour {
			_ = os.Remove(filepath.Join(guardDir(), e.Name()))
		}
	}
}
