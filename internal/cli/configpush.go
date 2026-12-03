package cli

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/your-org/lidless/internal/daemon"
	"github.com/your-org/lidless/internal/remote"
)

const boardClaude = remote.BoardHome + "/.local/bin/claude"

// pushPaths are the entries of ~/.claude mirrored to the board.
var pushPaths = []string{"CLAUDE.md", "agent-docs", "skills", ".i-have-adhd-always"}

// settingsKeys is the whitelist of settings.json keys that are pushed.
// hooks, theme, voice*, permissions and anything else stay laptop-only.
var settingsKeys = []string{"model", "effortLevel", "alwaysThinkingEnabled", "attribution",
	"includeCoAuthoredBy", "modelSettings", "extraKnownMarketplaces", "enabledPlugins"}

// skipPlugin reports whether a plugin id is laptop-only (language servers).
func skipPlugin(id string) bool {
	return strings.Contains(id, "-lsp@") || strings.HasSuffix(id, "-lsp")
}

// filterSettings returns the pushable subset of a laptop settings.json.
func filterSettings(src map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range settingsKeys {
		v, ok := src[k]
		if !ok {
			continue
		}
		if k == "enabledPlugins" {
			m, _ := v.(map[string]any)
			f := map[string]any{}
			for id, on := range m {
				if !skipPlugin(id) {
					f[id] = on
				}
			}
			v = f
		}
		out[k] = v
	}
	return out
}

// githubRepo extracts the owner/repo of a {"source":{"source":"github","repo":...}} entry.
func githubRepo(v any) string {
	e, _ := v.(map[string]any)
	src, _ := e["source"].(map[string]any)
	if s, _ := src["source"].(string); s == "github" {
		r, _ := src["repo"].(string)
		return r
	}
	return ""
}

// marketplaceRepos lists the github owner/repo marketplaces the board needs, sorted:
// extraKnownMarketplaces plus, from the laptop's known_marketplaces.json, any marketplace
// that an enabled plugin ("name@marketplace") refers to.
func marketplaceRepos(settings, known map[string]any) []string {
	extra, _ := settings["extraKnownMarketplaces"].(map[string]any)
	set := map[string]bool{}
	for _, v := range extra {
		if r := githubRepo(v); r != "" {
			set[r] = true
		}
	}
	for _, id := range enabledPluginIDs(settings) {
		i := strings.LastIndex(id, "@")
		if i < 0 {
			continue
		}
		name := id[i+1:]
		if _, ok := extra[name]; ok {
			continue
		}
		if r := githubRepo(known[name]); r != "" {
			set[r] = true
		}
	}
	repos := make([]string, 0, len(set))
	for r := range set {
		repos = append(repos, r)
	}
	sort.Strings(repos)
	return repos
}

// enabledPluginIDs lists plugin ids whose value is true, sorted.
func enabledPluginIDs(settings map[string]any) []string {
	m, _ := settings["enabledPlugins"].(map[string]any)
	var ids []string
	for id, on := range m {
		if b, _ := on.(bool); b {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// tarSkip reports whether a path (slash-separated, relative to ~/.claude) is excluded.
func tarSkip(rel string) bool {
	if rel == "skills/synced" || strings.HasPrefix(rel, "skills/synced/") {
		return true
	}
	// the lidless-managed skill must not reach the board (the board agent must not recurse)
	if rel == "skills/lidless" || strings.HasPrefix(rel, "skills/lidless/") {
		return true
	}
	for _, p := range strings.Split(rel, "/") {
		if p == ".DS_Store" || p == ".git" {
			return true
		}
	}
	return false
}

type tarStats struct {
	Files, Skills int
	Bytes         int64
}

// buildTar writes the pushed subset of claudeDir to w, following symlinks.
func buildTar(w io.Writer, claudeDir string) (tarStats, error) {
	tw := tar.NewWriter(w)
	var st tarStats
	for _, name := range pushPaths {
		if err := addTree(tw, claudeDir, name, &st, 0); err != nil {
			return st, err
		}
	}
	if ents, err := os.ReadDir(filepath.Join(claudeDir, "skills")); err == nil {
		for _, e := range ents {
			rel := "skills/" + e.Name()
			if tarSkip(rel) {
				continue
			}
			if fi, err := os.Stat(filepath.Join(claudeDir, rel)); err == nil && fi.IsDir() {
				st.Skills++
			}
		}
	}
	return st, tw.Close()
}

func addTree(tw *tar.Writer, root, rel string, st *tarStats, depth int) error {
	if tarSkip(rel) || depth > 24 { // depth guard against symlink cycles
		return nil
	}
	full := filepath.Join(root, filepath.FromSlash(rel))
	fi, err := os.Stat(full) // follows symlinks
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil // absent or dangling link
		}
		return err
	}
	switch {
	case fi.IsDir():
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: rel + "/", Mode: 0o755, ModTime: fi.ModTime()}); err != nil {
			return err
		}
		ents, err := os.ReadDir(full)
		if err != nil {
			return err
		}
		for _, e := range ents {
			if err := addTree(tw, root, rel+"/"+e.Name(), st, depth+1); err != nil {
				return err
			}
		}
	case fi.Mode().IsRegular():
		if rel == "CLAUDE.md" { // strip the lidless-managed block before sending
			raw, err := os.ReadFile(full)
			if err != nil {
				return err
			}
			data := []byte(stripBlock(string(raw)))
			if err := tw.WriteHeader(&tar.Header{Name: rel, Size: int64(len(data)), Mode: 0o644, ModTime: fi.ModTime()}); err != nil {
				return err
			}
			if _, err := tw.Write(data); err != nil {
				return err
			}
			st.Files++
			st.Bytes += int64(len(data))
			return nil
		}
		f, err := os.Open(full)
		if err != nil {
			return err
		}
		defer f.Close()
		mode := int64(0o644)
		if fi.Mode()&0o111 != 0 {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: rel, Size: fi.Size(), Mode: mode, ModTime: fi.ModTime()}); err != nil {
			return err
		}
		n, err := io.Copy(tw, f)
		if err != nil {
			return err
		}
		st.Files++
		st.Bytes += n
	}
	return nil
}

// mergeSettingsPy merges the subset JSON on stdin into ~/.claude/settings.json,
// preserving everything the board already has (sandbox, env, ...).
const mergeSettingsPy = `import json, os, sys
p = os.path.expanduser("~/.claude/settings.json")
try:
    d = json.load(open(p))
except Exception:
    d = {}
d.update(json.load(sys.stdin))
os.makedirs(os.path.dirname(p), exist_ok=True)
json.dump(d, open(p, "w"), indent=2)
`

// mergeConfigPy unions the default allowed_tools (stdin) into ~/.lidless/config.json: existing
// entries keep their order, missing defaults are appended. Prints the number added.
const mergeConfigPy = `import json, os, sys
p = os.path.expanduser("~/.lidless/config.json")
try:
    d = json.load(open(p))
except Exception:
    d = {}
have = [x for x in (d.get("allowed_tools") or "").split(",") if x]
add = [x for x in sys.stdin.read().strip().split(",") if x and x not in have]
if add:
    d["allowed_tools"] = ",".join(have + add)
    json.dump(d, open(p, "w"), indent=2)
print(len(add))
`

func sq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

type checklist struct {
	failed int
	color  bool
}

func (c *checklist) ok(name, detail string) {
	if detail != "" {
		detail = " (" + detail + ")"
	}
	fmt.Println(paint(c.color, cGreen, "✓ "+name) + detail)
}

func (c *checklist) skip(name, note string) {
	if note != "" {
		note = " (" + note + ")"
	}
	fmt.Println(paint(c.color, cDim, "· "+name+note))
}

func (c *checklist) fail(name, reason string) {
	c.failed++
	fmt.Println(paint(c.color, cRed, "✗ "+name+": "+reason))
}

func firstErrLine(out string, err error) string {
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return l
		}
	}
	if err != nil {
		return err.Error()
	}
	return "unknown error"
}

// board runs a shell command on the board as the lidless user.
func board(cfg *remote.Config, stdin io.Reader, script string) (string, error) {
	cmd := remote.SSH(cfg.User, cfg.Host, false, script)
	cmd.Stdin = stdin
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func cmdConfigPush(args []string) error {
	fs := flag.NewFlagSet("config push", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "print what would be sent")
	toolsOnly := fs.Bool("tools-only", false, "only install board tools and update allowed_tools")
	if _, err := parseFlags(fs, args); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	claudeDir := filepath.Join(home, ".claude")

	var settings map[string]any
	if b, err := os.ReadFile(filepath.Join(claudeDir, "settings.json")); err == nil {
		if err := json.Unmarshal(b, &settings); err != nil {
			return fmt.Errorf("parse %s: %w", filepath.Join(claudeDir, "settings.json"), err)
		}
	}
	subset := filterSettings(settings)
	subJSON, _ := json.MarshalIndent(subset, "", "  ")
	var known map[string]any
	if b, err := os.ReadFile(filepath.Join(claudeDir, "plugins", "known_marketplaces.json")); err == nil {
		_ = json.Unmarshal(b, &known)
	}
	repos := marketplaceRepos(subset, known)
	plugins := enabledPluginIDs(subset)

	c := &checklist{color: colorEnabled()}
	if *dry {
		var buf bytes.Buffer
		st, err := buildTar(&buf, claudeDir)
		if err != nil {
			return err
		}
		fmt.Printf("files:    %d skills, %d files, %s (from %s)\n", st.Skills, st.Files, humanSize(st.Bytes), claudeDir)
		fmt.Printf("settings: merge into board ~/.claude/settings.json (sandbox, env kept):\n%s\n", indent(string(subJSON), "  "))
		fmt.Printf("plugins:  marketplaces %v\n          install %v\n", repos, plugins)
		fmt.Println("tools:    install into ~/.local on the board if missing:", toolNames())
		fmt.Println("daemon:   union into allowed_tools:", daemon.DefaultAllowedTools)
		return nil
	}

	cfg, err := load()
	if err != nil {
		return err
	}

	if !*toolsOnly {
		// 1. files
		var buf bytes.Buffer
		st, err := buildTar(&buf, claudeDir)
		if err != nil {
			c.fail("files", err.Error())
		} else {
			script := "mkdir -p ~/.claude && " + "rm -rf ~/.claude/skills && tar -xf - -C ~/.claude"
			if out, err := board(cfg, &buf, script); err != nil {
				c.fail("files", firstErrLine(out, err))
			} else {
				c.ok("files", fmt.Sprintf("%d skills, %d files, %s", st.Skills, st.Files, humanSize(st.Bytes)))
			}
		}

		// 2. settings
		if len(subset) == 0 {
			c.skip("settings", "nothing to push")
		} else if out, err := board(cfg, bytes.NewReader(subJSON), "python3 -c "+sq(mergeSettingsPy)); err != nil {
			c.fail("settings", firstErrLine(out, err))
		} else {
			keys := make([]string, 0, len(subset))
			for k := range subset {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			c.ok("settings", strings.Join(keys, ", "))
		}

		// 3. plugins
		for _, r := range repos {
			out, err := board(cfg, nil, "timeout 120 "+boardClaude+" plugin marketplace add "+sq(r)+" </dev/null 2>&1")
			switch {
			case err == nil || strings.Contains(strings.ToLower(out), "already"):
				c.ok("marketplace "+r, "")
			default:
				c.fail("marketplace "+r, firstErrLine(out, err))
			}
		}
		for _, id := range plugins {
			out, err := board(cfg, nil, "timeout 120 "+boardClaude+" plugin install "+sq(id)+" --scope user --yes </dev/null 2>&1")
			if err != nil && !strings.Contains(strings.ToLower(out), "already") {
				c.fail("plugin "+id, firstErrLine(out, err))
			} else {
				c.ok("plugin "+id, "")
			}
		}

	}

	// 4. tools
	installTools(cfg, c)

	// 5. daemon allowlist
	if out, err := board(cfg, strings.NewReader(daemon.DefaultAllowedTools), "python3 -c "+sq(mergeConfigPy)); err != nil {
		c.fail("daemon allowed_tools", firstErrLine(out, err))
	} else if lastLine(out) == "0" {
		c.ok("daemon allowed_tools", "already up to date")
	} else {
		c.ok("daemon allowed_tools", lastLine(out)+" entries added; applies on the next task")
	}

	if c.failed > 0 {
		return fmt.Errorf("%d step(s) failed", c.failed)
	}
	return nil
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "\n"); i >= 0 {
		return strings.TrimSpace(s[i+1:])
	}
	return s
}

func indent(s, p string) string {
	return p + strings.ReplaceAll(s, "\n", "\n"+p)
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}
