// Package cli implements the laptop-side lidless command line.
package cli

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"github.com/your-org/lidless/internal/proto"
	"github.com/your-org/lidless/internal/remote"
)

// ErrSilent makes the process exit 1 without printing anything more (the reason was
// already shown, e.g. in the task summary).
var ErrSilent = errors.New("")

// Main dispatches args (without program name).
func Main(args []string) error {
	if len(args) == 0 {
		fmt.Print(usage)
		return nil
	}
	rest := args[1:]
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	case "version", "--version":
		fmt.Println("lidless " + proto.Version)
		return nil
	case "ls":
		return cmdLs()
	case "logs":
		return cmdLogs(rest, false)
	case "attach":
		return cmdLogs(rest, true)
	case "show":
		return cmdShow(rest)
	case "stop":
		return cmdStop(rest)
	case "diff":
		return cmdDiff(rest)
	case "pull":
		return cmdPull(rest)
	case "projects":
		return cmdProjects(rest)
	case "status":
		return cmdStatus()
	case "doctor":
		return cmdDoctor(rest)
	case "gc":
		return cmdGC(rest)
	case "preview":
		return cmdPreview(rest)
	case "claude":
		return cmdClaude(rest)
	case "guard":
		return cmdGuard(args[1:])
	case "digest":
		return cmdDigest(rest)
	case "auth":
		return cmdAuth(rest)
	case "schedule":
		return cmdSchedule(rest)
	case "budget":
		return cmdBudget(rest)
	case "update-claude":
		return cmdUpdateClaude(rest)
	case "config":
		if len(rest) > 0 && rest[0] == "push" {
			return cmdConfigPush(rest[1:])
		}
		return errors.New("usage: lidless config push [--dry-run]")
	case "upgrade":
		return cmdUpgrade(rest)
	case "hw":
		fmt.Println("not yet implemented — planned: agent writes a sketch and flashes the STM32 via arduino-app-cli")
		return nil
	}
	return cmdRun(args)
}

// parseFlags allows flags before or after positionals; returns positionals.
func parseFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if len(a) > 1 && a[0] == '-' {
			flags = append(flags, a)
			name := strings.TrimLeft(a, "-")
			if strings.Contains(name, "=") {
				continue
			}
			if f := fs.Lookup(name); f != nil {
				if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); !(ok && bf.IsBoolFlag()) && i+1 < len(args) {
					i++
					flags = append(flags, args[i])
				}
			}
			continue
		}
		pos = append(pos, a)
	}
	if err := fs.Parse(flags); err != nil {
		return nil, err
	}
	return pos, nil
}

type runOpts struct {
	prompt, project, cont string
	detach                bool
}

func parseRunArgs(args []string) (runOpts, error) {
	var o runOpts
	fs := flag.NewFlagSet("lidless", flag.ContinueOnError)
	fs.StringVar(&o.project, "p", "", "")
	fs.StringVar(&o.project, "project", "", "")
	fs.StringVar(&o.cont, "continue", "", "")
	fs.BoolVar(&o.detach, "detach", false, "")
	fs.BoolVar(&o.detach, "d", false, "")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return o, err
	}
	o.prompt = strings.TrimSpace(strings.Join(pos, " "))
	if o.prompt == "" {
		return o, errors.New("missing prompt; see `lidless help`")
	}
	return o, nil
}

func load() (*remote.Config, error) { return remote.Load() }

func cmdRun(args []string) error {
	o, err := parseRunArgs(args)
	if err != nil {
		return err
	}
	cfg, err := load()
	if err != nil {
		return err
	}
	req, id, warn, err := PrepareRun(cfg, StartOpts{Prompt: o.prompt, Project: o.project, ContinueID: o.cont, Source: "cli"})
	if err != nil {
		return err
	}
	if warn != "" {
		fmt.Fprintln(os.Stderr, paint(colorEnabled(), cDim, warn))
	}
	req.Follow = !o.detach

	color := colorEnabled()
	rn := NewRenderer(os.Stdout, color)
	var cur string = id
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		fmt.Printf("\ndetached — task %s keeps running. `lidless attach %s`\n", cur, cur)
		os.Exit(0)
	}()
	announced := false
	var final *proto.Task
	err = cfg.Stream(req, func(r proto.Response) error {
		if r.Task != nil {
			cur = r.Task.ID
			if r.Done {
				final = r.Task
			}
			if !announced {
				announced = true
				fmt.Println(paint(color, cDim, fmt.Sprintf("task %s · %s", r.Task.ID, r.Task.Project)))
			}
		}
		if r.Log != "" {
			rn.Line(r.Log)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return finishFollow(cfg, final, color)
}

// finishFollow prints the summary card of a finished task and turns its status into an
// exit status: failed/stopped -> silent error (exit 1), done/needs_input -> exit 0.
func finishFollow(cfg *remote.Config, t *proto.Task, color bool) error {
	if t == nil {
		return nil
	}
	var commits []string
	var tail string
	if cfg != nil {
		if r, err := cfg.Call(proto.Request{Op: "get", TaskID: t.ID}); err == nil && r.Task != nil {
			t, commits, tail = r.Task, r.Commits, r.StderrTail
		}
	}
	fmt.Println()
	fmt.Print(formatCard(t, commits, tail, color, false))
	if t.Status == proto.StatusFailed || t.Status == proto.StatusStopped {
		return ErrSilent
	}
	return nil
}

func cmdShow(args []string) error {
	id, err := oneID("show", args, flag.NewFlagSet("show", flag.ContinueOnError))
	if err != nil {
		return err
	}
	cfg, err := load()
	if err != nil {
		return err
	}
	r, err := cfg.Call(proto.Request{Op: "get", TaskID: id})
	if err != nil {
		return err
	}
	if r.Task == nil {
		return fmt.Errorf("task %s not found", id)
	}
	fmt.Print(formatCard(r.Task, r.Commits, r.StderrTail, colorEnabled(), true))
	return nil
}

func registerRepo(cfg *remote.Config, root string, pushMain bool) (string, error) {
	key, name := repoRemoteKey(root)
	resp, err := cfg.Call(proto.Request{Op: "projects.ensure", Remote: key, Name: name, OriginURL: repoOriginURL(root)})
	if err != nil {
		return "", err
	}
	if resp.Project != nil && resp.Project.Name != "" {
		name = resp.Project.Name
	}
	if pushMain {
		mirror := cfg.MirrorURL(name)
		if out, _ := git(root, sshEnv(), "ls-remote", mirror, "HEAD"); out == "" {
			if _, err := git(root, sshEnv(), "push", "--quiet", mirror, "HEAD:refs/heads/main"); err != nil {
				return "", err
			}
		}
	}
	return name, nil
}

// routeProject picks a project for a prompt. Only when interactive (the CLI) and stdin is a
// TTY does it ask; MCP must never read stdin (it is the JSON-RPC stream).
func routeProject(cfg *remote.Config, prompt string, interactive bool) (string, error) {
	// The daemon answers `route` with an error when it has no projects (fresh board) or
	// claude fails; fall through to asking for a name (a new name is auto-created).
	var rt *proto.Route
	if resp, err := cfg.Call(proto.Request{Op: "route", Prompt: prompt}); err == nil {
		rt = resp.Route
	}
	if rt != nil && rt.Project != "" && rt.Confidence >= 0.7 {
		return rt.Project, nil
	}
	if !interactive || !isTTY(os.Stdin) {
		names := ""
		if pr, err := cfg.Call(proto.Request{Op: "projects.ls"}); err == nil {
			var n []string
			for _, p := range pr.Projects {
				n = append(n, p.Name)
			}
			names = strings.Join(n, ", ")
		}
		hint := "use -p <project>"
		if !interactive {
			hint = "pass project or a repo_path inside a git repo"
		}
		return "", fmt.Errorf("cannot pick a project; %s (projects: %s)", hint, names)
	}
	in := bufio.NewReader(os.Stdin)
	if rt != nil && rt.Project != "" {
		fmt.Fprintf(os.Stderr, "Run in %s? [Y/n/name] ", rt.Project)
	} else {
		fmt.Fprint(os.Stderr, "Project name: ")
	}
	line, _ := in.ReadString('\n')
	line = strings.TrimSpace(line)
	switch {
	case rt != nil && rt.Project != "" && (line == "" || strings.EqualFold(line, "y")):
		return rt.Project, nil
	case line == "" || strings.EqualFold(line, "n"):
		return "", errors.New("aborted")
	}
	return line, nil
}

func cmdLs() error {
	cfg, err := load()
	if err != nil {
		return err
	}
	resp, err := cfg.Call(proto.Request{Op: "ls"})
	if err != nil {
		return offlineWrap(err)
	}
	fmt.Print(formatTasks(resp.Tasks, colorEnabled()))
	return nil
}

func oneID(name string, args []string, fs *flag.FlagSet) (string, error) {
	pos, err := parseFlags(fs, args)
	if err != nil {
		return "", err
	}
	if len(pos) != 1 {
		return "", fmt.Errorf("usage: q %s <id>", name)
	}
	return pos[0], nil
}

func cmdLogs(args []string, attach bool) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	follow := fs.Bool("f", false, "")
	verbose := fs.Bool("v", false, "")
	id, err := oneID("logs", args, fs)
	if err != nil {
		return err
	}
	cfg, err := load()
	if err != nil {
		return err
	}
	color := colorEnabled()
	if attach {
		*follow = true
		if r, err := cfg.Call(proto.Request{Op: "get", TaskID: id}); err == nil && r.Task != nil {
			fmt.Println(paint(color, cDim, fmt.Sprintf("attach %s · %s · %s", id, r.Task.Project, r.Task.Status)))
		}
	}
	rn := NewRenderer(os.Stdout, color)
	rn.Verbose = *verbose
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt)
	go func() {
		<-sig
		fmt.Printf("\ndetached — task %s keeps running. `lidless attach %s`\n", id, id)
		os.Exit(0)
	}()
	var final *proto.Task
	err = cfg.Stream(proto.Request{Op: "logs", TaskID: id, Follow: *follow}, func(r proto.Response) error {
		if r.Log != "" {
			rn.Line(r.Log)
		}
		if r.Done && r.Task != nil {
			final = r.Task
		}
		return nil
	})
	if err != nil || !*follow {
		return err
	}
	return finishFollow(cfg, final, color)
}

func cmdStop(args []string) error {
	id, err := oneID("stop", args, flag.NewFlagSet("stop", flag.ContinueOnError))
	if err != nil {
		return err
	}
	cfg, err := load()
	if err != nil {
		return err
	}
	if _, err := cfg.Call(proto.Request{Op: "stop", TaskID: id}); err != nil {
		return err
	}
	fmt.Printf("stopped %s\n", id)
	return nil
}

func colorDiff(d string, on bool) string {
	if !on {
		return d
	}
	lines := strings.Split(d, "\n")
	for i, l := range lines {
		switch {
		case strings.HasPrefix(l, "+++") || strings.HasPrefix(l, "---") || strings.HasPrefix(l, "diff "):
			lines[i] = cDim + l + cReset
		case strings.HasPrefix(l, "+"):
			lines[i] = cGreen + l + cReset
		case strings.HasPrefix(l, "-"):
			lines[i] = cRed + l + cReset
		case strings.HasPrefix(l, "@@"):
			lines[i] = cYellow + l + cReset
		}
	}
	return strings.Join(lines, "\n")
}

func cmdDiff(args []string) error {
	id, err := oneID("diff", args, flag.NewFlagSet("diff", flag.ContinueOnError))
	if err != nil {
		return err
	}
	cfg, err := load()
	if err != nil {
		return err
	}
	var sb strings.Builder
	if err := cfg.Stream(proto.Request{Op: "diff", TaskID: id}, func(r proto.Response) error {
		sb.WriteString(r.Diff)
		return nil
	}); err != nil {
		return err
	}
	d := sb.String()
	if strings.TrimSpace(d) == "" {
		fmt.Println("no changes")
		return nil
	}
	tty := isTTY(os.Stdout)
	out := colorDiff(d, colorEnabled())
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	if tty {
		pager := os.Getenv("PAGER")
		if pager == "" {
			pager = "less -R"
		}
		parts := strings.Fields(pager)
		cmd := exec.Command(parts[0], parts[1:]...)
		cmd.Stdin = strings.NewReader(out)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if cmd.Run() == nil {
			return nil
		}
	}
	fmt.Print(out)
	return nil
}

func cmdPull(args []string) error {
	fs := flag.NewFlagSet("pull", flag.ContinueOnError)
	force := fs.Bool("force", false, "")
	id, err := oneID("pull", args, fs)
	if err != nil {
		return err
	}
	cfg, err := load()
	if err != nil {
		return err
	}
	root := repoRoot()
	resp, err := cfg.Call(proto.Request{Op: "get", TaskID: id})
	if err != nil {
		return err
	}
	if resp.Task == nil {
		return fmt.Errorf("task %s not found", id)
	}
	if !resp.Task.Status.Terminal() && !*force {
		return fmt.Errorf("task %s is still %s (use --force to pull anyway)", id, resp.Task.Status)
	}
	br := TaskBranch(resp.Task)
	if root == "" {
		// Not in a repo (e.g. a board-only project like `lidless -p demo`): clone it into ./<project>.
		dir := resp.Task.Project
		if _, err := os.Stat(dir); err == nil {
			return fmt.Errorf("not in a git repo and ./%s already exists; run `lidless pull %s` inside it", dir, id)
		}
		if _, err := git("", sshEnv(), "clone", "--quiet", "--branch", br, cfg.MirrorURL(resp.Task.Project), dir); err != nil {
			return err
		}
		fmt.Printf("cloned %s into ./%s on branch %s\n", resp.Task.Project, dir, br)
	} else {
		if _, err := git(root, sshEnv(), "fetch", cfg.MirrorURL(resp.Task.Project), br+":"+br); err != nil {
			return err
		}
		fmt.Printf("branch %s created — `git switch %s` or `git merge %s`\n", br, br, br)
	}
	if _, err := cfg.Call(proto.Request{Op: "cleanup", TaskID: id}); err != nil {
		fmt.Fprintln(os.Stderr, "warning: cleanup failed:", err)
	}
	return nil
}

func cmdProjects(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: lidless projects add <git-url|.> | lidless projects ls | lidless projects set <name> key=value...")
	}
	cfg, err := load()
	if err != nil {
		return err
	}
	switch args[0] {
	case "ls":
		resp, err := cfg.Call(proto.Request{Op: "projects.ls"})
		if err != nil {
			return err
		}
		if len(resp.Projects) == 0 {
			fmt.Println("no projects")
			return nil
		}
		w := len("NAME")
		for _, p := range resp.Projects {
			if len(p.Name) > w {
				w = len(p.Name)
			}
		}
		fmt.Printf("%s  %s\n", pad("NAME", w), "REMOTE")
		for _, p := range resp.Projects {
			r := p.Remote
			if r == "" {
				r = p.URL
			}
			fmt.Printf("%s  %s\n", pad(p.Name, w), r)
		}
		return nil
	case "set":
		if len(args) < 3 {
			return errors.New("usage: lidless projects set <name> publish=pr|push|off [preview=<cmd>] [origin=<url>]")
		}
		settings := map[string]string{}
		for _, kv := range args[2:] {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || k == "" {
				return fmt.Errorf("expected key=value, got %q", kv)
			}
			settings[k] = v
		}
		resp, err := cfg.Call(proto.Request{Op: "projects.set", Name: args[1], Settings: settings})
		if err != nil {
			return err
		}
		if p := resp.Project; p != nil {
			fmt.Printf("✓ project %s: publish=%s preview=%q origin=%s\n", p.Name, firstNonEmptyStr(p.Publish, "default"), p.PreviewCmd, firstNonEmptyStr(p.Origin, "none"))
		}
		return nil
	case "add":
		fs := flag.NewFlagSet("projects add", flag.ContinueOnError)
		name := fs.String("name", "", "")
		pos, err := parseFlags(fs, args[1:])
		if err != nil {
			return err
		}
		if len(pos) != 1 {
			return errors.New("usage: lidless projects add <git-url|.>")
		}
		if pos[0] == "." {
			root := repoRoot()
			if root == "" {
				return errors.New("not inside a git repo")
			}
			n, err := registerRepo(cfg, root, false)
			if err != nil {
				return err
			}
			if _, err := git(root, sshEnv(), "push", "--quiet", cfg.MirrorURL(n), "refs/heads/*:refs/heads/*"); err != nil {
				return err
			}
			fmt.Printf("✓ project %s registered, branches pushed\n", n)
			return nil
		}
		resp, err := cfg.Call(proto.Request{Op: "projects.add", URL: pos[0], Remote: normalizeRemote(pos[0]), Name: *name})
		if err != nil {
			return err
		}
		n := pos[0]
		if resp.Project != nil {
			n = resp.Project.Name
		}
		fmt.Printf("✓ project %s added\n", n)
		return nil
	}
	return fmt.Errorf("unknown projects command %q", args[0])
}

func cmdStatus() error {
	cfg, err := load()
	if err != nil {
		return err
	}
	resp, err := cfg.Call(proto.Request{Op: "status"})
	if err != nil {
		return offlineWrap(err)
	}
	if resp.Status == nil {
		return errors.New("empty status")
	}
	fmt.Print(formatStatus(resp.Status, colorEnabled()))
	return nil
}
