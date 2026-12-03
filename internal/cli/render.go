package cli

import (
	"encoding/json"
	"fmt"
	"github.com/theVedanta/lidless/internal/proto"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	cReset  = "\x1b[0m"
	cDim    = "\x1b[2m"
	cBold   = "\x1b[1m"
	cRed    = "\x1b[31m"
	cGreen  = "\x1b[32m"
	cYellow = "\x1b[33m"
)

func isTTY(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func colorEnabled() bool {
	return isTTY(os.Stdout) && os.Getenv("NO_COLOR") == ""
}

func paint(on bool, code, s string) string {
	if !on || s == "" {
		return s
	}
	return code + s + cReset
}

func truncate(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}

// Renderer turns stream-json lines into terse terminal output.
type Renderer struct {
	W     io.Writer
	Color bool
	Width int // max width of one-line items (default 100)
	// Verbose prints full Bash commands, tool results (first 8 lines) and relative
	// timestamps; thinking blocks are always skipped.
	Verbose bool

	t0     time.Time // first timestamp seen (verbose)
	prefix string    // pending "+12s " stamp for the next printed line
}

func NewRenderer(w io.Writer, color bool) *Renderer {
	return &Renderer{W: w, Color: color, Width: 100}
}

type contentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Name      string          `json:"name"`
	Input     map[string]any  `json:"input"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	ToolUseID string          `json:"tool_use_id"`
}

type streamEvent struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	SessionID string `json:"session_id"`
	Model     string `json:"model"`
	Timestamp string `json:"timestamp"`
	Prompt    string `json:"prompt"`
	Message   struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	Result            string  `json:"result"`
	IsError           bool    `json:"is_error"`
	NumTurns          int     `json:"num_turns"`
	DurationMS        float64 `json:"duration_ms"`
	TotalCostUSD      float64 `json:"total_cost_usd"`
	PermissionDenials []struct {
		ToolName  string         `json:"tool_name"`
		ToolInput map[string]any `json:"tool_input"`
	} `json:"permission_denials"`
}

func (r *Renderer) width() int {
	if r.Width <= 0 {
		return 100
	}
	return r.Width
}

// Line renders one raw stream-json line. Unknown/noisy lines are skipped.
func (r *Renderer) Line(line string) {
	line = strings.TrimSpace(line)
	if line == "" || line[0] != '{' {
		return
	}
	var ev streamEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return
	}
	r.stamp(ev.Timestamp)
	switch ev.Type {
	case "system":
		switch ev.Subtype {
		case "init":
			r.println(paint(r.Color, cDim, fmt.Sprintf("session %s · model %s", ev.SessionID, ev.Model)))
		case "api_retry":
			r.println(paint(r.Color, cDim, "retrying API…"))
		}
	case "q_followup":
		r.println(paint(r.Color, cDim, "── follow-up: "+truncate(ev.Prompt, r.width())))
	case "assistant":
		for _, b := range parseBlocks(ev.Message.Content) {
			switch b.Type {
			case "text":
				if t := strings.TrimSpace(b.Text); t != "" {
					r.println(t)
				}
			case "tool_use":
				if r.Verbose {
					r.println(paint(r.Color, cDim, "→ "+b.Name+toolArgVerbose(b)))
					continue
				}
				r.println(paint(r.Color, cDim, truncate("→ "+b.Name+toolArg(b), r.width())))
			}
		}
	case "user":
		for _, b := range parseBlocks(ev.Message.Content) {
			if b.Type != "tool_result" {
				continue
			}
			text := strings.TrimSpace(blockText(b.Content))
			switch {
			case b.IsError && !r.Verbose:
				r.println(paint(r.Color, cRed, truncate("  ✗ "+firstLine(text), r.width())))
			case r.Verbose:
				col := cDim
				if b.IsError {
					col = cRed
				}
				lines := strings.Split(text, "\n")
				if text == "" {
					lines = []string{"(no output)"}
				}
				for i, l := range lines {
					if i == 8 {
						r.println(paint(r.Color, col, fmt.Sprintf("  … %d more lines", len(lines)-8)))
						break
					}
					mark := "  "
					if i == 0 && b.IsError {
						mark = "✗ "
					}
					r.println(paint(r.Color, col, "  "+mark+l))
				}
			}
		}
	case "result":
		ok := !ev.IsError && (ev.Subtype == "" || ev.Subtype == "success")
		mark, col, label := "✓", cGreen, "done"
		if !ok {
			mark, col, label = "✗", cRed, "failed"
			if ev.Subtype != "" && ev.Subtype != "success" {
				label = strings.TrimPrefix(ev.Subtype, "error_")
			}
		}
		dur := fmt.Sprintf("%.0fs", ev.DurationMS/1000)
		r.println(paint(r.Color, col, fmt.Sprintf("%s %s", mark, label)) +
			fmt.Sprintf(" · %d turns · $%.4f · %s", ev.NumTurns, ev.TotalCostUSD, dur))
		for _, d := range ev.PermissionDenials {
			r.println(paint(r.Color, cYellow, blockedLine(d.ToolName, proto.SummarizeInput(d.ToolInput))))
		}
	}
}

// blockedLine renders one permission denial: "blocked: Bash  python3 - <<'EOF'".
func blockedLine(tool, input string) string {
	if input == "" {
		return "blocked: " + tool
	}
	return "blocked: " + tool + "  " + input
}

// stamp records the event time; in verbose mode the next printed line gets "+12s ".
func (r *Renderer) stamp(ts string) {
	r.prefix = ""
	if !r.Verbose || ts == "" {
		return
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return
	}
	if r.t0.IsZero() {
		r.t0 = t
	}
	r.prefix = paint(r.Color, cDim, fmt.Sprintf("+%ds ", int(t.Sub(r.t0).Seconds())))
}

func (r *Renderer) println(s string) {
	fmt.Fprintln(r.W, r.prefix+s)
	r.prefix = ""
}

// toolArgVerbose is the full argument: a multi-line command is indented below the tool name.
func toolArgVerbose(b contentBlock) string {
	if c, ok := b.Input["command"].(string); ok && strings.TrimSpace(c) != "" {
		c = strings.TrimRight(c, "\n")
		if !strings.Contains(c, "\n") {
			return " " + c
		}
		return "\n    " + strings.ReplaceAll(c, "\n", "\n    ")
	}
	return toolArg(b)
}

func parseBlocks(raw json.RawMessage) []contentBlock {
	if len(raw) == 0 {
		return nil
	}
	var blocks []contentBlock
	if json.Unmarshal(raw, &blocks) == nil {
		return blocks
	}
	var s string
	if json.Unmarshal(raw, &s) == nil && s != "" {
		return []contentBlock{{Type: "text", Text: s}}
	}
	return nil
}

func blockText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []contentBlock
	if json.Unmarshal(raw, &parts) == nil {
		var out []string
		for _, p := range parts {
			if p.Text != "" {
				out = append(out, p.Text)
			}
		}
		return strings.Join(out, "\n")
	}
	return ""
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

func toolArg(b contentBlock) string {
	for _, k := range []string{"file_path", "path", "command", "pattern", "url", "query", "description"} {
		if v, ok := b.Input[k].(string); ok && v != "" {
			return " " + firstLine(v)
		}
	}
	return ""
}
