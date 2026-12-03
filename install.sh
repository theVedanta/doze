#!/bin/sh
# Install the lidless CLI.
#   curl -fsSL https://raw.githubusercontent.com/theVedanta/lidless/main/install.sh | sh
# Env: LIDLESS_VERSION (default: latest), LIDLESS_INSTALL_DIR (default: ~/.local/bin)
set -eu

REPO="theVedanta/lidless"

die() {
	echo "install.sh: $*" >&2
	exit 1
}

case "$(uname -s)" in
Darwin) os=darwin ;;
Linux) os=linux ;;
*) die "unsupported OS: Windows is not supported yet, use WSL" ;;
esac

case "$(uname -m)" in
x86_64 | amd64) arch=amd64 ;;
arm64 | aarch64) arch=arm64 ;;
*) die "unsupported architecture: $(uname -m)" ;;
esac

asset="lidless-${os}-${arch}"
if [ -n "${LIDLESS_VERSION:-}" ]; then
	version="$LIDLESS_VERSION"
	base="https://github.com/${REPO}/releases/download/${version}"
else
	version="latest"
	base="https://github.com/${REPO}/releases/latest/download"
fi

if [ "$os" = darwin ]; then
	sha256() { shasum -a 256 "$1" | cut -d ' ' -f 1; }
else
	sha256() { sha256sum "$1" | cut -d ' ' -f 1; }
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT INT TERM

echo "downloading $asset ($version)"
curl -fsSL -o "$tmp/$asset" "$base/$asset" || die "download failed: $base/$asset"
curl -fsSL -o "$tmp/checksums.txt" "$base/checksums.txt" || die "download failed: $base/checksums.txt"

want="$(awk -v f="$asset" '$2 == f { print $1 }' "$tmp/checksums.txt")"
[ -n "$want" ] || die "no checksum for $asset in checksums.txt"
got="$(sha256 "$tmp/$asset")"
[ "$want" = "$got" ] || die "checksum mismatch for $asset: expected $want, got $got"

dir="${LIDLESS_INSTALL_DIR:-$HOME/.local/bin}"
mkdir -p "$dir"
chmod 755 "$tmp/$asset"
# Move to a new inode: overwriting a signed binary in place gets it killed on macOS.
mv -f "$tmp/$asset" "$dir/lidless.new"
mv -f "$dir/lidless.new" "$dir/lidless"
if [ "$os" = darwin ]; then
	xattr -d com.apple.quarantine "$dir/lidless" 2>/dev/null || true
fi

case ":$PATH:" in
*":$dir:"*) ;;
*)
	echo "$dir is not on your PATH. Add it with:"
	echo "  echo 'export PATH=\"$dir:\$PATH\"' >> ~/.zshrc   # zsh"
	echo "  echo 'export PATH=\"$dir:\$PATH\"' >> ~/.bashrc  # bash"
	;;
esac

installed="$version"
if [ "$version" = latest ]; then
	installed="$("$dir/lidless" version 2>/dev/null | awk 'NR==1 { print $NF }')" || true
	[ -n "$installed" ] || installed=latest
fi
echo "installed lidless $installed to $dir/lidless"
echo "next: plug in your board over USB-C and run: lidless setup"
