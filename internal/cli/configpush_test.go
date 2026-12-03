package cli

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
)

func TestFilterSettings(t *testing.T) {
	src := map[string]any{
		"model": "opus", "theme": "dark", "voice": map[string]any{}, "voiceEnabled": true,
		"hooks": map[string]any{"Stop": "/Users/x/bin"}, "permissions": map[string]any{},
		"enabledPlugins": map[string]any{
			"vercel@claude-plugins-official":     true,
			"swift-lsp@claude-plugins-official":  true,
			"clangd-lsp@claude-plugins-official": true,
		},
		"extraKnownMarketplaces": map[string]any{
			"cf":   map[string]any{"source": map[string]any{"source": "github", "repo": "cloudflare/skills"}},
			"path": map[string]any{"source": map[string]any{"source": "directory", "path": "/x"}},
		},
	}
	known := map[string]any{"claude-plugins-official": map[string]any{"source": map[string]any{"source": "github", "repo": "anthropics/claude-plugins-official"}}}
	got := filterSettings(src)
	for _, bad := range []string{"theme", "voice", "voiceEnabled", "hooks", "permissions"} {
		if _, ok := got[bad]; ok {
			t.Errorf("%s leaked", bad)
		}
	}
	if got["model"] != "opus" {
		t.Error("model missing")
	}
	if ids := enabledPluginIDs(got); !reflect.DeepEqual(ids, []string{"vercel@claude-plugins-official"}) {
		t.Errorf("plugins = %v", ids)
	}
	if r := marketplaceRepos(got, known); !reflect.DeepEqual(r, []string{"anthropics/claude-plugins-official", "cloudflare/skills"}) {
		t.Errorf("repos = %v", r)
	}
}

func TestBuildTarFollowsSymlinksAndSkips(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "agents", "foo")
	os.MkdirAll(shared, 0o755)
	os.WriteFile(filepath.Join(shared, "SKILL.md"), []byte("hi"), 0o644)
	os.MkdirAll(filepath.Join(shared, ".git"), 0o755)
	os.WriteFile(filepath.Join(shared, ".git", "x"), []byte("x"), 0o644)
	cd := filepath.Join(root, ".claude")
	os.MkdirAll(filepath.Join(cd, "skills", "synced"), 0o755)
	os.WriteFile(filepath.Join(cd, "skills", "synced", "no.md"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(cd, "skills", ".DS_Store"), []byte("x"), 0o644)
	os.Symlink(shared, filepath.Join(cd, "skills", "foo"))
	os.Symlink(filepath.Join(root, "missing"), filepath.Join(cd, "skills", "dangling"))
	os.WriteFile(filepath.Join(cd, "CLAUDE.md"), []byte("rules"), 0o644)
	os.WriteFile(filepath.Join(cd, "settings.json"), []byte("{}"), 0o644)

	var buf bytes.Buffer
	st, err := buildTar(&buf, cd)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	tr := tar.NewReader(&buf)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	sort.Strings(names)
	want := []string{"CLAUDE.md", "skills/", "skills/foo/", "skills/foo/SKILL.md"}
	if !reflect.DeepEqual(names, want) {
		t.Errorf("names = %v, want %v", names, want)
	}
	if st.Skills != 1 || st.Files != 2 {
		t.Errorf("stats = %+v", st)
	}
}

func TestSudoDenied(t *testing.T) {
	if !sudoDenied("sudo: a password is required") || sudoDenied("scp: no such file") {
		t.Error("sudoDenied misclassifies")
	}
}
