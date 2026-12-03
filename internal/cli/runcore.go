package cli

import (
	"errors"
	"fmt"
	"os"

	"github.com/theVedanta/lidless/internal/proto"
	"github.com/theVedanta/lidless/internal/remote"
)

// Board is the read/RPC side of the board client (the MCP server's fake-able transport).
// *remote.Config implements it.
type Board interface {
	Call(req proto.Request) (*proto.Response, error)
	Stream(req proto.Request, fn func(proto.Response) error) error
}

var _ Board = (*remote.Config)(nil)

// StartOpts describes one task start (CLI or MCP).
type StartOpts struct {
	Prompt     string
	Project    string // explicit project name
	ContinueID string // follow-up on an existing task
	RepoPath   string // local repo to run in ("" = cwd for the CLI, route for MCP)
	Source     string // cli|mcp
	// NoCwd disables the cwd fallback: without Project or a repo at RepoPath the prompt
	// is routed. Used by MCP, whose cwd is not the user's repo.
	NoCwd bool
}

// PrepareRun resolves the project (project -> repo remote -> route), registers and pushes
// the repo's committed HEAD when needed, and returns the run request plus the task id
// (known up front for follow-ups and pushed repos) and a warning (uncommitted changes).
func PrepareRun(cfg *remote.Config, o StartOpts) (req proto.Request, id, warning string, err error) {
	req = proto.Request{Op: "run", Prompt: o.Prompt, Source: o.Source}
	switch {
	case o.ContinueID != "":
		req.ContinueID = o.ContinueID
		id = o.ContinueID
		return
	case o.Project != "":
		req.Project = o.Project
		return
	}
	root := ""
	switch {
	case o.RepoPath != "":
		root = repoRootIn(o.RepoPath)
		if root == "" {
			err = fmt.Errorf("%s is not inside a git repo", o.RepoPath)
			return
		}
	case !o.NoCwd:
		root = repoRoot()
	}
	if root == "" {
		var p string
		if p, err = routeProject(cfg, o.Prompt, !o.NoCwd); err != nil {
			return
		}
		req.Project = p
		return
	}
	if id, err = newTaskID(); err != nil {
		return
	}
	var name string
	if name, err = registerRepo(cfg, root, true); err != nil {
		return
	}
	if st, _ := git(root, nil, "status", "--porcelain"); st != "" {
		warning = "uncommitted changes are not sent (the board only sees committed work)"
	}
	if _, err = git(root, sshEnv(), "push", "--quiet", cfg.MirrorURL(name), "HEAD:refs/lidless/base/"+id); err != nil {
		return
	}
	req.Project, req.TaskID, req.BaseRef = name, id, "refs/lidless/base/"+id
	return
}

// StartTask is the non-blocking run: prepare, send, return the queued task at once.
func StartTask(cfg *remote.Config, o StartOpts) (proto.Task, string, error) {
	req, _, warn, err := PrepareRun(cfg, o)
	if err != nil {
		return proto.Task{}, warn, err
	}
	resp, err := cfg.Call(req)
	if err != nil {
		return proto.Task{}, warn, err
	}
	if resp.Task == nil {
		return proto.Task{}, warn, errors.New("board returned no task")
	}
	return *resp.Task, warn, nil
}

// repoRootIn returns the top of the git repo containing dir, or "".
func repoRootIn(dir string) string {
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return ""
	}
	out, err := git(dir, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return ""
	}
	return out
}

// TaskBranch is the task's branch as the board recorded it (branch_prefix is
// configurable); "lidless/<id>" only for tasks from daemons that did not report one.
func TaskBranch(t *proto.Task) string {
	if t.Branch != "" {
		return t.Branch
	}
	return "lidless/" + t.ID
}

// PullTask fetches the task's branch into the repo at repoPath and cleans up the worktree.
func PullTask(cfg *remote.Config, id, repoPath string) (string, error) {
	root := repoRootIn(repoPath)
	if root == "" {
		return "", fmt.Errorf("%s is not inside a git repo", repoPath)
	}
	resp, err := cfg.Call(proto.Request{Op: "get", TaskID: id})
	if err != nil {
		return "", err
	}
	if resp.Task == nil {
		return "", fmt.Errorf("task %s not found", id)
	}
	if !resp.Task.Status.Terminal() {
		return "", fmt.Errorf("task %s is still %s", id, resp.Task.Status)
	}
	br := TaskBranch(resp.Task)
	if _, err := git(root, sshEnv(), "fetch", cfg.MirrorURL(resp.Task.Project), br+":"+br); err != nil {
		return "", err
	}
	msg := fmt.Sprintf("branch %s fetched into %s (git switch %s)", br, root, br)
	if _, err := cfg.Call(proto.Request{Op: "cleanup", TaskID: id}); err != nil {
		msg += "; cleanup warning: " + err.Error()
	}
	return msg, nil
}

// NextStep is the suggested next action for a task (CLI wording).
func NextStep(t *proto.Task) string { return nextSteps(t) }

// FormatStatus renders board status as text.
func FormatStatus(s *proto.Status) string { return formatStatus(s, false) }
