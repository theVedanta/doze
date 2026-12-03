# lidless

lidless turns a small always-on Linux board (an Arduino UNO Q, a Raspberry Pi 5, an old mini PC) into your own Claude Code box. You send a task from Claude Code on your laptop or from your phone; the board does the work in a throwaway git worktree, opens a draft PR and sends a push notification, even with your laptop lid closed.

<!-- Screenshots / GIFs to add before launch:
  1. `lidless setup` from plug-in to the final QR screen (asciinema or GIF)
  2. Claude Code handing a task to the board (board_run) and getting the PR link
  3. The phone app: task list, live log, notification with "Open PR"
  4. `lidless doctor` output with one ✗ and its fix
-->

## Quickstart

```sh
curl -fsSL https://raw.githubusercontent.com/theVedanta/lidless/main/install.sh | sh
lidless setup        # with the board plugged in over USB-C
```

`setup` takes it from there. What it asks you for:

1. The Wi-Fi password: it doesn't. It offers the network your laptop is on and reads the saved password (macOS asks for your login password once to unlock Keychain).
2. The board's admin password, for `sudo`. It's used once and never stored.
3. Your Claude login: it reuses `CLAUDE_CODE_OAUTH_TOKEN` or `ANTHROPIC_API_KEY` if one is set, and otherwise runs `claude setup-token`, which opens your browser.
4. Two y/N questions: may the board use your GitHub login (`gh auth token`) to push and open PRs, and should Claude Code on this laptop get the lidless MCP server.
5. One click to log the board in to Tailscale. Scan the QR code it prints, or set `LIDLESS_TS_AUTHKEY` to skip the click.

It ends with a QR code for your phone. Open it, then Share → Add to Home Screen → open the app → Settings → Notifications. Then try:

```sh
cd some-repo && lidless "add a section to the README about running the tests"
```

Or tell Claude Code "run this on the board: …". Something wrong? Run `lidless doctor`.

## How it works

```mermaid
flowchart LR
  subgraph Laptop
    CC[Claude Code] -- MCP --> CLI[lidless CLI]
  end
  Phone[Phone app PWA]
  subgraph Board["Board (lidless.service)"]
    D[daemon] --> W1[worktree + claude -p]
    D --> W2[worktree + claude -p]
  end
  CLI -- "ssh: lidless rpc, git push" --> D
  Phone -- "https over Tailscale" --> D
  W1 -- "push branch, draft PR" --> GH[(GitHub)]
  D -- Web Push --> Phone
```

- The laptop CLI and the board daemon are the same Go binary. The CLI talks to the daemon over `ssh lidless@board lidless rpc` and pushes your current `HEAD` to a bare mirror on the board.
- Each task gets its own `git worktree` on branch `lidless/<id>`. Claude Code runs headless (`claude -p`) as a transient systemd unit with memory and CPU limits, at most 2 at a time.
- When a task finishes, the board pushes the branch and opens a draft PR (`publish`: `pr` by default, or `push` or `off`). If you asked for a merge, a push to main or a deploy, the task does that itself and says what it did.
- Notifications go out by Web Push to the phone app. It can also post to [ntfy](https://ntfy.sh) if you set `ntfy_topic`.
- Tailscale gives the board a stable name (`https://<board>.<tailnet>.ts.net`) that your phone and laptop can reach from anywhere, including networks that keep devices apart (campus and hotel Wi-Fi).

## Daily use

```sh
lidless "fix the flaky auth test"      # in a repo: runs there, streams live; Ctrl-C detaches
lidless -p demo "add a README"         # a board-only project
lidless "follow-up" --continue <id>    # same session and worktree
lidless ls | show <id> | logs <id> -f | stop <id> | diff <id> | pull <id>
lidless status                         # cpu, ram, temp, disk, queue, versions
lidless doctor                         # check everything, print fixes
lidless schedule add myapp "0 3 * * *" "run the tests, fix what's broken"
lidless upgrade                        # ship this build to the board
lidless uninstall                      # remove it from the board and this laptop
```

Board settings live in `~lidless/.lidless/config.json`. The keys are `max_concurrent`, `memory_max`, `cpu_quota`, `publish`, `permission_mode` (default `auto`), `daily_budget_usd` (default 0, which means off), `max_budget_usd` (per task), `digest_time`, `tz`, `ntfy_topic` and `self_repo`. Push a laptop-side change with `lidless config push`.

## Costs and limits

- lidless runs Claude Code on your own Claude subscription (`claude setup-token`) or your API key. Subscription usage counts against your plan's limits. API usage is billed per token. `lidless budget` shows what each project spent, and `lidless budget set daily=20` turns on a daily cap, which is off by default.
- A 4 GB board runs two tasks at once comfortably. Setup adds 4 GB of swap for builds. Heavy builds (big TypeScript or Rust projects) are slow on arm boards.
- Your laptop doesn't need to stay awake. The board needs power and Wi-Fi.

## Security model

- The board runs Claude Code as an unprivileged `lidless` user. Claude credentials are in `/etc/lidless/env` (root-only, mode 0600). The GitHub token, if you shared it, is in that user's `gh` config. Secrets never go in argv, logs or notifications.
- Tasks run in Claude Code's bubblewrap sandbox. They can write only to their worktree and a few caches. The network is open so that tasks can install packages and deploy when you ask.
- Tasks can push to any repo your GitHub token can reach. For a smaller reach, use a fine-grained token: `echo $PAT | lidless auth push --token-stdin`.
- The only sudo rule lets `lidless` install its own upgraded binary and restart its service.
- The phone app listens only on the Tailscale interface. Anyone on your tailnet can use it, so don't share the tailnet with people you don't trust.

See [SECURITY.md](SECURITY.md) for the details and for how to report a problem.

## FAQ

**Does my laptop need to stay on?** No. Once a task is sent, the board does the rest. The CLI pushes your current `HEAD` first; uncommitted changes aren't sent.

**The Wi-Fi changed.** Plug the board in and run `lidless setup` again. It offers the network you're on now. Board Wi-Fi retries forever and keeps power save off. The daemon also re-joins on its own if the connection drops.

**Can I have more than one board?** One per laptop config for now (`~/.lidless/config.json`). `LIDLESS_HOST=<ip> lidless …` points a single command at another board.

**Other boards?** Anything 64-bit (arm64 or amd64) running Debian, Raspberry Pi OS or Ubuntu with systemd should work. Without USB-C gadget mode (adb), `setup` finds the board by mDNS or `--host` and asks for its ssh password once. Tested: Arduino UNO Q. Expected to work but not yet tested: Raspberry Pi 5 (64-bit OS) and Debian/Ubuntu amd64 mini PCs.

**Windows?** Not yet: the binary doesn't build for Windows (the daemon code uses Unix syscalls). Use WSL for now. Setup's Wi-Fi reader already handles `netsh`.

**Notifications don't arrive.** Web Push needs https: turn on HTTPS Certificates in the [Tailscale admin console](https://login.tailscale.com/admin/dns). On iPhone, open the app from the home screen, not from Safari. `lidless doctor` checks both.

See [docs/TROUBLESHOOTING.md](docs/TROUBLESHOOTING.md) for problems and fixes, and [docs/SPEC.md](docs/SPEC.md) for the design.

## Build from source

```sh
make install     # ~/.local/bin/lidless plus the linux builds setup ships to the board
make lint test
```

MIT licensed. See [CONTRIBUTING.md](CONTRIBUTING.md).
