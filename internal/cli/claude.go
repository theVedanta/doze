package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const hookSuffix = "digest --hook"

// claudeHome is ~/.claude (honors $HOME).
func claudeHome() (string, error) {
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, ".claude"), nil
}

// qBinary is the absolute path registered with Claude Code (overridable in tests).
var qBinary = func() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	return p, nil
}

// claudeOut receives claudeInstall's progress lines (io.Discard inside setup).
var claudeOut io.Writer = os.Stdout

// setupClaudeInstall is setup's quiet variant of `lidless claude install`.
func setupClaudeInstall() error {
	claudeOut = io.Discard
	defer func() { claudeOut = os.Stdout }()
	return claudeInstall()
}

// claudeRun runs the `claude` CLI (overridable in tests).
var claudeRun = func(args ...string) (string, error) {
	cmd := exec.Command("claude", args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

func cmdClaude(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: lidless claude install | uninstall | status")
	}
	switch args[0] {
	case "install":
		return claudeInstall()
	case "uninstall":
		return claudeUninstall()
	case "status":
		return claudeStatus()
	}
	return fmt.Errorf("unknown claude command %q (install|uninstall|status)", args[0])
}

// ---- CLAUDE.md managed block ----

// upsertBlock inserts or replaces the managed block in content.
func upsertBlock(content string) string {
	if i := strings.Index(content, claudeMDBegin); i >= 0 {
		if j := strings.Index(content[i:], claudeMDEnd); j >= 0 {
			return content[:i] + claudeMDBlock + content[i+j+len(claudeMDEnd):]
		}
	}
	if strings.TrimSpace(content) == "" {
		return claudeMDBlock + "\n"
	}
	return strings.TrimRight(content, "\n") + "\n\n" + claudeMDBlock + "\n"
}

// stripBlock removes the managed block (and one adjacent blank line).
func stripBlock(content string) string {
	i := strings.Index(content, claudeMDBegin)
	if i < 0 {
		return content
	}
	j := strings.Index(content[i:], claudeMDEnd)
	if j < 0 {
		return content
	}
	before := content[:i]
	after := content[i+j+len(claudeMDEnd):]
	after = strings.TrimPrefix(after, "\n")
	if strings.TrimSpace(after) == "" {
		return strings.TrimRight(before, "\n") + trailingNL(before)
	}
	return before + after
}

func trailingNL(before string) string {
	if strings.TrimSpace(before) == "" {
		return ""
	}
	return "\n"
}

func hasBlock(content string) bool {
	i := strings.Index(content, claudeMDBegin)
	return i >= 0 && strings.Contains(content[i:], claudeMDEnd)
}

// ---- settings.json hooks ----

// hookSpec is one hook lidless owns. Ours are recognized by the command suffix.
type hookSpec struct {
	event, matcher, suffix string
	timeout                int
}

var (
	digestHook = hookSpec{"SessionStart", "", hookSuffix, 3}
	promptHook = hookSpec{"UserPromptSubmit", "", "guard prompt", 3}
	toolHook   = hookSpec{"PreToolUse", "Edit|Write|MultiEdit|NotebookEdit", "guard tool", 3}
	ourHooks   = []hookSpec{digestHook, promptHook, toolHook}
)

func hookCommand(q string) string { return quoteBin(q) + " " + hookSuffix }

func quoteBin(q string) string {
	if strings.ContainsAny(q, " \t") {
		q = `"` + q + `"`
	}
	return q
}

func isHook(h any, suffix string) bool {
	m, _ := h.(map[string]any)
	c, _ := m["command"].(string)
	return strings.HasSuffix(strings.TrimSpace(c), suffix)
}

func isOurHook(h any) bool { return isHook(h, hookSuffix) }

// mergeHook adds (or refreshes) our SessionStart hook without touching other hooks.
func mergeHook(settings map[string]any, command string) { mergeHookSpec(settings, digestHook, command) }

func mergeHookSpec(settings map[string]any, sp hookSpec, command string) {
	hooks, _ := settings["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	groups, _ := hooks[sp.event].([]any)
	entry := map[string]any{"type": "command", "command": command, "timeout": sp.timeout}
	done := false
	for _, g := range groups {
		gm, _ := g.(map[string]any)
		hs, _ := gm["hooks"].([]any)
		for i, h := range hs {
			if isHook(h, sp.suffix) {
				hs[i] = entry
				gm["matcher"] = sp.matcher
				done = true
			}
		}
	}
	if !done {
		groups = append(groups, map[string]any{"matcher": sp.matcher, "hooks": []any{entry}})
	}
	hooks[sp.event] = groups
	settings["hooks"] = hooks
}

// removeHook drops our SessionStart hook and any containers it leaves empty.
func removeHook(settings map[string]any) bool { return removeHookSpec(settings, digestHook) }

func removeHookSpec(settings map[string]any, sp hookSpec) bool {
	hooks, _ := settings["hooks"].(map[string]any)
	groups, _ := hooks[sp.event].([]any)
	found := false
	var keep []any
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			keep = append(keep, g)
			continue
		}
		hs, _ := gm["hooks"].([]any)
		var hk []any
		for _, h := range hs {
			if isHook(h, sp.suffix) {
				found = true
				continue
			}
			hk = append(hk, h)
		}
		if len(hk) == 0 && len(hs) > 0 {
			continue // group held only our hook
		}
		if len(hs) > 0 {
			gm["hooks"] = hk
		}
		keep = append(keep, gm)
	}
	if !found {
		return false
	}
	if len(keep) == 0 {
		delete(hooks, sp.event)
	} else {
		hooks[sp.event] = keep
	}
	if len(hooks) == 0 {
		delete(settings, "hooks")
	}
	return true
}

func hookInstalled(settings map[string]any) bool { return hookSpecInstalled(settings, digestHook) }

func hookSpecInstalled(settings map[string]any, sp hookSpec) bool {
	hooks, _ := settings["hooks"].(map[string]any)
	groups, _ := hooks[sp.event].([]any)
	for _, g := range groups {
		gm, _ := g.(map[string]any)
		hs, _ := gm["hooks"].([]any)
		for _, h := range hs {
			if isHook(h, sp.suffix) {
				return true
			}
		}
	}
	return false
}

// mcpAllow is the permission rule that lets the lidless MCP tools run without a prompt
// (a prompt would stall a delegated run while the user is away).
const mcpAllow = "mcp__lidless"

// boardAllowRules lets Claude on the laptop talk to the board without a prompt each time
// (in auto mode, ssh to a private host otherwise asks): the lidless MCP tools, the lidless CLI, and
// ssh/scp to the configured board user@host.
func boardAllowRules(qbin string) []string {
	rules := []string{mcpAllow, "Bash(lidless *)", "Bash(" + qbin + " *)"}
	if c, err := load(); err == nil && c.Host != "" {
		u := c.Host
		if c.User != "" {
			u = c.User + "@" + c.Host
		}
		rules = append(rules, "Bash(ssh "+u+" *)", "Bash(scp * "+u+":*)")
	}
	return rules
}

func addAllow(settings map[string]any, rule string) {
	perms, _ := settings["permissions"].(map[string]any)
	if perms == nil {
		perms = map[string]any{}
	}
	allow, _ := perms["allow"].([]any)
	for _, a := range allow {
		if a == rule {
			return
		}
	}
	perms["allow"] = append(allow, rule)
	settings["permissions"] = perms
}

func removeAllow(settings map[string]any, rule string) {
	perms, _ := settings["permissions"].(map[string]any)
	allow, _ := perms["allow"].([]any)
	var keep []any
	for _, a := range allow {
		if a != rule {
			keep = append(keep, a)
		}
	}
	if perms != nil {
		perms["allow"] = keep
	}
}

func readSettings(path string) (map[string]any, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(bytes.TrimSpace(b)) == 0) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("parse %s: %w (not modified)", path, err)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func writeSettings(path string, m map[string]any) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// ---- install / uninstall / status ----

func readFileOr(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

func claudeInstall() error {
	ch, err := claudeHome()
	if err != nil {
		return err
	}
	q, err := qBinary()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(ch, "skills", "lidless"), 0o755); err != nil {
		return err
	}
	var problems []string

	// 1. MCP server (user scope). Remove first so re-install refreshes the path.
	if _, err := exec.LookPath("claude"); err != nil {
		problems = append(problems, "MCP: `claude` not found on PATH; run: claude mcp add --scope user lidless -- "+q+" mcp")
	} else {
		_, _ = claudeRun("mcp", "remove", "--scope", "user", "lidless")
		if out, err := claudeRun("mcp", "add", "--scope", "user", "lidless", "--", q, "mcp"); err != nil {
			problems = append(problems, "MCP: claude mcp add failed: "+out)
		} else {
			fmt.Fprintln(claudeOut, "✓ MCP server lidless registered (user scope)")
		}
	}

	// 2. skill
	skill := filepath.Join(ch, "skills", "lidless", "SKILL.md")
	if err := os.WriteFile(skill, []byte(skillText), 0o644); err != nil {
		return err
	}
	fmt.Fprintln(claudeOut, "✓ skill", skill)

	// 3. CLAUDE.md block
	md := filepath.Join(ch, "CLAUDE.md")
	if err := os.WriteFile(md, []byte(upsertBlock(readFileOr(md))), 0o644); err != nil {
		return err
	}
	fmt.Fprintln(claudeOut, "✓ CLAUDE.md block", md)

	// 4. hooks + permission
	sp := filepath.Join(ch, "settings.json")
	st, err := readSettings(sp)
	if err != nil {
		problems = append(problems, "hook: "+err.Error())
	} else {
		for _, h := range ourHooks {
			mergeHookSpec(st, h, quoteBin(q)+" "+h.suffix)
		}
		for _, r := range boardAllowRules(quoteBin(q)) {
			addAllow(st, r)
		}
		if err := writeSettings(sp, st); err != nil {
			problems = append(problems, "hook: "+err.Error())
		} else {
			fmt.Fprintln(claudeOut, "✓ hooks in", sp, "(digest on start, board-mode guard on prompts and edits; lidless MCP tools allowed)")
		}
	}
	if len(problems) > 0 {
		for _, p := range problems {
			if claudeOut == io.Discard {
				return errors.New(strings.Join(problems, "; "))
			}
			fmt.Fprintln(os.Stderr, "✗ "+p)
		}
		return ErrSilent
	}
	fmt.Fprintln(claudeOut, "restart Claude Code to load the MCP server and skill")
	return nil
}

func claudeUninstall() error {
	ch, err := claudeHome()
	if err != nil {
		return err
	}
	if _, err := exec.LookPath("claude"); err == nil {
		if _, err := claudeRun("mcp", "remove", "--scope", "user", "lidless"); err == nil {
			fmt.Fprintln(claudeOut, "✓ MCP server lidless removed")
		}
	}
	if err := os.RemoveAll(filepath.Join(ch, "skills", "lidless")); err != nil {
		return err
	}
	fmt.Fprintln(claudeOut, "✓ skill removed")
	md := filepath.Join(ch, "CLAUDE.md")
	if b, err := os.ReadFile(md); err == nil && hasBlock(string(b)) {
		out := stripBlock(string(b))
		if strings.TrimSpace(out) == "" {
			_ = os.Remove(md)
		} else if err := os.WriteFile(md, []byte(out), 0o644); err != nil {
			return err
		}
		fmt.Fprintln(claudeOut, "✓ CLAUDE.md block removed")
	}
	sp := filepath.Join(ch, "settings.json")
	if st, err := readSettings(sp); err != nil {
		return err
	} else {
		any := false
		for _, h := range ourHooks {
			any = removeHookSpec(st, h) || any
		}
		qb, _ := qBinary()
		for _, r := range boardAllowRules(quoteBin(qb)) {
			removeAllow(st, r)
		}
		if err := writeSettings(sp, st); err != nil {
			return err
		}
		if any {
			fmt.Fprintln(claudeOut, "✓ hooks removed")
		}
	}
	return nil
}

func claudeStatus() error {
	ch, err := claudeHome()
	if err != nil {
		return err
	}
	mark := func(ok bool) string {
		if ok {
			return "✓"
		}
		return "✗"
	}
	h, _ := os.UserHomeDir()
	mcp := false
	if b, err := os.ReadFile(filepath.Join(h, ".claude.json")); err == nil {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			servers, _ := m["mcpServers"].(map[string]any)
			_, mcp = servers["lidless"]
		}
	}
	_, skillErr := os.Stat(filepath.Join(ch, "skills", "lidless", "SKILL.md"))
	st, _ := readSettings(filepath.Join(ch, "settings.json"))
	fmt.Printf("%s MCP server q (user scope)\n", mark(mcp))
	fmt.Printf("%s skill ~/.claude/skills/lidless\n", mark(skillErr == nil))
	fmt.Printf("%s CLAUDE.md block\n", mark(hasBlock(readFileOr(filepath.Join(ch, "CLAUDE.md")))))
	fmt.Printf("%s SessionStart hook (lidless digest --hook)\n", mark(hookInstalled(st)))
	fmt.Printf("%s board-mode guard hooks (lidless guard prompt|tool)\n", mark(hookSpecInstalled(st, promptHook) && hookSpecInstalled(st, toolHook)))
	return nil
}
