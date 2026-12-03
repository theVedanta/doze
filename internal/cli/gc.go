package cli

import (
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

// cmdGC is `lidless gc [--dry-run] [--log]`: free board disk now, preview the plan, or show history.
func cmdGC(args []string) error {
	fs := flag.NewFlagSet("gc", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "print the eviction plan without deleting anything")
	showLog := fs.Bool("log", false, "show recent gc events")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return errors.New("usage: lidless gc [--dry-run] [--log]")
	}
	cfg, err := load()
	if err != nil {
		return err
	}
	req := proto.Request{Op: "gc", DryRun: *dry}
	if *showLog {
		req.Settings = map[string]string{"log": "1"}
	}
	resp, err := cfg.Call(req)
	if err != nil {
		return err
	}
	if resp.GC == nil {
		return errors.New("board daemon too old for gc; run lidless upgrade")
	}
	fmt.Print(formatGC(resp.GC, *showLog))
	return nil
}

func formatGC(r *proto.GCReport, logOnly bool) string {
	var b strings.Builder
	if logOnly {
		if len(r.Events) == 0 {
			return "no gc events\n"
		}
		for _, e := range r.Events {
			fmt.Fprintf(&b, "%s  %s  %s  %s\n", e.At.Format("2006-01-02 15:04"), pad(e.Kind, 8), pad(fmtMBs(e.FreedMB), 8), strings.TrimSpace(e.Target+"  "+e.Note))
		}
		return b.String()
	}
	verb := "freed"
	if r.DryRun {
		verb = "would free"
		b.WriteString("dry run: nothing deleted\n")
	}
	if len(r.Events) == 0 {
		fmt.Fprintf(&b, "nothing to evict (%.1f GB free)\n", r.FreeGBBefore)
	}
	for _, e := range r.Events {
		fmt.Fprintf(&b, "  %s  %s  %s  %s\n", pad(e.Kind, 8), pad(fmtMBs(e.FreedMB), 8), e.Target, e.Note)
	}
	if len(r.Events) > 0 {
		fmt.Fprintf(&b, "%s %.1f GB: %.1f -> %.1f GB free\n", verb, r.FreeGBAfter-r.FreeGBBefore, r.FreeGBBefore, r.FreeGBAfter)
	}
	for _, w := range r.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	return b.String()
}

func fmtMBs(mb int) string {
	if mb >= 1024 {
		return fmt.Sprintf("%.1f GB", float64(mb)/1024)
	}
	return fmt.Sprintf("%d MB", mb)
}

// fmtAgo renders a last-used time as 3d / 5h / 12m ("never" when unset).
func fmtAgo(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := time.Since(t)
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	case d >= time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dm ago", int(d.Minutes()))
}
