package daemon

import (
	"context"
	"encoding/json"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

// BoardInfo is GET /api/board: proto.Status plus what the phone's Board page shows.
type BoardInfo struct {
	proto.Status
	DiskTotalGB float64 `json:"disk_total_gb,omitempty"`
	RootTotalGB float64 `json:"root_total_gb,omitempty"`
	BoardSlow
	Spend     proto.BudgetReport `json:"spend"`
	GC        []proto.GCEvent    `json:"gc"`
	NProjects int                `json:"n_projects"`
	NSched    int                `json:"n_schedules"`
}

// BoardSlow is the part of BoardInfo that shells out; cached (see boardSlow).
type BoardSlow struct {
	WifiSSID    string `json:"wifi_ssid,omitempty"`
	WifiSignal  int    `json:"wifi_signal,omitempty"` // 0-100
	TSName      string `json:"ts_name,omitempty"`
	TSIP        string `json:"ts_ip,omitempty"`
	GHUser      string `json:"gh_user,omitempty"`
	GitIdentity string `json:"git_identity,omitempty"`
}

// boardCache holds the last BoardSlow. The zero value is usable.
type boardCache struct {
	mu    sync.Mutex
	at    time.Time
	v     BoardSlow
	busy  bool
	probe func(context.Context) BoardSlow // nil = probeBoard
}

const boardTTL = 30 * time.Second

// boardSlow returns the cached slow facts. The first call waits for a probe; later calls
// return the cached value at once and refresh it in the background when it is stale.
func (d *Daemon) boardSlow() BoardSlow {
	c := &d.board
	c.mu.Lock()
	probe := c.probe
	if probe == nil {
		probe = probeBoard
	}
	if c.at.IsZero() {
		c.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		v := probe(ctx)
		cancel()
		c.mu.Lock()
		c.v, c.at = v, time.Now()
		c.mu.Unlock()
		return v
	}
	v := c.v
	if time.Since(c.at) > boardTTL && !c.busy {
		c.busy = true
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			nv := probe(ctx)
			cancel()
			c.mu.Lock()
			c.v, c.at, c.busy = nv, time.Now(), false
			c.mu.Unlock()
		}()
	}
	c.mu.Unlock()
	return v
}

// probeBoard asks nmcli, tailscale and gh. Each is optional; a missing tool leaves its
// fields empty. Never returns tokens (gh auth status prints none without --show-token).
func probeBoard(ctx context.Context) BoardSlow {
	var b BoardSlow
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		out, err := exec.CommandContext(ctx, "nmcli", "-t", "-f", "ACTIVE,SSID,SIGNAL", "dev", "wifi", "list", "--rescan", "no").Output()
		if err == nil {
			b.WifiSSID, b.WifiSignal = parseNmcliWifi(string(out))
		}
	}()
	go func() {
		defer wg.Done()
		out, err := exec.CommandContext(ctx, "tailscale", "status", "--json", "--peers=false").Output()
		if err == nil {
			b.TSName, b.TSIP = parseTailscaleSelf(out)
		}
	}()
	go func() {
		defer wg.Done()
		if out, err := runGH(ctx, "", "", "gh", "auth", "status"); err == nil || strings.Contains(out, "Logged in") {
			b.GHUser, _ = parseGHStatus(out)
		}
	}()
	wg.Wait()
	if n, e := identity(); n != fallbackName {
		b.GitIdentity = n + " <" + e + ">"
	}
	return b
}

// parseNmcliWifi picks the active network from `nmcli -t -f ACTIVE,SSID,SIGNAL dev wifi`
// output. Terse mode escapes ':' and '\' in values with a backslash.
func parseNmcliWifi(text string) (ssid string, signal int) {
	for _, line := range strings.Split(text, "\n") {
		f := splitNmcli(line)
		if len(f) < 3 || f[0] != "yes" {
			continue
		}
		sig, _ := strconv.Atoi(strings.TrimSpace(f[2]))
		return f[1], sig
	}
	return "", 0
}

func splitNmcli(line string) []string {
	var out []string
	var cur strings.Builder
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == '\\' && i+1 < len(line):
			i++
			cur.WriteByte(line[i])
		case c == ':':
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	return append(out, cur.String())
}

// parseTailscaleSelf returns this node's MagicDNS name and first IPv4 from
// `tailscale status --json`.
func parseTailscaleSelf(raw []byte) (name, ip string) {
	var st struct {
		Self struct {
			DNSName      string
			TailscaleIPs []string
		}
	}
	if json.Unmarshal(raw, &st) != nil {
		return "", ""
	}
	for _, a := range st.Self.TailscaleIPs {
		if strings.Count(a, ".") == 3 {
			ip = a
			break
		}
	}
	return strings.TrimSuffix(st.Self.DNSName, "."), ip
}

func diskTotalGB(path string) float64 {
	var sf syscall.Statfs_t
	if syscall.Statfs(path, &sf) != nil {
		return 0
	}
	return float64(uint64(sf.Blocks)*uint64(sf.Bsize)) / (1 << 30)
}

func (d *Daemon) boardInfo() BoardInfo {
	b := BoardInfo{Status: d.status(), BoardSlow: d.boardSlow()}
	b.DiskTotalGB, b.RootTotalGB = diskTotalGB(d.dir), diskTotalGB("/")
	if r, err := d.budgetReport(); err == nil {
		r.Projects = nil
		b.Spend = r
	}
	b.GC, _ = d.st.ListGCEvents(8)
	if b.GC == nil {
		b.GC = []proto.GCEvent{}
	}
	ps, _ := d.st.ListProjects()
	b.NProjects = len(ps)
	scs, _ := d.st.ListSchedules()
	b.NSched = len(scs)
	return b
}

// TaskCounts is the number of tasks per status.
type TaskCounts map[proto.TaskStatus]int

// ProjectRow is one project as the web UI lists it.
type ProjectRow struct {
	proto.Project
	GitHub      string     `json:"github,omitempty"` // https://github.com/owner/repo
	PublishMode string     `json:"publish_mode"`     // effective mode
	Counts      TaskCounts `json:"counts"`           // per status
	LastTaskAt  *time.Time `json:"last_task_at,omitempty"`
}

// githubURL is the browser link of a GitHub origin, or "".
func githubURL(origin string) string {
	r := ghRepoOf(origin)
	if r == "" {
		return ""
	}
	u := url.URL{Scheme: "https", Host: "github.com", Path: strings.TrimPrefix(r, "github.com")}
	return u.String()
}

func (d *Daemon) projectRows() ([]ProjectRow, error) {
	ps, err := d.st.ListProjects()
	if err != nil {
		return nil, err
	}
	counts, last, err := d.st.ProjectTaskCounts()
	if err != nil {
		return nil, err
	}
	out := make([]ProjectRow, 0, len(ps))
	for _, p := range ps {
		out = append(out, d.projectRow(p, counts[p.Name], last[p.Name]))
	}
	return out, nil
}

func (d *Daemon) projectRow(p proto.Project, c TaskCounts, last time.Time) ProjectRow {
	if c == nil {
		c = TaskCounts{}
	}
	r := ProjectRow{Project: p, GitHub: githubURL(p.Origin), PublishMode: d.publishMode(p), Counts: c}
	if p.Origin == "" {
		r.PublishMode = "off"
	}
	if !last.IsZero() {
		r.LastTaskAt = &last
	}
	return r
}

// ProjectDetail is GET /api/projects/{name}.
type ProjectDetail struct {
	ProjectRow
	AllowedExtra []string         `json:"allowed_extra"`
	Schedules    []proto.Schedule `json:"schedules"`
	Tasks        []proto.Task     `json:"tasks"` // newest first, at most 100
}

func (d *Daemon) projectDetail(name string) (ProjectDetail, error) {
	p, err := d.st.GetProject(name)
	if err != nil {
		return ProjectDetail{}, err
	}
	counts, last, err := d.st.ProjectTaskCounts()
	if err != nil {
		return ProjectDetail{}, err
	}
	pd := ProjectDetail{ProjectRow: d.projectRow(p, counts[name], last[name]),
		AllowedExtra: []string{}, Schedules: []proto.Schedule{}, Tasks: []proto.Task{}}
	if extra, err := d.st.ProjectAllowedExtra(name); err == nil {
		if rs := splitRules(extra); rs != nil {
			pd.AllowedExtra = rs
		}
	}
	scs, err := d.scheduleList()
	if err != nil {
		return ProjectDetail{}, err
	}
	for _, sc := range scs {
		if sc.Project == name {
			pd.Schedules = append(pd.Schedules, sc)
		}
	}
	ts, err := d.st.RecentTasksOfProject(name, 100)
	if err != nil {
		return ProjectDetail{}, err
	}
	if ts != nil {
		pd.Tasks = ts
	}
	return pd, nil
}
