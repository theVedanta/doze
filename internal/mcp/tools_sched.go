package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/theVedanta/lidless/internal/proto"
)

func scheduleToolDef() tool {
	return tool{"board_schedule", "Manage recurring board tasks (cron). action=add: run `prompt` in `project` on `cron` (5 fields: minute hour day-of-month month day-of-week, or @daily/@hourly/@weekly; board time zone). Each run is a normal task (source schedule) that you can follow with board_tasks. action=ls: list schedules with next/last run. action=rm: delete schedule `id`.",
		obj([]string{"action"}, map[string]any{
			"action":  map[string]any{"type": "string", "enum": []string{"add", "ls", "rm"}, "description": "add | ls | rm"},
			"project": str("board project name (add)"),
			"cron":    str("cron expression, e.g. \"0 3 * * *\" (add)"),
			"prompt":  str("what the board agent should do on each run; self-contained (add)"),
			"id":      str("schedule id (rm)"),
		})}
}

func (s *Server) toolSchedule(raw json.RawMessage) (string, error) {
	var in struct {
		Action, Project, Cron, Prompt, ID string
	}
	var m map[string]string
	if err := parseArgs(raw, &m); err != nil {
		return "", err
	}
	in.Action, in.Project, in.Cron, in.Prompt, in.ID = m["action"], m["project"], m["cron"], m["prompt"], m["id"]
	switch in.Action {
	case "add":
		if in.Cron == "" || strings.TrimSpace(in.Prompt) == "" {
			return "", errors.New("cron and prompt are required (project too unless the board has one project)")
		}
		r, err := s.call(proto.Request{Op: "schedule.add", Project: in.Project, Cron: in.Cron, Prompt: in.Prompt})
		if err != nil {
			return "", err
		}
		return jsonText(r.Schedule), nil
	case "ls":
		r, err := s.call(proto.Request{Op: "schedule.ls"})
		if err != nil {
			return "", err
		}
		if len(r.Schedules) == 0 {
			return "no schedules", nil
		}
		return jsonText(r.Schedules), nil
	case "rm":
		if in.ID == "" {
			return "", errors.New("id is required")
		}
		if _, err := s.call(proto.Request{Op: "schedule.rm", ID: in.ID}); err != nil {
			return "", err
		}
		return fmt.Sprintf("removed schedule %s", in.ID), nil
	}
	return "", fmt.Errorf("unknown action %q (add|ls|rm)", in.Action)
}
