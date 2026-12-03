package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGuard(t *testing.T) {
	home := t.TempDir()
	old := guardTempDirs
	guardTempDirs = nil // the test repo itself lives in a temp dir
	t.Cleanup(func() { guardTempDirs = old })
	t.Setenv("HOME", home)
	repo := filepath.Join(home, "dev", "app")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(home, "notes")
	_ = os.MkdirAll(plain, 0o755)

	edit := func(sess, cwd, file string) bool {
		return guardTool(hookInput{SessionID: sess, Cwd: cwd, ToolName: "Edit", ToolInput: map[string]any{"file_path": file}}) != nil
	}
	if !edit("s1", repo, filepath.Join(repo, "src", "new", "a.ts")) {
		t.Error("edit in repo (new subdir) should be denied")
	}
	if !edit("s1", repo, "README.md") {
		t.Error("relative path in repo should be denied")
	}
	if edit("s1", repo, filepath.Join(plain, "x.md")) {
		t.Error("edit outside any repo should be allowed")
	}
	if edit("s1", repo, filepath.Join(home, ".claude", "skills", "x.md")) {
		t.Error("~/.claude should be exempt")
	}

	if out := guardPrompt(hookInput{SessionID: "s1", Cwd: plain, Prompt: "hi"}); out != nil {
		t.Error("no context outside a repo")
	}
	if out := guardPrompt(hookInput{SessionID: "s1", Cwd: repo, Prompt: "add a test"}); out == nil {
		t.Error("board context expected in repo")
	}

	guardPrompt(hookInput{SessionID: "s1", Cwd: repo, Prompt: "do it locally please"})
	if edit("s1", repo, filepath.Join(repo, "a.go")) {
		t.Error("local mode should allow edits")
	}
	if !edit("s2", repo, filepath.Join(repo, "a.go")) {
		t.Error("local mode is per session")
	}
	guardPrompt(hookInput{SessionID: "s1", Cwd: repo, Prompt: "can claude on the board not run multiple threads?"})
	if edit("s1", repo, filepath.Join(repo, "a.go")) {
		t.Error("a question mentioning 'on the board' must not leave local mode")
	}
	guardPrompt(hookInput{SessionID: "s1", Cwd: repo, Prompt: "ok, switch back to the board"})
	if !edit("s1", repo, filepath.Join(repo, "a.go")) {
		t.Error("'switch back to the board' should switch back to board mode")
	}
	if sessionFile("../../etc/passwd") != filepath.Join(home, ".lidless", "guard", "etcpasswd.local") {
		t.Error("session id must be sanitized")
	}
}
