package daemon

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

var prURLRe = regexp.MustCompile(`https?://[^\s]+/pull/\d+`)

// publishMode is the effective mode for a project: its own setting, else the global
// config default (pr).
func (d *Daemon) publishMode(p proto.Project) string {
	if p.Publish != "" {
		return p.Publish
	}
	if m := d.config().Publish; m != "" {
		return m
	}
	return "pr"
}

// ghRepoOf returns "host/owner/repo" for a GitHub-style https origin, or "" otherwise.
// Only github.com gets a PR (other forges get a push only).
func ghRepoOf(origin string) string {
	u, err := url.Parse(origin)
	if err != nil || !strings.EqualFold(u.Hostname(), "github.com") {
		return ""
	}
	path := strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git")
	if strings.Count(path, "/") != 1 {
		return ""
	}
	return "github.com/" + path
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// publish pushes a finished task's branch to the project's origin and, in pr mode on
// GitHub, opens a draft PR (first run) or comments on it (follow-up). It only runs for a
// done task with commits, an origin and publish != off. A failure never fails the task:
// it is recorded in publish_error. Returns the updated task.
func (d *Daemon) publish(t proto.Task) proto.Task {
	p, err := d.st.GetProject(t.Project)
	if err != nil || p.Origin == "" || t.Commits == 0 || t.Status != proto.StatusDone {
		return t
	}
	mode := d.publishMode(p)
	if mode == "off" {
		return t
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	setErr := func(msg string) proto.Task {
		log.Printf("publish %s: %s", t.ID, msg)
		if nt, err := d.st.Mutate(t.ID, func(x *proto.Task) { x.PublishError = msg }); err == nil {
			return nt
		}
		return t
	}

	repo := ghRepoOf(p.Origin)
	if mode == "pr" && repo != "" {
		if out, err := runGH(ctx, "", "", "gh", "auth", "token", "--hostname", "github.com"); err != nil || out == "" {
			return setErr("not logged in to GitHub on the board; run `lidless auth push`")
		}
	}
	// make sure the origin remote exists and the default branch is known
	if err := d.syncOrigin(&p, p.Origin); err != nil && p.DefaultBranch == "" && mode == "pr" && repo != "" {
		return setErr("cannot determine default branch: " + err.Error())
	}

	branch := t.Branch
	// The task may have merged or pushed its work to the default branch itself (the
	// request asked it to): then there is nothing to open a PR for.
	if p.DefaultBranch != "" {
		if ref, ferr := d.fetchBase(p); ferr == nil {
			if _, aerr := gitT(p.Mirror, "merge-base", "--is-ancestor", "refs/heads/"+branch, ref); aerr == nil {
				now := time.Now()
				nt, err := d.st.Mutate(t.ID, func(x *proto.Task) { x.PushedAt, x.PublishError = &now, "" })
				if err != nil {
					return t
				}
				log.Printf("publish %s: already on %s, no PR", t.ID, p.DefaultBranch)
				if d.isSelfProject(p) {
					go d.selfUpdateAfterTask(t.ID)
				}
				return nt
			}
		}
	}
	if out, err := runGH(ctx, p.Mirror, "", "git", "push", "origin", "refs/heads/"+branch+":refs/heads/"+branch); err != nil {
		return setErr("push failed: " + firstLine(out, err))
	}
	now := time.Now()
	t, _ = d.st.Mutate(t.ID, func(x *proto.Task) { x.PushedAt, x.PublishError = &now, "" })
	if mode != "pr" || repo == "" {
		return t
	}
	if p.DefaultBranch == "" {
		return setErr("pushed, but the default branch is unknown; no PR opened")
	}

	commits := d.branchCommitSubjects(p, t)
	var out string
	if t.PRURL != "" {
		body := followUpComment(d.effectivePrompt(t), t, commits)
		out, err = runGH(ctx, p.Mirror, body, "gh", "pr", "comment", t.PRURL, "--body-file", "-")
		if err != nil {
			return setErr("pushed, but PR comment failed: " + firstLine(out, err))
		}
		return t
	}
	title := prTitle(t, commits)
	body := prBody(t, commits)
	out, err = runGH(ctx, p.Mirror, body, "gh", "pr", "create", "--repo", repo, "--draft",
		"--head", branch, "--base", p.DefaultBranch, "--title", title, "--body-file", "-")
	prURL := prURLRe.FindString(out)
	if err != nil && !strings.Contains(out, "already exists") {
		return setErr("pushed, but PR creation failed: " + firstLine(out, err))
	}
	if prURL == "" {
		if o, e := runGH(ctx, p.Mirror, "", "gh", "pr", "view", "--repo", repo, branch, "--json", "url", "-q", ".url"); e == nil {
			prURL = prURLRe.FindString(o)
		}
	}
	if prURL == "" {
		return setErr("pushed, but no PR URL was returned")
	}
	nt, err := d.st.Mutate(t.ID, func(x *proto.Task) { x.PRURL, x.PublishError = prURL, "" })
	if err != nil {
		return t
	}
	return nt
}

// branchCommitSubjects lists the subjects of the task's commits (oldest first).
func (d *Daemon) branchCommitSubjects(p proto.Project, t proto.Task) []string {
	base := t.BaseSHA
	if base == "" {
		return nil
	}
	if mb, e := gitT(p.Mirror, "merge-base", base, t.Branch); e == nil && mb != "" {
		base = mb
	}
	out, err := gitT(p.Mirror, "log", "--reverse", "--format=%s", base+".."+t.Branch)
	if err != nil || out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

func prTitle(t proto.Task, commits []string) string {
	if len(commits) == 1 {
		return commits[0]
	}
	return firstN(oneLine(t.Prompt), 70)
}

func prBody(t proto.Task, commits []string) string {
	var b strings.Builder
	if r := strings.TrimSpace(t.Result); r != "" {
		b.WriteString(r + "\n\n")
	}
	if len(commits) > 0 {
		b.WriteString("### Commits\n")
		for _, c := range commits {
			b.WriteString("- " + c + "\n")
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "Task `%s` · $%.2f · %d turns\n\n---\n", t.ID, t.CostUSD, t.Turns)
	b.WriteString("Opened as a draft by lidless from task `" + t.ID + "`. Review before merging.\n")
	return b.String()
}

func followUpComment(prompt string, t proto.Task, commits []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Follow-up on task `%s`:\n\n> %s\n\n", t.ID, firstN(oneLine(prompt), 500))
	if r := strings.TrimSpace(t.Result); r != "" {
		b.WriteString(firstN(r, 2000) + "\n\n")
	}
	if len(commits) > 0 {
		b.WriteString("Commits on the branch now:\n")
		for _, c := range commits {
			b.WriteString("- " + c + "\n")
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "$%.2f total · %d turns\n", t.CostUSD, t.Turns)
	return b.String()
}
