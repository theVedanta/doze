package daemon

import (
	"encoding/json"
	"strings"

	"github.com/theVedanta/lidless/internal/proto"
)

// streamEvent is the subset of claude's stream-json events lidless cares about.
type streamEvent struct {
	Type              string  `json:"type"`
	Subtype           string  `json:"subtype"`
	SessionID         string  `json:"session_id"`
	TotalCostUSD      float64 `json:"total_cost_usd"`
	NumTurns          int     `json:"num_turns"`
	Result            string  `json:"result"`
	IsError           bool    `json:"is_error"`
	PermissionDenials []struct {
		ToolName  string         `json:"tool_name"`
		ToolInput map[string]any `json:"tool_input"`
	} `json:"permission_denials"`
}

// denials converts permission_denials to one-line summaries.
func (e streamEvent) denials() []proto.Denial {
	var out []proto.Denial
	for _, d := range e.PermissionDenials {
		out = append(out, proto.Denial{Tool: d.ToolName, Input: summarizeInput(d.ToolInput)})
	}
	return out
}

func summarizeInput(in map[string]any) string { return proto.SummarizeInput(in) }

func parseStreamLine(line []byte) (streamEvent, bool) {
	var ev streamEvent
	if len(line) == 0 || line[0] != '{' {
		return ev, false
	}
	if err := json.Unmarshal(line, &ev); err != nil {
		return ev, false
	}
	return ev, ev.Type != ""
}

// isFailure reports whether a result event is an error (is_error or error_* subtype).
func (e streamEvent) isFailure() bool {
	return e.IsError || strings.HasPrefix(e.Subtype, "error")
}

// needsInput is the heuristic: the last non-empty line of the result ends with a
// question mark, or the result subtype says the run is waiting for input. Permission
// denials alone do not count: the agent usually worked around them.
func (e streamEvent) needsInput() bool {
	if e.isFailure() {
		return false
	}
	if strings.Contains(e.Subtype, "input") {
		return true
	}
	lines := strings.Split(strings.TrimSpace(e.Result), "\n")
	return strings.HasSuffix(strings.TrimSpace(lines[len(lines)-1]), "?")
}

// runState accumulates what a single claude run reports.
type runState struct {
	SessionID string
	Result    *streamEvent
}

// feed ingests one log line. It returns true when a session id was first learned.
func (r *runState) feed(line []byte) (newSession bool) {
	ev, ok := parseStreamLine(line)
	if !ok {
		return false
	}
	switch {
	case ev.Type == "system" && ev.Subtype == "init":
		if ev.SessionID != "" && r.SessionID != ev.SessionID {
			r.SessionID = ev.SessionID
			newSession = true
		}
	case ev.Type == "result":
		e := ev
		r.Result = &e
		if ev.SessionID != "" {
			r.SessionID = ev.SessionID
		}
	}
	return newSession
}

// finalStatus maps a finished run to a task status and error text.
// stopped and hung take precedence; exitErr is only used when no result arrived.
func finalStatus(rs *runState, stopped, hung bool, hangMsg string, exitErr string) (proto.TaskStatus, string) {
	switch {
	case stopped:
		return proto.StatusStopped, ""
	case hung:
		return proto.StatusFailed, hangMsg
	case rs.Result == nil:
		if exitErr == "" {
			exitErr = "claude ended without a result"
		}
		return proto.StatusFailed, exitErr
	case rs.Result.isFailure():
		msg := rs.Result.Result
		if msg == "" {
			msg = rs.Result.Subtype
		}
		return proto.StatusFailed, msg
	case rs.Result.needsInput():
		return proto.StatusNeedsInput, ""
	}
	return proto.StatusDone, ""
}
