package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

const routeSchema = `{"type":"object","properties":{"project":{"type":"string"},"confidence":{"type":"number"},"reason":{"type":"string"}},"required":["project","confidence","reason"]}`

// route picks the best project for a prompt using `claude -p --json-schema`.
func (d *Daemon) route(ctx context.Context, prompt string) (*proto.Route, error) {
	ps, err := d.st.ListProjects()
	if err != nil {
		return nil, err
	}
	switch len(ps) {
	case 0:
		return nil, errors.New("no projects registered")
	case 1:
		return &proto.Route{Project: ps[0].Name, Confidence: 1, Reason: "only project"}, nil
	}
	var sb strings.Builder
	sb.WriteString("Pick which project a coding task belongs to. Projects:\n")
	for _, p := range ps {
		fmt.Fprintf(&sb, "- %s (%s)\n", p.Name, p.Remote)
	}
	fmt.Fprintf(&sb, "\nTask:\n%s\n\nAnswer with the project name exactly as listed, a confidence 0..1 and a one-sentence reason. Output JSON only.", prompt)

	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, d.config().ClaudeBin, "-p", sb.String(),
		"--output-format", "json", "--json-schema", routeSchema)
	cmd.Dir = d.dir
	cmd.Env = append(os.Environ(), "DISABLE_AUTOUPDATER=1")
	cmd.Stdin = nil
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("route: claude failed: %w", err)
	}
	r, err := parseRoute(out)
	if err != nil {
		return nil, err
	}
	for _, p := range ps {
		if p.Name == r.Project {
			return r, nil
		}
	}
	return nil, fmt.Errorf("route: claude picked unknown project %q", r.Project)
}

// parseRoute extracts a Route from `claude --output-format json` output: the
// structured_output field when present, else JSON embedded in the result text.
func parseRoute(out []byte) (*proto.Route, error) {
	var env struct {
		StructuredOutput *proto.Route `json:"structured_output"`
		Result           string       `json:"result"`
	}
	if err := json.Unmarshal(out, &env); err != nil {
		return nil, fmt.Errorf("route: bad claude output: %w", err)
	}
	if r := env.StructuredOutput; r != nil && r.Project != "" {
		return r, nil
	}
	s, e := strings.Index(env.Result, "{"), strings.LastIndex(env.Result, "}")
	if s >= 0 && e > s {
		var r proto.Route
		if json.Unmarshal([]byte(env.Result[s:e+1]), &r) == nil && r.Project != "" {
			return &r, nil
		}
	}
	return nil, errors.New("route: no project in claude output")
}
