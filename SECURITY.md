# Security

## Reporting a vulnerability

Report privately through GitHub Security Advisories: use "Report a
vulnerability" on the Security tab of
https://github.com/theVedanta/lidless. Please do not open public issues for
security problems.

## What the board can access

lidless runs Claude Code on your board with real credentials. Understand the
reach before you install it.

- Claude Code runs as an unprivileged service user `lidless`
  (systemd unit `lidless.service`).
- If you consent during setup, your GitHub token (from `gh auth token`) is
  stored in the service user's `gh` config on the board. Tasks use it to push
  branches and open PRs. Tasks can push to any repository that token can
  reach. Use a fine-grained token if you want a smaller reach.
- Tasks run in "auto" permission mode by default.
- Task network access is open. A task can deploy or publish if you ask it to.

## Where secrets live

- Claude credentials (`CLAUDE_CODE_OAUTH_TOKEN` or `ANTHROPIC_API_KEY`) are in
  `/etc/lidless/env`, owned by root with mode 0600 and read by systemd.
- The GitHub token is in the service user's `gh` config.
- Secrets are never placed in argv, logs or notifications.

## Sandbox

Tasks run inside Claude Code's bubblewrap sandbox. Filesystem writes are
limited to the task's git worktree and a few cache directories. The network
is not restricted by the sandbox.

## Self-upgrade

A sudoers rule lets the service user run exactly two things: `install` of its
own upgraded binary, and `systemctl restart lidless`. Nothing else.

## Network and trust boundary

The phone page and API listen only on the Tailscale interface, served over
HTTPS with a Tailscale certificate. There is no separate login: anyone on
your tailnet can use it. Only share your tailnet with people you trust, and
use Tailscale ACLs to limit which devices can reach the board.
