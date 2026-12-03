package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"

	"github.com/theVedanta/lidless/internal/proto"
)

// serveSocket listens on <data>/lidless.sock until ctx is done.
func (d *Daemon) serveSocket(ctx context.Context) error {
	path := filepath.Join(d.dir, "lidless.sock")
	_ = os.Remove(path) // stale socket from a previous run
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return err
	}
	go func() { <-ctx.Done(); ln.Close() }()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				_ = os.Remove(path)
				return nil
			}
			return err
		}
		go d.handleConn(ctx, c)
	}
}

type frameWriter struct {
	mu  sync.Mutex
	enc *json.Encoder
}

func (w *frameWriter) send(r proto.Response) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.enc.Encode(r)
}

func (d *Daemon) handleConn(parent context.Context, c net.Conn) {
	defer c.Close()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	var req proto.Request
	if err := json.NewDecoder(bufio.NewReader(c)).Decode(&req); err != nil {
		json.NewEncoder(c).Encode(proto.Response{Error: "bad request: " + err.Error()})
		return
	}
	// The rpc bridge closing its end (ssh dropped) cancels streaming; tasks keep running.
	go func() { _, _ = io.Copy(io.Discard, c); cancel() }()
	w := &frameWriter{enc: json.NewEncoder(c)}
	err := d.dispatchOp(ctx, req, w.send)
	if err != nil && ctx.Err() == nil {
		_ = w.send(proto.Response{Error: err.Error(), Done: true})
	}
}

// dispatchOp executes one request, emitting frames via send.
func (d *Daemon) dispatchOp(ctx context.Context, req proto.Request, send func(proto.Response) error) error {
	one := func(r proto.Response) error { r.OK, r.Done = true, true; return send(r) }
	switch req.Op {
	case "run":
		t, off, err := d.createRun(req)
		if err != nil {
			return err
		}
		if !req.Follow {
			return one(proto.Response{Task: &t})
		}
		if err := send(proto.Response{OK: true, Task: &t}); err != nil {
			return err
		}
		return d.streamLog(ctx, t.ID, off, true, send)
	case "ls":
		ts, err := d.st.ListTasks(50)
		if err != nil {
			return err
		}
		return one(proto.Response{Tasks: ts})
	case "get":
		t, err := d.st.GetTask(req.TaskID)
		if err != nil {
			return err
		}
		commits, tail := d.taskDetail(t)
		return one(proto.Response{Task: &t, Commits: commits, StderrTail: tail})
	case "logs":
		if _, err := d.st.GetTask(req.TaskID); err != nil {
			return err
		}
		return d.streamLog(ctx, req.TaskID, 0, req.Follow, send)
	case "stop":
		t, err := d.stopTask(req.TaskID)
		if err != nil {
			return err
		}
		return one(proto.Response{Task: &t})
	case "diff":
		diff, sum, err := d.diff(req.TaskID)
		if err != nil {
			return err
		}
		return one(proto.Response{Diff: diff, Summary: sum})
	case "cleanup":
		t, err := d.cleanup(req.TaskID)
		if err != nil {
			return err
		}
		return one(proto.Response{Task: &t})
	case "projects.add":
		p, err := d.addProject(req)
		if err != nil {
			return err
		}
		return one(proto.Response{Project: &p})
	case "projects.ensure":
		p, err := d.ensureProject(req)
		if err != nil {
			return err
		}
		return one(proto.Response{Project: &p})
	case "projects.set":
		p, err := d.setProject(req)
		if err != nil {
			return err
		}
		return one(proto.Response{Project: &p})
	case "auth.status":
		a := d.authInfo(ctx)
		return one(proto.Response{Auth: &a})
	case "projects.ls":
		ps, err := d.st.ListProjects()
		if err != nil {
			return err
		}
		return one(proto.Response{Projects: ps})
	case "gc":
		rep, err := d.gcOp(ctx, req)
		if err != nil {
			return err
		}
		return one(proto.Response{GC: &rep})
	case "status":
		s := d.status()
		return one(proto.Response{Status: &s})
	case "preview.start", "preview.stop":
		pv, err := d.previewOp(ctx, req)
		if err != nil {
			return err
		}
		return one(proto.Response{Preview: pv})
	case "digest":
		dg, err := d.digest(req.Since)
		if err != nil {
			return err
		}
		return one(proto.Response{Digest: &dg})
	case "route":
		r, err := d.route(ctx, req.Prompt)
		if err != nil {
			return err
		}
		return one(proto.Response{Route: r})
	}
	if handled, err := d.dispatchSched(ctx, req, one); handled {
		return err
	}
	return fmt.Errorf("unknown op %q", req.Op)
}

// streamLog sends one frame per log line, then a final Done frame carrying the Task.
func (d *Daemon) streamLog(ctx context.Context, id string, off int64, follow bool, send func(proto.Response) error) error {
	err := d.tailLog(ctx, id, off, follow, func(line string) error {
		return send(proto.Response{OK: true, Log: line})
	})
	if err != nil {
		return err
	}
	t, err := d.st.GetTask(id)
	if err != nil {
		return err
	}
	return send(proto.Response{OK: true, Task: &t, Done: true})
}

// RPCClient is `lidless rpc`: forward one request from stdin to the daemon socket and copy the
// response frames to stdout. If stdout breaks (ssh closed) it returns; the task keeps running.
func RPCClient(stdin io.Reader, stdout io.Writer) error {
	var raw json.RawMessage
	if err := json.NewDecoder(stdin).Decode(&raw); err != nil {
		return fmt.Errorf("read request: %w", err)
	}
	conn, err := net.Dial("unix", filepath.Join(defaultDataDir(), "lidless.sock"))
	if err != nil {
		return fmt.Errorf("daemon not reachable: %w", err)
	}
	defer conn.Close()
	if _, err := conn.Write(append(raw, '\n')); err != nil {
		return err
	}
	r := bufio.NewReaderSize(conn, 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			if _, werr := stdout.Write(line); werr != nil {
				return nil // client went away: just disconnect
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}
