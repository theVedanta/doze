package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultsAndPrompt(t *testing.T) {
	for _, s := range []string{"Bash(jj *)", "Bash(gh *)"} {
		if !strings.Contains(DefaultAllowedTools, s) {
			t.Errorf("missing %s", s)
		}
	}
	if !strings.Contains(appendPrompt, "no .jj") {
		t.Error("appendix lacks plain-git note")
	}
}

func TestReloadConfig(t *testing.T) {
	dir := t.TempDir()
	d := &Daemon{dir: dir, cfg: Config{MaxConcurrent: 2, AllowedTools: "Read"}}
	d.reloadConfig() // no file: unchanged
	if d.config().AllowedTools != "Read" {
		t.Fatal("changed without a file")
	}
	os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"allowed_tools":"Read,Bash(jj *)"}`), 0o600)
	d.reloadConfig()
	if d.config().AllowedTools != "Read,Bash(jj *)" {
		t.Fatalf("not reloaded: %q", d.config().AllowedTools)
	}
	os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{bad`), 0o600)
	d.reloadConfig() // invalid: keep
	if d.config().AllowedTools != "Read,Bash(jj *)" {
		t.Fatal("invalid config replaced good one")
	}
}
