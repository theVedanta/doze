# q

`q` turns an Arduino UNO Q into a personal agent box. You send a prompt from your laptop or phone. Claude Code runs it on the board, in a throwaway git worktree. It keeps going after you close the laptop.

The laptop CLI and the board daemon are the same binary.

## Install

```bash
make dist                       # dist/q-{darwin,linux}-{amd64,arm64}
cp dist/q-darwin-arm64 ~/.local/bin/q
cp dist/q-linux-arm64  ~/.local/bin/q-linux-arm64   # setup uploads this one
```

## Setup (one command)

```bash
q setup                 # finds the board (mDNS, then USB/adb), asks the password once
q setup --tailscale     # also join Tailscale for off-LAN + phone access
q setup --host uno-q.local --ntfy-topic my-topic   # optional: also send to ntfy
```

What it does, idempotently:
1. Finds the board. Over USB with no Wi-Fi, it offers to join Wi-Fi and enables SSH.
2. Installs your SSH key and creates the unprivileged user `q` (home `/home/arduino/q`, on the 17 GB partition).
3. Uploads `q` to `/usr/local/bin` and installs the `q.service` systemd unit.
4. Installs Claude Code as `q` with the native installer and disables auto-update.
5. Auth: runs `claude setup-token` locally. The token goes into `/etc/q/env` (root-only, `0600`). Use `--api-key` to send `$ANTHROPIC_API_KEY` instead.
6. Adds a 4 GB swapfile and enables the bwrap sandbox if the kernel supports it.
7. Runs a smoke test: `claude -p` with a 90 s hang timeout.

## Use

```bash
q "fix the flaky auth test"          # inside a repo: pushes HEAD, runs there, streams live
                                     # Ctrl-C detaches; the task keeps running
q -p demo "add a README"             # named project (created empty if new)
q "follow-up" --continue <id>        # resume the same session + worktree
q ls                                 # id, project, status, elapsed, cost
q logs <id> -f | q attach <id> | q stop <id>
q diff <id>
q pull <id>                          # fetch branch q/<id> (clones if outside a repo)
q projects add <git-url | .>  ;  q projects ls
q status                             # cpu, ram, temp, disk, tasks, claude version
```

**Phone:** open `https://<board>.<tailnet>.ts.net` (e.g. `https://uno-q.tail1234.ts.net`; `http://uno-q` redirects there) for the prompt box, the task list and the live log. The daemon binds only to the Tailscale interface. HTTPS uses a Tailscale certificate, fetched and renewed by the daemon; it needs HTTPS certificates enabled for the tailnet (admin console, DNS page) and `q` as a Tailscale operator (`sudo tailscale set --operator=q`, done by `q setup`). Without it the page stays on plain http and `q status` says why.

**Notifications:** the page is an installable web app with Web Push. On iPhone: open the https address in Safari, Share, Add to Home Screen, open UNO from the home screen, then Settings and switch Notifications on. You get a notification when a task is done, fails or needs input, when a preview is ready, and for board alerts (disk, budget, heat, back online, the morning digest). Tap opens the PR or the task. ntfy is optional: set `ntfy_topic` and notifications go there too.

## How a task runs

- The board keeps a bare mirror per project at `~q/.q/mirrors/<p>.git`. The CLI pushes your HEAD to `refs/q/base/<id>`.
- `git worktree add -b q/<id>` gives each task its own throwaway fork.
- Claude runs as a transient systemd user unit with `MemoryMax=1500M` and `CPUQuota=150%`:
  `claude -p … --output-format stream-json --verbose --permission-mode acceptEdits --allowedTools …`
- At most 2 tasks run at once; the rest queue. State is in SQLite, and logs go to `~q/.q/tasks/<id>/log.jsonl`. Both survive reboots.
- Claude commits its own work. Anything left uncommitted is auto-committed. `q pull` removes the worktree but keeps the branch.

Config on the board lives in `~q/.q/config.json`: `max_concurrent`, `memory_max`, `cpu_quota`, `allowed_tools`, `ntfy_topic` (optional), `hang_minutes`, `max_budget_usd`, `publish`, `self_repo`.

## Autonomy

- **Publishing.** By default a finished task's branch is pushed and opened as a draft PR (`publish`: `pr`, `push` or `off`). If the prompt asks to merge, push to main, release or deploy, the task does that itself and reports what it pushed. When the work is already on the default branch, no PR is opened.
- **Network.** Tasks have open network access (`allowedDomains: ["*"]`). The filesystem stays sandboxed.
- **Go.** Go 1.24 is installed in `~q/.local/go` (linked into `~q/.local/bin`), so tasks can build Go projects.
- **Self-update.** With `self_repo` set (e.g. `https://github.com/<you>/q.git`), `POST /api/self-update` rebuilds q from that repo's default branch, installs it and restarts the daemon. Running tasks survive the restart. `?force=1` rebuilds even when already on that commit. When a board task in that repo pushes to main, the board runs this itself once the task finishes (a task's sandbox cannot reach the daemon directly).

See [docs/SPEC.md](docs/SPEC.md) for the design and [docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md) for hangs, Wi-Fi, sudo and Tailscale.

## Not yet

`q hw "<prompt>"` (the agent writes a sketch and flashes the STM32 via `arduino-cli`/`arduino-app-cli`) is stubbed.
