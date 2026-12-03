# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project
uses [Semantic Versioning](https://semver.org/).

## [Unreleased]

### Added
- One-command setup: `lidless setup` configures Wi-Fi from the laptop, reuses
  your Claude and GitHub credentials (with consent), and logs the board in to
  Tailscale with a QR code and HTTPS.
- `lidless doctor` to check the laptop, the board and their connection.
- `lidless uninstall` to remove lidless from the board.
- Support for generic Debian boards with systemd, such as Raspberry Pi and
  mini PCs, in addition to the Arduino UNO Q.
- CI (format, vet, test, cross-compile) and tagged releases with
  checksummed binaries for macOS and Linux on amd64 and arm64.
- `install.sh` to install the laptop CLI.

### Changed
- Renamed the project from q to lidless.

[Unreleased]: https://github.com/theVedanta/lidless/commits/main
