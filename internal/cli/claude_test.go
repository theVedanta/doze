package cli

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

func TestBlockIdempotentAndStrip(t *testing.T) {
	orig := "# mine\n\nsome rules\n"
	a := upsertBlock(orig)
	if b := upsertBlock(a); b != a {
		t.Errorf("not idempotent:\n%q\n%q", a, b)
	}
	if strings.Count(a, claudeMDBegin) != 1 || !strings.HasPrefix(a, orig) {
		t.Errorf("bad block: %q", a)
	}
	if got := stripBlock(a); got != orig {
		t.Errorf("strip = %q want %q", got, orig)
	}
	// block mid-file survives edits around it
	mid := "top\n\n" + claudeMDBlock + "\n\nbottom\n"
	if got := stripBlock(mid); strings.Contains(got, "lidless:begin") || !strings.Contains(got, "top") || !strings.Contains(got, "bottom") {
		t.Errorf("mid strip = %q", got)
	}
	if stripBlock(upsertBlock("")) != "" {
		t.Error("empty file should strip back to empty")
	}
}

func TestHookMergePreservesOthers(t *testing.T) {
	st := map[string]any{
		"theme": "dark",
		"hooks": map[string]any{
			"SessionStart": []any{map[string]any{"matcher": "startup", "hooks": []any{map[string]any{"type": "command", "command": "echo hi"}}}},
			"PreToolUse":   []any{map[string]any{"matcher": "Bash", "hooks": []any{map[string]any{"type": "command", "command": "guard"}}}},
		},
	}
	mergeHook(st, "/bin/q digest --hook")
	mergeHook(st, "/other/q digest --hook") // refresh, not duplicate
	groups := st["hooks"].(map[string]any)["SessionStart"].([]any)
	if len(groups) != 2 || !hookInstalled(st) {
		t.Fatalf("groups = %v", groups)
	}
	if st["hooks"].(map[string]any)["PreToolUse"] == nil || st["theme"] != "dark" {
		t.Error("clobbered other settings")
	}
	if !removeHook(st) {
		t.Fatal("hook not found")
	}
	left := st["hooks"].(map[string]any)["SessionStart"].([]any)
	if len(left) != 1 || left[0].(map[string]any)["matcher"] != "startup" {
		t.Errorf("remaining = %v", left)
	}
	// only-ours settings collapse completely
	only := map[string]any{}
	mergeHook(only, "lidless digest --hook")
	removeHook(only)
	if _, ok := only["hooks"]; ok {
		t.Errorf("empty hooks left behind: %v", only)
	}
}

func TestInstallUninstallWithFakeHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	ch := filepath.Join(home, ".claude")
	os.MkdirAll(ch, 0o755)
	os.WriteFile(filepath.Join(ch, "CLAUDE.md"), []byte("keep me\n"), 0o644)
	os.WriteFile(filepath.Join(ch, "settings.json"), []byte(`{"model":"x","hooks":{"Stop":[{"hooks":[{"type":"command","command":"say done"}]}]}}`), 0o644)

	var calls [][]string
	oldRun, oldQ := claudeRun, qBinary
	claudeRun = func(args ...string) (string, error) { calls = append(calls, args); return "", nil }
	qBinary = func() (string, error) { return "/opt/q", nil }
	defer func() { claudeRun, qBinary = oldRun, oldQ }()
	// make LookPath("claude") succeed
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	for i := 0; i < 2; i++ { // twice: idempotent
		if err := claudeInstall(); err != nil {
			t.Fatal(err)
		}
	}
	last := calls[len(calls)-1]
	if strings.Join(last, " ") != "mcp add --scope user lidless -- /opt/q mcp" {
		t.Errorf("mcp add args = %v", last)
	}
	md := readFileOr(filepath.Join(ch, "CLAUDE.md"))
	if strings.Count(md, claudeMDBegin) != 1 || !strings.HasPrefix(md, "keep me") {
		t.Errorf("CLAUDE.md = %q", md)
	}
	if readFileOr(filepath.Join(ch, "skills", "lidless", "SKILL.md")) != skillText {
		t.Error("skill not installed")
	}
	st, _ := readSettings(filepath.Join(ch, "settings.json"))
	if !hookInstalled(st) || st["model"] != "x" || st["hooks"].(map[string]any)["Stop"] == nil {
		t.Errorf("settings = %v", st)
	}
	if err := claudeUninstall(); err != nil {
		t.Fatal(err)
	}
	if readFileOr(filepath.Join(ch, "CLAUDE.md")) != "keep me\n" {
		t.Errorf("CLAUDE.md after uninstall = %q", readFileOr(filepath.Join(ch, "CLAUDE.md")))
	}
	if _, err := os.Stat(filepath.Join(ch, "skills", "lidless")); err == nil {
		t.Error("skill dir remains")
	}
	st, _ = readSettings(filepath.Join(ch, "settings.json"))
	if hookInstalled(st) || st["hooks"].(map[string]any)["Stop"] == nil {
		t.Errorf("settings after uninstall = %v", st)
	}
}

func TestConfigPushExcludesUno(t *testing.T) {
	ch := t.TempDir()
	os.MkdirAll(filepath.Join(ch, "skills", "lidless"), 0o755)
	os.MkdirAll(filepath.Join(ch, "skills", "other"), 0o755)
	os.WriteFile(filepath.Join(ch, "skills", "lidless", "SKILL.md"), []byte("uno"), 0o644)
	os.WriteFile(filepath.Join(ch, "skills", "other", "SKILL.md"), []byte("other"), 0o644)
	os.WriteFile(filepath.Join(ch, "CLAUDE.md"), []byte(upsertBlock("my rules\n")), 0o644)
	var buf bytes.Buffer
	if _, err := buildTar(&buf, ch); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&buf)
	var names []string
	var md string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		names = append(names, h.Name)
		if h.Name == "CLAUDE.md" {
			b, _ := io.ReadAll(tr)
			md = string(b)
		}
	}
	for _, n := range names {
		if strings.Contains(n, "skills/lidless") {
			t.Errorf("uno skill pushed: %s", n)
		}
	}
	if md != "my rules\n" {
		t.Errorf("CLAUDE.md pushed as %q", md)
	}
	if !strings.Contains(strings.Join(names, " "), "skills/other/SKILL.md") {
		t.Error("other skills dropped")
	}
	sub := filterSettings(map[string]any{"model": "m", "hooks": map[string]any{"SessionStart": []any{}}})
	if _, ok := sub["hooks"]; ok {
		t.Error("hooks must never be pushed")
	}
}

func TestHookDigestText(t *testing.T) {
	if hookDigestText(nil) != "" {
		t.Error("no lines must print nothing")
	}
	got := hookDigestText([]string{"a", "b"})
	if got != "board, while you were away:\na\nb\n" {
		t.Errorf("got %q", got)
	}
	long := hookDigestText([]string{"1", "2", "3", "4", "5", "6"})
	if n := strings.Count(long, "\n"); n != 5 || !strings.Contains(long, "+3 more") {
		t.Errorf("long = %q", long)
	}
}

func TestLastSeenRoundTrip(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	def := time.Unix(1000, 0)
	if !readLastSeen(def).Equal(def) {
		t.Error("default expected")
	}
	now := time.Now().Truncate(time.Second)
	writeLastSeen(now)
	if !readLastSeen(def).Equal(now) {
		t.Error("round trip failed")
	}
	_ = proto.Version
}
