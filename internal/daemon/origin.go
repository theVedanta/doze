package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

var branchPrefixRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)

// branchFor is the task branch name: config branch_prefix (default "lidless/") + id.
func (d *Daemon) branchFor(id string) string {
	p := d.config().BranchPrefix
	if p == "" || !branchPrefixRe.MatchString(p) || strings.Contains(p, "..") {
		p = "lidless/"
	}
	return p + id
}

// netGit runs git against the network (ls-remote, fetch, push) with the board's stored
// credentials (HOME's gh credential helper) and a timeout. Output is combined and trimmed.
func netGit(timeout time.Duration, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := runGH(ctx, dir, "", "git", args...)
	if err != nil {
		return out, fmt.Errorf("git %s: %s", args[0], firstLine(out, err))
	}
	return out, nil
}

func firstLine(out string, err error) string {
	out = strings.TrimSpace(out)
	if out == "" {
		return err.Error()
	}
	lines := strings.Split(out, "\n")
	if len(lines) > 3 {
		lines = lines[len(lines)-3:]
	}
	return strings.Join(lines, " | ")
}

// detectDefaultBranch asks origin for its HEAD: `git ls-remote --symref origin HEAD`.
func detectDefaultBranch(mirror string) (string, error) {
	out, err := netGit(45*time.Second, mirror, "ls-remote", "--symref", "origin", "HEAD")
	if err != nil {
		return "", err
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "ref: refs/heads/") {
			f := strings.Fields(strings.TrimPrefix(l, "ref: refs/heads/"))
			if len(f) > 0 {
				return f[0], nil
			}
		}
	}
	return "", errors.New("origin did not report a default branch (empty repo?)")
}

// syncOrigin points the mirror's `origin` remote at origin (https), records it on the
// project and (re)detects default_branch. A failed ls-remote leaves the origin set and
// returns the error; the caller treats that as non-fatal.
func (d *Daemon) syncOrigin(p *proto.Project, origin string) error {
	if origin == "" {
		return nil
	}
	cur, err := gitT(p.Mirror, "remote", "get-url", "origin")
	switch {
	case err != nil:
		if _, err := gitT(p.Mirror, "remote", "add", "origin", origin); err != nil {
			return err
		}
	case cur != origin:
		if _, err := gitT(p.Mirror, "remote", "set-url", "origin", origin); err != nil {
			return err
		}
	}
	if p.Origin == origin && p.DefaultBranch != "" {
		return nil
	}
	if p.Origin != origin {
		p.DefaultBranch = ""
	}
	p.Origin = origin
	var derr error
	if p.DefaultBranch == "" {
		p.DefaultBranch, derr = detectDefaultBranch(p.Mirror)
	}
	if err := d.st.SetProjectOrigin(p.Name, p.Origin, p.DefaultBranch); err != nil {
		return err
	}
	return derr
}

// ensureProject wraps the original lookup/creation with origin handling: when the client
// sent OriginURL the mirror's origin remote and default_branch are (re)synced.
func (d *Daemon) ensureProject(req proto.Request) (proto.Project, error) {
	p, err := d.ensureProjectBase(req)
	if err != nil {
		return p, err
	}
	// The CLI/MCP pushes refs/lidless/base/<id> into the mirror right after this and then sends
	// `run`: mark the project used so gc's recently-used guard keeps the mirror meanwhile.
	d.st.TouchProject(p.Name)
	origin := proto.HTTPSOrigin(req.OriginURL)
	if origin == "" || (p.Origin == origin && p.DefaultBranch != "") {
		return p, nil
	}
	if err := d.syncOrigin(&p, origin); err != nil {
		log.Printf("projects.ensure %s: origin %s: %v", p.Name, origin, err)
	}
	return p, nil
}

// fetchBase fetches origin's default branch into refs/remotes/origin/<default> (an explicit
// refspec, so no local lidless/* branch is ever touched) and returns that ref.
func (d *Daemon) fetchBase(p proto.Project) (string, error) {
	def := p.DefaultBranch
	if def == "" {
		var err error
		if def, err = detectDefaultBranch(p.Mirror); err != nil {
			return "", err
		}
		_ = d.st.SetProjectDefaultBranch(p.Name, def)
	}
	ref := "refs/remotes/origin/" + def
	if _, err := netGit(3*time.Minute, p.Mirror, "fetch", "--no-tags", "origin", "+refs/heads/"+def+":"+ref); err != nil {
		return "", err
	}
	return ref, nil
}

var publishModes = map[string]bool{"pr": true, "push": true, "off": true}

// setProject is `projects.set`: Settings keys publish=pr|push|off ("" or "default" clears),
// preview=<cmd> and origin=<url> (re-syncs the mirror's origin and default branch).
func (d *Daemon) setProject(req proto.Request) (proto.Project, error) {
	p, err := d.st.GetProject(req.Name)
	if err != nil {
		return p, err
	}
	if len(req.Settings) == 0 {
		return p, errors.New("no settings given (publish=pr|push|off, preview=<cmd>, origin=<url>)")
	}
	// Validate everything first, then write only the columns that changed (narrow
	// updates: a full-row write after the slow origin sync would clobber gc's columns).
	for k, v := range req.Settings {
		v = strings.TrimSpace(v)
		switch k {
		case "publish":
			if v != "" && v != "default" && !publishModes[v] {
				return p, fmt.Errorf("publish must be pr, push or off (got %q)", v)
			}
		case "preview":
		case "origin":
			if v != "" && proto.HTTPSOrigin(v) == "" {
				return p, fmt.Errorf("origin %q is not a remote git URL", v)
			}
		default:
			return p, fmt.Errorf("unknown setting %q (publish, preview, origin)", k)
		}
	}
	for k, v := range req.Settings {
		v = strings.TrimSpace(v)
		var err error
		switch k {
		case "publish":
			if v == "default" {
				v = ""
			}
			err = d.st.SetProjectPublish(p.Name, v)
		case "preview":
			err = d.st.SetProjectPreview(p.Name, v)
		case "origin":
			if v == "" {
				err = d.st.SetProjectOrigin(p.Name, "", "")
			} else if oerr := d.syncOrigin(&p, proto.HTTPSOrigin(v)); oerr != nil {
				log.Printf("projects.set %s: %v", p.Name, oerr)
			}
		}
		if err != nil {
			return p, err
		}
	}
	return d.st.GetProject(p.Name)
}
