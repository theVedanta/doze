# doze — internal build spec (contract for all packages)

Module: `github.com/theVedanta/doze`. Go 1.24. Single binary `cmd/doze`. No cgo (cross-compile darwin/linux × amd64/arm64).
Deps allowed: `modernc.org/sqlite`, `github.com/grandcat/zeroconf` (mDNS), `golang.org/x/term` (password prompt), `rsc.io/qr` (setup QR codes), stdlib otherwise.
SSH is done by shelling out to the system `ssh`/`scp`/`git` (no Go SSH lib) — it reuses the user's agent/keys/known_hosts.

## Boards
Any 64-bit (arm64/amd64) Debian-family Linux with systemd. Bootstrap installs what is missing: `bubblewrap`, `socat`, `git`, `curl`, `jq`, `xz-utils`, Tailscale, Claude Code (native installer), Go.
Arduino UNO Q (the tested board, measured 2026-12): Debian 13, kernel 6.16 aarch64, 4 cores, 3.6 GiB RAM. `/` has only ~3 GiB free and
`/home/arduino` is a separate 17 GiB partition, so on the UNO Q the service user's home is `/home/arduino/doze` (elsewhere `/home/doze`).
Admin user `arduino` needs a sudo password except for a few NOPASSWD units (ssh, avahi-daemon, `dpkg-reconfigure openssh-server`).
It shows up over USB-C as an adb device (`adb shell` lands as `arduino`); setup uses that before the board is on Wi-Fi.
UNO Q detection (`/proc/device-tree/model` or `arduino-app-cli` present) gates: home on the big partition, swap there, desktop and App Lab (`arduino-app*`) services off.
user.slice delegates `cpu memory pids`, so transient user services with `-p MemoryMax= -p CPUQuota=` work.

## Layout on the board
- Unprivileged user **`doze`**, home as above (`loginctl enable-linger doze`).
- Binary: `/usr/local/bin/doze`. Sudoers `/etc/sudoers.d/doze`: only `install -m 0755 <data>/doze-upgrade /usr/local/bin/doze` and `systemctl restart doze`.
- System unit `/etc/systemd/system/doze.service`: `User=doze`, `ExecStart=/usr/local/bin/doze daemon`,
  `EnvironmentFile=/etc/doze/env` (mode 0600 root; systemd reads it before dropping privileges), `Restart=always`,
  `AmbientCapabilities=CAP_NET_BIND_SERVICE`, `Environment=XDG_RUNTIME_DIR=/run/user/<uid>`, `After=network-online.target user@<uid>.service`.
- `/etc/doze/env` contains `CLAUDE_CODE_OAUTH_TOKEN=...` or `ANTHROPIC_API_KEY=...`, plus `DISABLE_AUTOUPDATER=1`.
- Data dir `$HOME/.doze`:
  - `doze.db` (SQLite, WAL), `doze.sock` (unix socket, 0600), `config.json`
  - `mirrors/<project>.git` (bare)
  - `worktrees/<id>/` (git worktree on branch `doze/<id>`)
  - `tasks/<id>/log.jsonl` (raw claude stream-json, appended across runs), `tasks/<id>/prompt.txt`
- Claude Code at `~/.local/bin/claude`; Go in `~/.local/go`; node, pnpm, gh, jj, rg, uv in `~/.local` (installed by setup / `doze config push`).
- Swapfile 4G when RAM < 7 GB and swap < 3 GB (`/home/arduino/swapfile` on the UNO Q, else `/swapfile`).

## Transport
Laptop CLI → `ssh doze@<host> doze rpc` (JSON request on stdin, JSON-lines response on stdout).
SSH opts always: `-o BatchMode=yes -o ControlMaster=auto -o ControlPath=~/.doze/cm-%C -o ControlPersist=120s -o ServerAliveInterval=15`.
Git: `ssh://doze@<host>/~/.doze/mirrors/<project>.git`.
Laptop config: `~/.doze/config.json` = `{"host":"100.x.y.z","user":"doze","admin_user":"arduino","ntfy_topic":"..." (optional),"web_url":"..."}`.

## RPC (package `internal/proto`) — see proto.go for types
`doze rpc` on the board reads ONE `proto.Request` JSON from stdin, dials `~/.doze/doze.sock`, forwards it, and copies
newline-delimited `proto.Response` frames to stdout until the daemon closes. Streaming ops send many frames.
Ops: `run`, `ls`, `get`, `logs` (follow bool), `stop`, `diff`, `cleanup`, `projects.add`, `projects.ls`,
`projects.ensure` (register-by-remote), `status`, `route` (pick project for prompt).

## Task lifecycle
`queued → running → done | failed | stopped` (+ `needs_input` when result says permission denied / asks question).
- Max 2 running (config `max_concurrent`). FIFO queue. On daemon start, tasks left `running` are marked `failed` ("daemon restarted") unless its `doze-task-<id>.service` is still active (then the daemon re-attaches and keeps tailing the log).
- Run: `git -C mirror worktree add -b doze/<id> worktrees/<id> <base>` where base = request `base_ref` (a ref the CLI just pushed, `refs/doze/base/<id>`) or mirror `HEAD`.
- Exec: `systemd-run --user --unit=doze-task-<id> --collect --quiet -p MemoryMax=1500M -p CPUQuota=150% -p WorkingDirectory=<worktree> -p StandardInput=null -p StandardOutput=append:<log.jsonl> -p StandardError=append:<stderr.log> -p KillMode=control-group --setenv=CLAUDE_CODE_OAUTH_TOKEN --setenv=ANTHROPIC_API_KEY (only if set; value copied from env, never in argv) --setenv=DISABLE_AUTOUPDATER=1 --setenv=GIT_*/HOME/PATH -- claude -p <prompt> --output-format stream-json --verbose --permission-mode acceptEdits --allowedTools <list> [--resume <session>] --append-system-prompt <commit instruction>` as a transient user service. systemd-run returns at once; the daemon polls `systemctl --user is-active doze-task-<id>.service` every 1s while tailing log.jsonl, reads `ExecMainStatus` after exit (may be empty after --collect; the result event is then authoritative). Stop = `systemctl --user stop doze-task-<id>.service`.
  Fallback if `systemd-run --user` fails: run claude directly (log a warning).
- System prompt appendix (`appendPrompt` in runner.go): commit with a conventional-commit message; by default do not push (doze pushes and opens a draft PR), but when the request asks to merge, push to the default branch, release, publish or deploy, do it and report exactly what was pushed/deployed; never force-push a shared branch. With `self_repo` set it also says that pushing to doze's default branch deploys it: after such a task finishes (its work already on the default branch), the daemon runs the self-update itself; the task sandbox cannot reach the daemon's own address. It also says to use pnpm instead of npm.
- Publish (`publish.go`, config `publish` = `pr` (default) | `push` | `off`, per-project override): push branch `doze/<id>` to origin and, in `pr` mode, open a draft PR. If the task's work is already on the default branch (the task pushed it), no PR is opened.
- After claude exits: if worktree dirty, daemon auto-commits `chore(doze): uncommitted changes from task <id>`. Records session_id, cost (`total_cost_usd`), num_turns, result text, exit status.
- Notify on done/failed/needs_input (see Notifications): title `<project> · <task title>`, body = status, duration, commits, cost, PR line, summary/question/error; click = PR URL or `<web_url>/#<id>`; high priority for failed and needs_input.
- Follow-up (`run` with `continue_id`): reuse same task + worktree, `--resume <session_id>`, status back to queued; log appended with a `{"type":"q_followup","prompt":...}` marker; the task's stored `prompt` stays the original.
- `cleanup` (after pull): `git worktree remove --force`, keep branch in mirror.

## Sandbox
`~doze/.claude/settings.json` written by setup: `{"sandbox":{"enabled":true,"autoAllowBashIfSandboxed":true}}` only if a probe
`bwrap --ro-bind / / true` succeeds; otherwise left off. Default allowlist (config `allowed_tools`):
`Read,Edit,Write,Glob,Grep,Bash(git:*),Bash(npm:*),Bash(go:*),Bash(python3:*),Bash(make:*),Bash(ls:*),Bash(cat:*)`.
Network is open (`"network":{"allowedDomains":["*"]}`); the filesystem stays sandboxed (writes only to the worktree plus `~doze/.doze/mirrors`, `~doze/.cache`, `~doze/go`), and `allowUnsandboxedCommands` is false.

## Self-update
Config `self_repo` (GitHub URL of doze). `POST /api/self-update[?force=1]` (same-origin guard): fetch the default branch into `<data>/self-src`, build doze with the board's Go, then unless already that version (or force) `sudo -n install` it to `/usr/local/bin/doze` and `sudo -n systemctl restart doze`. One at a time. Returns `{"from","to","repo","commit","restart","up_to_date"}`; errors are `400 {"error","result"}`. Running tasks are systemd units and are re-adopted after the restart.

## Web UI
Daemon serves embedded `internal/web/index.html` on `<tailscale-ip>:80` only (falls back to 7777 without CAP_NET_BIND_SERVICE) (from `tailscale ip -4`; retried every 30s; no Tailscale → not served).
HTTPS (`tls.go`): the daemon runs `tailscale cert --cert-file --key-file <magicdns>` into `<data>/tls/`, serves the same handler on `<tailscale-ip>:443`, and re-runs it daily (tailscaled renews the ~90-day cert). Once 443 is up, port 80 answers `307` to `https://<magicdns><path>` and `web_url` (notification links) becomes `https://<magicdns>` unless set in config. If the cert cannot be had (doze not an operator, HTTPS certs disabled for the tailnet, no MagicDNS) http stays as is, the reason is logged and reported as `https_error` in status and `/api/push/key`, and it is retried hourly. A still-valid cert on disk is used when renewal fails.
JSON endpoints: `GET /api/tasks`, `GET /api/tasks/{id}`, `GET /api/tasks/{id}/log` (SSE stream of log lines), `POST /api/run` `{"project","prompt"}`, `POST /api/tasks/{id}/stop`, `GET /api/projects`, `GET /api/status`.
PWA: `/manifest.webmanifest` (doze, standalone), `/sw.js` (push + notificationclick only, no caching), `/push.js` (Web Push state behind the Settings page toggle), `/icon-{180,192,512}.png`, `/apple-touch-icon.png`; all `Cache-Control: no-cache`.

## Notifications
One notifier (`send` in `push.go`) for everything: task done/failed/needs_input, preview ready, board back online, disk low, budget reached, thermal pause, claude update, morning digest (`digest_time`).
- Web Push (default): every subscription in the `push_subs` table gets the message. VAPID (ES256 JWT, `sub` = the https web URL) with the key in `<data>/vapid.pem` (generated on first use); payload encrypted per RFC 8291 (`aes128gcm`), JSON `{"title","body","url","tag"}`; headers `TTL: 86400`, `Urgency: high` for failed/needs_input else `normal`. A `404`/`410` from the push service deletes the subscription. `tag` = `doze-<id>` so a task's newer notification replaces its older one.
- Endpoints (POSTs behind the same-origin guard): `GET /api/push/key` → `{"key","subscriptions","https_url","https_error"}`; `POST /api/push/subscribe` (a `PushSubscription.toJSON()`; https endpoint on a named host, 65-byte p256dh, 16-byte auth); `POST /api/push/unsubscribe` `{"endpoint"}`.
- ntfy (optional fallback): only when `ntfy_topic` is set, `POST https://ntfy.sh/<topic>` with `Title`, `Tags`, `Click`, `Priority`, `Actions` (Open PR / Reply / Preview / Log). With no topic and no subscription nothing is sent.
