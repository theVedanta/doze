# Troubleshooting

## `claude -p` hangs (smoke test: "hung for 90s")
Known arm64 issue: `claude -p` can block waiting for stdin EOF.
- Always run it with `</dev/null` (q's daemon does).
- Keep `DISABLE_AUTOUPDATER=1` (in `/etc/q/env` and q's `~/.claude/settings.json`); auto-updates have shipped arm64 hangs.
- Test by hand on the board as root (q cannot read `/etc/q/env`):
  `set -a; . /etc/q/env; set +a; cd /home/arduino/q; timeout 90 sudo -u q -H --preserve-env=CLAUDE_CODE_OAUTH_TOKEN,ANTHROPIC_API_KEY,DISABLE_AUTOUPDATER /home/arduino/q/.local/bin/claude -p "Reply with exactly: pong" --output-format json </dev/null`
- If one version hangs, point the `~/.local/bin/claude` symlink at another file in `~/.local/share/claude/versions/`.

## Board is on USB but not on Wi-Fi
`q setup` offers to join Wi-Fi for you. Manually:
`adb shell nmcli device wifi connect "<SSID>" password "<password>"`
If polkit refuses, retry with `adb shell sudo nmcli ...` (needs the arduino password). Then re-run `q setup`.
Setup enables ssh over adb with `sudo -n systemctl enable ssh` and `start ssh` (passwordless on the board).

## sudo asks for a password
Privileged steps run via `sudo` as `arduino`. Setup prompts once and pipes the password over ssh (never stored). A wrong password is retried 3 times. Forgot it? `adb shell sudo arduino-passwd` is passwordless.

## Tailscale
- `q setup --tailscale` installs it and prints a login URL; open it and approve. Setup waits up to 5 minutes.
- The web UI binds only to the tailscale IP (port 80, or 7777 on older installs), retried every 30s. No Tailscale means no web UI.
- Check: `ssh arduino@<host> tailscale status`. Re-authenticate: `sudo tailscale up --ssh=false`.

## Phone page stays on http / no notifications

Web Push needs https, and on iPhone the page must be opened from the home screen.
- `q status` shows `https off: <reason>` when the daemon could not get a certificate.
- "Access denied": run `sudo tailscale set --operator=q` on the board (newer `q setup` does this).
- "does not support getting TLS certs": enable HTTPS certificates in the Tailscale admin console (DNS page).
- The daemon retries every hour; `sudo systemctl restart q` retries now.
- iPhone: open the `https://…ts.net` address in Safari, Share, Add to Home Screen, open UNO from the home screen, then Settings and switch Notifications on.

## Other
- `uno-q.local` does not resolve: pass `--host <ip>`, or use `--usb`.
- Re-running `q setup` is safe; finished steps are skipped. An ntfy topic (optional) is kept from `~/.q/config.json`.
- Daemon logs: `journalctl -u q -f` on the board.
