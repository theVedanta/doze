package cli

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/theVedanta/lidless/internal/proto"
)

func TestNormalizeRemote(t *testing.T) {
	cases := map[string]string{
		"git@github.com:u/r.git":          "github.com/u/r",
		"https://github.com/u/r.git":      "github.com/u/r",
		"https://user@github.com/u/r":     "github.com/u/r",
		"ssh://git@host.com:2222/u/r.git": "host.com/u/r",
		"git@gitlab.com:group/sub/r":      "gitlab.com/group/sub/r",
		"https://github.com/u/r/":         "github.com/u/r",
	}
	for in, want := range cases {
		if got := normalizeRemote(in); got != want {
			t.Errorf("%s: got %q want %q", in, got, want)
		}
	}
}

func TestParseRunArgs(t *testing.T) {
	cases := []struct {
		args []string
		want runOpts
	}{
		{[]string{"fix it", "--continue", "abc"}, runOpts{prompt: "fix it", cont: "abc"}},
		{[]string{"-p", "demo", "add a README"}, runOpts{prompt: "add a README", project: "demo"}},
		{[]string{"add", "tests", "-d"}, runOpts{prompt: "add tests", detach: true}},
		{[]string{"x", "--project=foo", "--detach"}, runOpts{prompt: "x", project: "foo", detach: true}},
	}
	for _, c := range cases {
		got, err := parseRunArgs(c.args)
		if err != nil || got != c.want {
			t.Errorf("%v: got %+v err %v want %+v", c.args, got, err, c.want)
		}
	}
	if _, err := parseRunArgs([]string{"-p", "demo"}); err == nil {
		t.Error("expected missing prompt error")
	}
}

func render(lines ...string) string {
	var b bytes.Buffer
	r := NewRenderer(&b, false)
	for _, l := range lines {
		r.Line(l)
	}
	return b.String()
}

func TestRenderer(t *testing.T) {
	out := render(
		`{"type":"system","subtype":"hook_started"}`,
		`{"type":"system","subtype":"init","session_id":"s1","model":"opus"}`,
		`{"type":"rate_limit_event"}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Hello"},{"type":"tool_use","name":"Edit","input":{"file_path":"a.go"}},{"type":"tool_use","name":"Bash","input":{"command":"git commit -m x\nmore"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","is_error":true,"content":"boom\nline2"},{"type":"tool_result","content":"ok"}]}}`,
		`{"type":"q_followup","prompt":"again"}`,
		`{"type":"system","subtype":"api_retry"}`,
		`{"type":"result","subtype":"success","is_error":false,"num_turns":3,"duration_ms":4200,"total_cost_usd":0.0123,"permission_denials":[{"tool_name":"Write"}]}`,
		`not json`,
	)
	want := []string{
		"session s1 · model opus",
		"Hello",
		"→ Edit a.go",
		"→ Bash git commit -m x",
		"✗ boom",
		"── follow-up: again",
		"retrying API…",
		"✓ done · 3 turns · $0.0123 · 4s",
		"blocked: Write",
	}
	got := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if strings.Contains(out, "\x1b") {
		t.Error("color leaked")
	}
	if o := render(`{"type":"result","subtype":"error_max_turns","is_error":true,"num_turns":1}`); !strings.HasPrefix(o, "✗ max_turns") {
		t.Errorf("failed result: %q", o)
	}
}

func TestToolTruncate(t *testing.T) {
	long := strings.Repeat("x", 300)
	out := render(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"` + long + `"}}]}}`)
	if n := len([]rune(strings.TrimSpace(out))); n > 100 {
		t.Errorf("len %d", n)
	}
}

func TestFormatTasks(t *testing.T) {
	out := formatTasks([]proto.Task{
		{ID: "a1b2c3", Project: "demo", Status: proto.StatusDone, CostUSD: 0.5, Prompt: "add\na README", ElapsedSec: 65},
		{ID: "d4e5f6", Project: "longer-project", Status: proto.StatusQueued, Prompt: strings.Repeat("p", 80)},
	}, false)
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "ID      PROJECT") {
		t.Fatalf("bad table:\n%s", out)
	}
	if !strings.Contains(lines[1], "done") || !strings.Contains(lines[1], "1m05s") || !strings.Contains(lines[1], "$0.5000") || !strings.HasSuffix(lines[1], "Add") {
		t.Errorf("row1: %q", lines[1])
	}
	if !strings.Contains(lines[2], "…") || !strings.Contains(lines[2], "queued") {
		t.Errorf("row2: %q", lines[2])
	}
	if strings.Index(lines[1], "done") != strings.Index(lines[2], "queued") {
		t.Error("columns misaligned")
	}
}

func TestFmtSec(t *testing.T) {
	for in, want := range map[int64]string{0: "-", 42: "42s", 65: "1m05s", 3600: "1h00m", 3720: "1h02m"} {
		if got := fmtSec(in); got != want {
			t.Errorf("fmtSec(%d)=%q want %q", in, got, want)
		}
	}
}

func TestFinishFollow(t *testing.T) {
	if err := finishFollow(nil, &proto.Task{ID: "x", Status: proto.StatusFailed}, false); !errors.Is(err, ErrSilent) {
		t.Error("failed should exit 1")
	}
	if err := finishFollow(nil, &proto.Task{ID: "x", Status: proto.StatusStopped}, false); !errors.Is(err, ErrSilent) {
		t.Error("stopped should exit 1")
	}
	if err := finishFollow(nil, &proto.Task{ID: "x", Status: proto.StatusDone}, false); err != nil {
		t.Error(err)
	}
	if err := finishFollow(nil, &proto.Task{ID: "x", Status: proto.StatusNeedsInput}, false); err != nil {
		t.Error(err)
	}
}

func fixtureLines(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile("testdata/real-task.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func TestRealTaskCompact(t *testing.T) {
	out := render(fixtureLines(t)...)
	for _, want := range []string{"session 9b3bce98", "→ Bash ls && cat package.json", "✗ This Bash command contains multiple operations",
		"✓ done · 24 turns · $1.2979", "blocked: Bash  python3 - <<'EOF'"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "+0s") || strings.Contains(out, "more lines") {
		t.Error("verbose output leaked into compact")
	}
}

func TestRealTaskVerbose(t *testing.T) {
	var b bytes.Buffer
	r := NewRenderer(&b, false)
	r.Verbose = true
	for _, l := range fixtureLines(t) {
		r.Line(l)
	}
	out := b.String()
	for _, want := range []string{"+0s ", "→ Bash\n    python3 - <<'EOF'\n    p='src/player/index.ts'", "more lines", "blocked: Bash  python3 - <<'EOF'"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(out, "signature") || strings.Contains(out, "CAQSm") {
		t.Error("thinking leaked")
	}
	// every tool result block is capped at 8 lines + the "more lines" marker
	run := 0
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "  ") && !strings.HasPrefix(l, "    ") {
			run++
			if run > 9 {
				t.Fatal("tool result longer than 8 lines + marker")
			}
		} else {
			run = 0
		}
	}
}

func TestFormatCard(t *testing.T) {
	done := &proto.Task{ID: "37cb0d", Project: "demo-app", Status: proto.StatusDone, ElapsedSec: 165, CostUSD: 1.2979, Turns: 24,
		Branch: "lidless/37cb0d", Result: "All **done**.", Commits: 2, Denials: []proto.Denial{{Tool: "Bash", Input: "python3 - <<'EOF'"}}}
	out := formatCard(done, []string{"abc1 feat: a", "def2 feat: b"}, "", false, true)
	for _, want := range []string{"37cb0d · demo-app · done · 2m45s · $1.30 · 24 turns · lidless/37cb0d", "All **done**.",
		"blocked: Bash  python3 - <<'EOF'", "  abc1 feat: a", "next: lidless pull 37cb0d  ·  lidless diff 37cb0d"} {
		if !strings.Contains(out, want) {
			t.Errorf("done card missing %q:\n%s", want, out)
		}
	}
	if sum := formatCard(done, nil, "", false, false); strings.Contains(sum, "All **done**") {
		t.Error("summary must not repeat the result")
	}
	ni := &proto.Task{ID: "a", Project: "p", Status: proto.StatusNeedsInput, Result: "Did it.\n\nWhich file?"}
	if out := formatCard(ni, nil, "", false, false); !strings.Contains(out, "needs input: Which file?") || !strings.Contains(out, `next: lidless "<answer>" --continue a`) {
		t.Errorf("needs_input:\n%s", out)
	}
	f := &proto.Task{ID: "b", Project: "p", Status: proto.StatusFailed, Error: "claude exited: boom\nmore"}
	out = formatCard(f, nil, "l1\nl2", false, false)
	if !strings.Contains(out, "failed: claude exited: boom") || !strings.Contains(out, "  l2") || !strings.Contains(out, "next: lidless logs b") {
		t.Errorf("failed:\n%s", out)
	}
	if out := formatCard(&proto.Task{ID: "c", Project: "p", Status: proto.StatusStopped}, nil, "", false, false); !strings.Contains(out, "stopped by you") {
		t.Errorf("stopped:\n%s", out)
	}
}

func TestTaskBranchUsesStoredBranch(t *testing.T) {
	if got := TaskBranch(&proto.Task{ID: "abc", Branch: "agent/abc"}); got != "agent/abc" {
		t.Fatalf("got %q", got)
	}
	if got := TaskBranch(&proto.Task{ID: "abc"}); got != "lidless/abc" {
		t.Fatalf("fallback %q", got)
	}
}
