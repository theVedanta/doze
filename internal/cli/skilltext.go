package cli

const (
	claudeMDBegin = "<!-- lidless:begin -->"
	claudeMDEnd   = "<!-- lidless:end -->"
)

// claudeMDBlock is the managed block added to ~/.claude/CLAUDE.md.
const claudeMDBlock = claudeMDBegin + `
Execution target: board via the ` + "`lidless`" + ` skill / lidless MCP tools (board_run, board_tasks, board_show, ...). Code changes, builds and test runs go to the board; say "locally" to override.
` + claudeMDEnd

// skillText is ~/.claude/skills/lidless/SKILL.md.
const skillText = `---
name: lidless
description: Default execution target for code work. Use for ANY request that edits code, runs builds or tests, or does repo work (fix, add, refactor, update, bump, write tests, changelog, ...) and for questions about running or finished board tasks ("status?", "how's it going", "what happened"). Sends the work to the board via the q MCP tools instead of doing it locally.
---

# board: where code work runs

The board runs Claude Code tasks in throwaway git worktrees and keeps going when the laptop sleeps. The ` + "`lidless`" + ` MCP server exposes it as ` + "`board_*`" + ` tools.

## Default: send it to the board

For any request that edits code, runs builds or tests, or does repo work:

1. Call ` + "`board_run`" + ` with ` + "`prompt`" + ` = the user's request verbatim, plus any context from this conversation the board agent needs (it cannot see this chat: file names, decisions, constraints, error text).
2. Pass ` + "`repo_path`" + ` = the absolute path of the current repo.
3. Report the task id (and the web link if returned), then stop. ` + "`board_run`" + ` returns immediately. Do not poll in a loop and do not start doing the work locally as well.

## Work locally only when

- the user says "locally" or "here",
- the question is about the board itself (use ` + "`board_status`" + `),
- it is pure Q&A that touches no repo.

## Uncommitted changes

The board only sees committed work (it receives the committed HEAD). If the repo has uncommitted changes and the task depends on them, ask the user whether to commit them first. If ` + "`board_run`" + ` returns a warning about uncommitted changes, relay it.

## Checking on tasks

When the user asks "how's it going", "status?" or "what happened", use ` + "`board_tasks`" + `, ` + "`board_show`" + ` (one task) or ` + "`board_digest`" + ` (what changed recently). ` + "`board_logs`" + ` shows the transcript; ` + "`board_diff`" + ` the change; ` + "`board_stop`" + ` cancels.

## When a task needs input

If ` + "`board_show`" + ` reports status ` + "`needs_input`" + `, relay the question to the user. Send their answer with ` + "`board_run`" + ` using ` + "`continue_id`" + ` = the task id and ` + "`prompt`" + ` = the answer.

## When a task is done

Give the user its PR link (` + "`pr_url`" + `). Offer ` + "`board_pull`" + ` (fetches branch lidless/<id> into the local repo) only when there is no PR.
`
