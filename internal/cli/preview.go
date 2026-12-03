package cli

import (
	"errors"
	"flag"
	"fmt"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

// cmdPreview is `lidless preview <id> [--stop]`: serve the task's worktree on the board's
// Tailscale IP (phone-friendly URL), or stop that preview.
func cmdPreview(args []string) error {
	fs := flag.NewFlagSet("preview", flag.ContinueOnError)
	stop := fs.Bool("stop", false, "stop the preview")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: lidless preview <id> [--stop]")
	}
	cfg, err := load()
	if err != nil {
		return err
	}
	op := "preview.start"
	if *stop {
		op = "preview.stop"
	}
	resp, err := cfg.Call(proto.Request{Op: op, ID: pos[0]})
	if err != nil {
		return err
	}
	if *stop {
		fmt.Printf("preview stopped for %s\n", pos[0])
		return nil
	}
	if resp.Preview == nil {
		return errors.New("board daemon too old for preview; run lidless upgrade")
	}
	fmt.Print(formatPreview(resp.Preview))
	return nil
}

func formatPreview(p *proto.Preview) string {
	s := p.URL + "\n"
	if p.Cmd != "" {
		s += "  running: " + p.Cmd + "\n"
	}
	if !p.ExpiresAt.IsZero() {
		s += "  stops at " + p.ExpiresAt.Local().Format(time.Kitchen) + " (lidless preview " + p.ID + " --stop to stop now)\n"
	}
	return s
}
