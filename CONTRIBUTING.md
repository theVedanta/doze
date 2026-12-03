# Contributing

Thanks for helping. Small, focused changes are easiest to review.

## Build

    make dist       # cross-compiled binaries in dist/
    make install    # build and install for this machine

Requires Go 1.24. The binary is built with `CGO_ENABLED=0`.

## Test

    make lint test

CI also runs `gofmt -l .`, `go vet ./...` and `go test ./...`.

## Testing on real hardware

Much of lidless only shows up on a real board (systemd, Tailscale, the
sandbox). `lidless upgrade` ships a dev build from your laptop to your board,
so you can try a change end to end before opening a PR.

## Pull requests

- One concern per PR. Split large changes into small commits.
- Use conventional commits: `feat(daemon): ...`, `fix(setup): ...`,
  `docs: ...`, `refactor: ...`, `chore: ...`.
- Add or update tests for behaviour changes.
- Update the README or docs when behaviour changes.
- Never put secrets, tokens, real hostnames or personal details in code,
  tests or fixtures. Use obvious fakes.

## Security issues

Do not open a public issue. See SECURITY.md.
