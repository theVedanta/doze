package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

// GitHub repos the board's gh login can see, so the phone can start a task on any of
// them, not only on projects already on the board. The first task clones it.

// Repo is one GitHub repository offered by the phone page.
type Repo struct {
	FullName    string    `json:"full_name"`
	Description string    `json:"description,omitempty"`
	Private     bool      `json:"private"`
	Mine        bool      `json:"mine"` // owned by the board's gh login (not an org or shared repo)
	PushedAt    time.Time `json:"pushed_at"`
	Project     string    `json:"project,omitempty"` // board project already tracking it
}

var repoNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9._-]+$`)

type repoCache struct {
	mu    sync.Mutex
	at    time.Time
	repos []Repo
}

var ghRepos repoCache

const repoCacheTTL = 5 * time.Minute

// listGitHub runs `gh api user/repos` (owned, collaborator and org repos, most recently
// pushed first). Swapped in tests.
var listGitHub = func(ctx context.Context) ([]Repo, error) {
	out, err := runGH(ctx, "", "", "gh", "api",
		"user/repos?per_page=100&sort=pushed&affiliation=owner,collaborator,organization_member")
	if err != nil {
		return nil, fmt.Errorf("gh api user/repos: %s", firstLine(out, err))
	}
	login, _ := runGH(ctx, "", "", "gh", "api", "user", "--jq", ".login")
	var raw []struct {
		Owner       struct{ Login string } `json:"owner"`
		FullName    string                 `json:"full_name"`
		Description string                 `json:"description"`
		Private     bool                   `json:"private"`
		Archived    bool                   `json:"archived"`
		PushedAt    time.Time              `json:"pushed_at"`
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return nil, fmt.Errorf("gh api user/repos: %v", err)
	}
	rs := make([]Repo, 0, len(raw))
	for _, r := range raw {
		if r.Archived {
			continue
		}
		rs = append(rs, Repo{FullName: r.FullName, Description: r.Description, Private: r.Private,
			Mine: login != "" && strings.EqualFold(r.Owner.Login, login), PushedAt: r.PushedAt})
	}
	return rs, nil
}

// repos is the cached GitHub list, each marked with the board project that tracks it.
func (d *Daemon) repos(ctx context.Context, refresh bool) ([]Repo, error) {
	ghRepos.mu.Lock()
	defer ghRepos.mu.Unlock()
	if refresh || ghRepos.repos == nil || time.Since(ghRepos.at) > repoCacheTTL {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		rs, err := listGitHub(ctx)
		if err != nil {
			if ghRepos.repos == nil {
				return nil, err
			}
		} else {
			ghRepos.repos, ghRepos.at = rs, time.Now()
		}
	}
	out := make([]Repo, len(ghRepos.repos))
	copy(out, ghRepos.repos)
	for i := range out {
		if p, ok := d.st.ProjectByRemote("github.com/" + out[i].FullName); ok {
			out[i].Project = p.Name
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].PushedAt.After(out[j].PushedAt) })
	return out, nil
}

// projectForRepo returns the board project for GitHub repo "owner/name", cloning it into a
// new project the first time.
func (d *Daemon) projectForRepo(full string) (string, error) {
	full = strings.TrimSuffix(strings.Trim(strings.TrimSpace(full), "/"), ".git")
	full = strings.TrimPrefix(strings.TrimPrefix(full, "https://"), "github.com/")
	if !repoNameRe.MatchString(full) || strings.Contains(full, "..") {
		return "", fmt.Errorf("%q is not a GitHub repo (owner/name)", full)
	}
	if p, ok := d.st.ProjectByRemote("github.com/" + full); ok {
		return p.Name, nil
	}
	base := full[strings.IndexByte(full, '/')+1:]
	name := base
	for i := 2; ; i++ {
		if _, err := d.st.GetProject(name); errors.Is(err, ErrNotFound) {
			break
		}
		name = fmt.Sprintf("%s-%d", base, i)
	}
	p, err := d.addProject(proto.Request{Name: name, URL: "https://github.com/" + full})
	if err != nil {
		return "", fmt.Errorf("clone %s: %w", full, err)
	}
	return p.Name, nil
}
