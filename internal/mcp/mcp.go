// Package mcp is a hand-rolled MCP (JSON-RPC 2.0 over newline-delimited stdio) server
// that exposes the board as board_* tools. stdout carries protocol bytes only.
package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/theVedanta/lidless/internal/cli"
	"github.com/theVedanta/lidless/internal/proto"
	"github.com/theVedanta/lidless/internal/remote"
)

const defaultProtocol = "2025-06-18"

// Server serves MCP over a reader/writer pair.
type Server struct {
	Board cli.Board
	// Start/Pull do the git-touching work of board_run / board_pull (fake-able in tests).
	Start func(cli.StartOpts) (proto.Task, string, error)
	Pull  func(id, repoPath string) (string, error)

	CallTimeout   time.Duration // single RPC (default 15s)
	StreamTimeout time.Duration // streaming RPC (default 30s)
	RunTimeout    time.Duration // board_run push + start; a big repo's first upload is slow (default 10m)
	LastOKPath    string        // file recording the last successful board contact
	WebURL        string        // board web UI base URL (optional)

	mu sync.Mutex // guards writes
	w  io.Writer
}

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErr         `json:"error,omitempty"`
}

// Run is `lidless mcp`: serve on stdio with the configured board.
func Run(in io.Reader, out io.Writer) error {
	cfg, err := remote.Load()
	if err != nil {
		// Still answer the handshake so Claude shows a clear tool error instead of a dead server.
		fmt.Fprintln(os.Stderr, "lidless mcp:", err)
		s := &Server{Board: offlineBoard{err}, Start: func(cli.StartOpts) (proto.Task, string, error) { return proto.Task{}, "", err },
			Pull: func(string, string) (string, error) { return "", err }}
		return s.Serve(in, out)
	}
	s := &Server{
		Board: cfg,
		Start: func(o cli.StartOpts) (proto.Task, string, error) { return cli.StartTask(cfg, o) },
		Pull:  func(id, repo string) (string, error) { return cli.PullTask(cfg, id, repo) },
	}
	s.LastOKPath = filepath.Join(remote.Dir(), "last_ok")
	s.WebURL = cfg.WebURL
	return s.Serve(in, out)
}

type offlineBoard struct{ err error }

func (o offlineBoard) Call(proto.Request) (*proto.Response, error)            { return nil, o.err }
func (o offlineBoard) Stream(proto.Request, func(proto.Response) error) error { return o.err }

// Serve reads requests until EOF.
func (s *Server) Serve(in io.Reader, out io.Writer) error {
	s.w = out
	if s.CallTimeout == 0 {
		s.CallTimeout = 15 * time.Second
	}
	if s.StreamTimeout == 0 {
		s.StreamTimeout = 30 * time.Second
	}
	if s.RunTimeout == 0 {
		s.RunTimeout = 10 * time.Minute
	}
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	var wg sync.WaitGroup
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var req rpcReq
		if err := json.Unmarshal(line, &req); err != nil {
			s.send(rpcResp{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcErr{-32700, "parse error"}})
			continue
		}
		if req.Method == "tools/call" {
			// run concurrently so a slow board never blocks ping/list
			wg.Add(1)
			go func() { defer wg.Done(); s.handle(req) }()
			continue
		}
		s.handle(req)
	}
	wg.Wait()
	return sc.Err()
}

func (s *Server) send(r rpcResp) {
	b, err := json.Marshal(r)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.w.Write(append(b, '\n'))
}

func (s *Server) handle(req rpcReq) {
	isNote := len(req.ID) == 0
	reply := func(result any) {
		if !isNote {
			s.send(rpcResp{JSONRPC: "2.0", ID: req.ID, Result: result})
		}
	}
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = defaultProtocol
		}
		reply(map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "lidless", "version": proto.Version},
		})
	case "ping":
		reply(map[string]any{})
	case "tools/list":
		reply(map[string]any{"tools": toolDefs()})
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			if !isNote {
				s.send(rpcResp{JSONRPC: "2.0", ID: req.ID, Error: &rpcErr{-32602, "invalid params"}})
			}
			return
		}
		text, err := s.callTool(p.Name, p.Arguments)
		res := map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}
		if err != nil {
			res["content"] = []any{map[string]any{"type": "text", "text": err.Error()}}
			res["isError"] = true
		}
		reply(res)
	default:
		if isNote || len(req.Method) > 14 && req.Method[:14] == "notifications/" {
			return // notifications/initialized etc.
		}
		s.send(rpcResp{JSONRPC: "2.0", ID: req.ID, Error: &rpcErr{-32601, "method not found: " + req.Method}})
	}
}
