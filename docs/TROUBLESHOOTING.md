# Troubleshooting

Start with `doze doctor`. It checks every piece and prints the fix. Re-running `doze setup` is always safe: it skips finished steps and repairs the rest. Add `--verbose` to see every line the board prints.

## Setup can't find the board
- Use a data USB-C cable (many cables only charge) and give the board about a minute to boot. `adb devices` should list it.
- Setup downloads `adb` into `~/.doze/platform-tools` if you don't have it. On Linux arm64 there is no prebuilt adb, so install it with `sudo apt install adb`. On Linux, `adb devices` showing `no permissions` means you need the Android udev rules (`sudo apt install android-sdk-platform-tools-common`).
- Boards without USB gadget mode (Raspberry Pi, mini PCs): put them on your network and run `doze setup --host <ip> --user <admin user>`.

## Wi-Fi
- Setup offers the network your laptop is on and reads its saved password: from Keychain on macOS (it asks for your login password once), from NetworkManager on Linux, and from `netsh` on Windows. Type `o` to pick another saved network or type one in, or pass `--wifi <name>`.
- On macOS 14 and later, the current network name can be hidden from command-line tools. Setup then falls back to `system_profiler`. If that also fails, pick the network from the list.
- Enterprise (802.1X) and captive-portal networks don't work. Use a WPA2/WPA3-Personal network or a phone hotspot.
- Some networks keep devices apart (campus and hotel Wi-Fi). Setup notices this and carries on over USB. Afterwards the laptop reaches the board through Tailscale, so install Tailscale on the laptop too.
- Manual fallback: `adb shell nmcli --ask device wifi connect "<SSID>"`, then re-run `doze setup`.

## sudo password
Setup asks for the board admin's password once, sends it over ssh stdin and never stores it. Forgot it on an UNO Q? `adb shell sudo arduino-passwd` sets a new one without asking for the old one.

## Tailscale and https
- Setup prints a login link and a QR code. Open either one and approve the board. To skip the click, create an auth key in the Tailscale admin console and run `DOZE_TS_AUTHKEY=tskey-auth-… doze setup`.
- Web Push needs https, and https needs MagicDNS and HTTPS Certificates turned on for your tailnet: https://login.tailscale.com/admin/dns. Setup detects when either is off and waits while you turn it on.
- `https off: Access denied`: run `sudo tailscale set --operator=doze` on the board. Setup does this for you.
- The daemon retries the certificate every hour. `sudo systemctl restart doze` retries now.
- Your phone and laptop need the Tailscale app, signed in to the same account.

## No notifications on the phone
Open the https address on the phone, then Share → Add to Home Screen. Open the app from the home screen (on iPhone it must be the home-screen app, not Safari), go to Settings and turn Notifications on. `doze doctor` shows how many devices are subscribed.

## `claude -p` hangs (smoke test: "hung for 90s")
This is a known arm64 issue: `claude -p` can block while waiting for stdin to close.
- Always run it with `</dev/null`. The daemon does.
- Keep `DISABLE_AUTOUPDATER=1` (it's in `/etc/doze/env` and in the service user's `~/.claude/settings.json`). Auto-updates have shipped arm64 hangs before.
- To test by hand on the board, run as root (the service user can't read `/etc/doze/env`):
  `set -a; . /etc/doze/env; set +a; H=$(getent passwd doze | cut -d: -f6); cd "$H"; timeout 90 sudo -u doze -H --preserve-env=CLAUDE_CODE_OAUTH_TOKEN,ANTHROPIC_API_KEY,DISABLE_AUTOUPDATER "$H/.local/bin/claude" -p "Reply with exactly: pong" --output-format json </dev/null`
- If one version hangs, point `~/.local/bin/claude` at another file in `~/.local/share/claude/versions/`, or run `doze update-claude`.

## Other
- Daemon logs: `journalctl -u doze -f` on the board.
- `doze upgrade` says the sudo rule is missing: run `doze setup` once.
- Remove everything: `doze uninstall`. Add `--keep-data` to keep the board's repos, or `--board-only` / `--laptop-only` to remove from one side only.
- To remove it by hand on the board: `sudo systemctl disable --now doze; sudo rm -rf /etc/doze /etc/sudoers.d/doze /etc/systemd/system/doze.service /usr/local/bin/doze; sudo userdel -r doze`.
