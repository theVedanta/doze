# Troubleshooting

Start with `lidless doctor`. It checks every piece and prints the fix. Re-running `lidless setup` is always safe: it skips finished steps and repairs the rest. Add `--verbose` to see every line the board prints.

## Setup can't find the board
- Use a data USB-C cable (many cables only charge) and give the board about a minute to boot. `adb devices` should list it.
- Setup downloads `adb` into `~/.lidless/platform-tools` if you don't have it. On Linux arm64 there is no prebuilt adb, so install it with `sudo apt install adb`. On Linux, `adb devices` showing `no permissions` means you need the Android udev rules (`sudo apt install android-sdk-platform-tools-common`).
- Boards without USB gadget mode (Raspberry Pi, mini PCs): put them on your network and run `lidless setup --host <ip> --user <admin user>`.

## Wi-Fi
- Setup offers the network your laptop is on and reads its saved password: from Keychain on macOS (it asks for your login password once), from NetworkManager on Linux, and from `netsh` on Windows. Type `o` to pick another saved network or type one in, or pass `--wifi <name>`.
- On macOS 14 and later, the current network name can be hidden from command-line tools. Setup then falls back to `system_profiler`. If that also fails, pick the network from the list.
- Enterprise (802.1X) and captive-portal networks don't work. Use a WPA2/WPA3-Personal network or a phone hotspot.
- Some networks keep devices apart (campus and hotel Wi-Fi). Setup notices this and carries on over USB. Afterwards the laptop reaches the board through Tailscale, so install Tailscale on the laptop too.
- Manual fallback: `adb shell nmcli --ask device wifi connect "<SSID>"`, then re-run `lidless setup`.

## sudo password
Setup asks for the board admin's password once, sends it over ssh stdin and never stores it. Forgot it on an UNO Q? `adb shell sudo arduino-passwd` sets a new one without asking for the old one.

## Tailscale and https
- Setup prints a login link and a QR code. Open either one and approve the board. To skip the click, create an auth key in the Tailscale admin console and run `LIDLESS_TS_AUTHKEY=tskey-auth-… lidless setup`.
- Web Push needs https, and https needs MagicDNS and HTTPS Certificates turned on for your tailnet: https://login.tailscale.com/admin/dns. Setup detects when either is off and waits while you turn it on.
- `https off: Access denied`: run `sudo tailscale set --operator=lidless` on the board. Setup does this for you.
- The daemon retries the certificate every hour. `sudo systemctl restart lidless` retries now.
- Your phone and laptop need the Tailscale app, signed in to the same account.

## No notifications on the phone
Open the https address on the phone, then Share → Add to Home Screen. Open the app from the home screen (on iPhone it must be the home-screen app, not Safari), go to Settings and turn Notifications on. `lidless doctor` shows how many devices are subscribed.

## `claude -p` hangs (smoke test: "hung for 90s")
This is a known arm64 issue: `claude -p` can block while waiting for stdin to close.
- Always run it with `</dev/null`. The daemon does.
- Keep `DISABLE_AUTOUPDATER=1` (it's in `/etc/lidless/env` and in the service user's `~/.claude/settings.json`). Auto-updates have shipped arm64 hangs before.
- To test by hand on the board, run as root (the service user can't read `/etc/lidless/env`):
  `set -a; . /etc/lidless/env; set +a; H=$(getent passwd lidless | cut -d: -f6); cd "$H"; timeout 90 sudo -u lidless -H --preserve-env=CLAUDE_CODE_OAUTH_TOKEN,ANTHROPIC_API_KEY,DISABLE_AUTOUPDATER "$H/.local/bin/claude" -p "Reply with exactly: pong" --output-format json </dev/null`
- If one version hangs, point `~/.local/bin/claude` at another file in `~/.local/share/claude/versions/`, or run `lidless update-claude`.

## Other
- Daemon logs: `journalctl -u lidless -f` on the board.
- `lidless upgrade` says the sudo rule is missing: run `lidless setup` once.
- Remove everything: `lidless uninstall`. Add `--keep-data` to keep the board's repos, or `--board-only` / `--laptop-only` to remove from one side only.
- To remove it by hand on the board: `sudo systemctl disable --now lidless; sudo rm -rf /etc/lidless /etc/sudoers.d/lidless /etc/systemd/system/lidless.service /usr/local/bin/lidless; sudo userdel -r lidless`.
