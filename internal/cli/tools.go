package cli

import (
	"fmt"
	"strings"

	"github.com/theVedanta/lidless/internal/remote"
	"github.com/theVedanta/lidless/internal/setup"
)

// boardEnv is prepended to every tool command run on the board: user-level installs
// live in ~/.local/bin and must win over (absent) system ones.
const boardEnv = `export PATH="$HOME/.local/bin:$PATH" COREPACK_ENABLE_DOWNLOAD_PROMPT=0; `

// boardTool is one user-level (no sudo) tool installed into ~/.local on the board.
// Check prints the version and exits 0 when the tool is present and working; Install
// must be idempotent and may assume Check failed.
type boardTool struct {
	Name    string
	Check   string
	Install string
}

// boardTools is THE list of tools `lidless config push` provisions, in install order.
// Adding a tool is one line here.
var boardTools = []boardTool{
	{"node", `node -v`, installNode},
	{"npm prefix", `[ "$(npm config get prefix)" = "$HOME/.local" ] && echo "~/.local"`, `npm config set prefix "$HOME/.local"`},
	{"pnpm", `pnpm --version`, installCorepack},
	{"yarn", `yarn --version`, installCorepack},
	{"typescript", `tsc --version`, `npm i -g typescript`},
	{"tsx", `tsx --version | head -1`, `npm i -g tsx`},
	{"@types/node", `v=$(node -p "require('$HOME/.local/lib/node_modules/@types/node/package.json').version") && echo "@types/node $v"`, `npm i -g @types/node`},
	{"gh", `gh --version | head -1`, ghRelease("cli/cli", `linux_arm64\.tar\.gz`, `linux_amd64\.tar\.gz`, "gh")},
	{"jj", `jj --version`, ghRelease("jj-vcs/jj", `aarch64-unknown-linux-musl\.tar\.gz`, `x86_64-unknown-linux-musl\.tar\.gz`, "jj")},
	{"rg", `rg --version | head -1`, ghRelease("BurntSushi/ripgrep", `aarch64-unknown-linux-gnu\.tar\.gz`, `x86_64-unknown-linux-musl\.tar\.gz`, "rg")},
	{"uv", `uv --version`, ghRelease("astral-sh/uv", `uv-aarch64-unknown-linux-gnu\.tar\.gz`, `uv-x86_64-unknown-linux-gnu\.tar\.gz`, "uv", "uvx")},
}

// installNode installs the latest Node.js v22 LTS (linux-arm64 or linux-x64) into ~/.local/node and
// symlinks node/npm/npx/corepack into ~/.local/bin.
const installNode = `set -e
mkdir -p ~/.local/bin
base=https://nodejs.org/dist/latest-v22.x
case "$(uname -m)" in x86_64) na=x64 ;; *) na=arm64 ;; esac
f=$(curl -fsSL $base/SHASUMS256.txt | grep -o "node-v[0-9.]*-linux-$na\.tar\.xz" | head -1)
[ -n "$f" ] || { echo "no linux-$na tarball in $base/SHASUMS256.txt" >&2; exit 1; }
command -v xz >/dev/null || { echo "xz is not installed on the board (needed to unpack node)" >&2; exit 1; }
d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT
curl -fsSL "$base/$f" -o "$d/node.tar.xz"
rm -rf ~/.local/node && mkdir -p ~/.local/node
tar -xJf "$d/node.tar.xz" -C ~/.local/node --strip-components=1
for b in node npm npx corepack; do ln -sf ~/.local/node/bin/$b ~/.local/bin/$b; done
`

const installCorepack = `corepack enable --install-directory ~/.local/bin pnpm yarn || npm i -g pnpm yarn`

// ghRelease builds an install script for a binary tarball attached to the latest GitHub
// release of repo; armRe/amdRe are grep regexes for the arm64/amd64 asset URL suffix.
func ghRelease(repo, armRe, amdRe string, bins ...string) string {
	return `set -e
mkdir -p ~/.local/bin
case "$(uname -m)" in x86_64) re='` + amdRe + `' ;; *) re='` + armRe + `' ;; esac
url=$(curl -fsSL https://api.github.com/repos/` + repo + `/releases/latest | grep -o "https://[^\"]*$re" | head -1)
[ -n "$url" ] || { echo "no asset matching $re in latest ` + repo + ` release" >&2; exit 1; }
d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT
curl -fsSL "$url" -o "$d/a.tgz"
tar -xzf "$d/a.tgz" -C "$d"
for b in ` + strings.Join(bins, " ") + `; do
  f=$(find "$d" -name "$b" -type f | head -1)
  [ -n "$f" ] || { echo "$b not in tarball" >&2; exit 1; }
  install -m 0755 "$f" ~/.local/bin/"$b"
done
`
}

// checkCmd runs a tool's Check quietly in a subshell where a failing pipeline stage fails
// the whole check (so "x --version | head -1" cannot succeed for a missing x).
func checkCmd(t boardTool) string { return "( set -o pipefail; " + t.Check + " ) 2>/dev/null" }

// toolReporter is what installTools prints to: the config-push checklist or setup's.
type toolReporter interface {
	ok(name, detail string)
	fail(name, reason string)
}

// installTools checks each boardTool on the board and installs the missing ones.
func installTools(cfg *remote.Config, c toolReporter) {
	for _, tl := range boardTools {
		if out, err := board(cfg, nil, boardEnv+checkCmd(tl)); err == nil && out != "" {
			c.ok(tl.Name, firstLine(out)+", already installed")
			continue
		}
		out, err := board(cfg, nil, boardEnv+tl.Install+"\n"+checkCmd(tl))
		if err != nil {
			c.fail(tl.Name, firstErrLine(out, err))
			continue
		}
		c.ok(tl.Name, lastLine(out))
	}
}

// setupTools adapts setup's checklist: one line for all tools unless one fails.
type setupTools struct {
	r     setup.Reporter
	names []string
	bad   int
}

func (t *setupTools) ok(name, _ string) {
	t.names = append(t.names, name)
	t.r.Start("board tools: " + name)
}
func (t *setupTools) fail(name, reason string) {
	t.bad++
	t.r.Fail("board tool "+name, reason, "re-run `lidless setup` (or `lidless config push --tools-only`)")
}

func setupBoardTools(cfg *remote.Config, r setup.Reporter) {
	t := &setupTools{r: r}
	r.Start("board tools (node, pnpm, gh, ...)")
	installTools(cfg, t)
	if len(t.names) > 0 {
		r.OK("board tools", strings.Join(t.names, ", "))
	}
}

func toolNames() string {
	var n []string
	for _, t := range boardTools {
		n = append(n, t.Name)
	}
	return fmt.Sprint(strings.Join(n, ", "))
}
