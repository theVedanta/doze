package cli

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
	"github.com/theVedanta/lidless/internal/remote"
)

func lastSeenPath() string { return filepath.Join(remote.Dir(), "last_seen") }

// readLastSeen returns the time of the last digest, or def when unknown.
func readLastSeen(def time.Time) time.Time {
	b, err := os.ReadFile(lastSeenPath())
	if err != nil {
		return def
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(string(b)))
	if err != nil {
		return def
	}
	return t
}

func writeLastSeen(t time.Time) {
	_ = os.MkdirAll(remote.Dir(), 0o700)
	_ = os.WriteFile(lastSeenPath(), []byte(t.UTC().Format(time.RFC3339)+"\n"), 0o600)
}

// hookDigestText formats digest lines for the SessionStart hook: a header plus at most
// 4 lines (3 and "+N more" when there are more); empty when nothing changed.
func hookDigestText(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	const max = 4
	out := []string{"board, while you were away:"}
	if len(lines) <= max {
		out = append(out, lines...)
	} else {
		out = append(out, lines[:max-1]...)
		out = append(out, fmt.Sprintf("+%d more (ask board_digest)", len(lines)-(max-1)))
	}
	return strings.Join(out, "\n") + "\n"
}

// fetchDigest asks the board what changed since `since`, with a timeout.
func fetchDigest(cfg Board, since time.Time, timeout time.Duration) (*proto.Digest, error) {
	type res struct {
		r   *proto.Response
		err error
	}
	ch := make(chan res, 1)
	go func() {
		r, err := cfg.Call(proto.Request{Op: "digest", Since: &since})
		ch <- res{r, err}
	}()
	select {
	case x := <-ch:
		if x.err != nil {
			return nil, x.err
		}
		if x.r.Digest == nil {
			return nil, errors.New("board returned no digest (old daemon?)")
		}
		return x.r.Digest, nil
	case <-time.After(timeout):
		return nil, errors.New("board did not answer in time")
	}
}

// cmdDigest implements `lidless digest [--hook] [--since 24h]`.
func cmdDigest(args []string) error {
	fs := flag.NewFlagSet("digest", flag.ContinueOnError)
	hook := fs.Bool("hook", false, "")
	sinceS := fs.String("since", "", "")
	if _, err := parseFlags(fs, args); err != nil {
		return err
	}
	cfg, err := load()
	if err != nil {
		if *hook {
			return nil // silent
		}
		return err
	}
	since := readLastSeen(time.Now().Add(-24 * time.Hour))
	if *sinceS != "" {
		d, derr := time.ParseDuration(*sinceS)
		if derr != nil {
			return fmt.Errorf("bad --since %q (use e.g. 24h)", *sinceS)
		}
		since = time.Now().Add(-d)
	}
	timeout := 15 * time.Second
	if *hook {
		timeout = 3 * time.Second
	}
	dg, err := fetchDigest(cfg, since, timeout)
	if err != nil {
		if *hook {
			return nil // offline: stay silent
		}
		return err
	}
	if *hook {
		fmt.Print(hookDigestText(dg.Lines))
	} else if len(dg.Lines) == 0 {
		fmt.Println("nothing new since " + since.Local().Format("Jan 2 15:04"))
	} else {
		for _, l := range dg.Lines {
			fmt.Println(l)
		}
	}
	if *sinceS == "" {
		writeLastSeen(dg.Now)
	}
	return nil
}
