package setup

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/term"
)

type ui struct {
	w       io.Writer
	tty     bool
	color   bool
	pending string
	failed  int
}

func newUI() *ui {
	tty := term.IsTerminal(int(os.Stdout.Fd()))
	return &ui{w: os.Stdout, tty: tty, color: tty && os.Getenv("NO_COLOR") == ""}
}

func (u *ui) paint(code, s string) string {
	if !u.color {
		return s
	}
	return "\033[" + code + "m" + s + "\033[0m"
}

// clear erases the pending "…" line (call before prompting).
func (u *ui) clear() {
	if u.tty && u.pending != "" {
		fmt.Fprint(u.w, "\r\033[K")
	}
	u.pending = ""
}

func (u *ui) start(name string) {
	u.clear()
	u.pending = name
	if u.tty {
		fmt.Fprint(u.w, "\r\033[K"+u.paint("2", "… "+name))
	}
}

func (u *ui) line(s string) {
	u.clear()
	fmt.Fprintln(u.w, s)
}

func (u *ui) ok(name, detail string) {
	if detail != "" {
		detail = " (" + detail + ")"
	}
	u.line(u.paint("32", "✓ "+name) + detail)
}

func (u *ui) skip(name, note string) {
	if note != "" {
		note = " (" + note + ")"
	}
	u.line(u.paint("2", "· "+name+note))
}

func (u *ui) fail(name, reason, hint string) {
	u.failed++
	s := u.paint("31", "✗ "+name+": "+reason)
	if hint != "" {
		s += "\n    fix: " + hint
	}
	u.line(s)
}

func (u *ui) info(s string) { u.line("  " + s) }

// Reporter methods, for the laptop-side hooks.

func (u *ui) Start(name string)             { u.start(name) }
func (u *ui) OK(name, detail string)        { u.ok(name, detail) }
func (u *ui) Skip(name, note string)        { u.skip(name, note) }
func (u *ui) Fail(name, reason, fix string) { u.fail(name, reason, fix) }
