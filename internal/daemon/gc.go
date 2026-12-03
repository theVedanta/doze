package daemon

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

// Disk self-management (Stream B): LRU eviction of caches, worktrees, mirrors and old
// logs, triggered before disk-heavy operations, hourly, and on demand (`lidless gc`).

const (
	gcCacheMaxAge     = 7 * 24 * time.Hour
	gcLogGzipAge      = 90 * 24 * time.Hour
	gcLogDeleteAge    = 180 * 24 * time.Hour
	gcRecentlyUsed    = 10 * time.Minute // projects touched this recently are never evicted
	gcLowNotifyPeriod = 6 * time.Hour
)

// diskFS reports free space; tests substitute a fake.
type diskFS interface{ FreeGB(path string) float64 }

type statfsDisk struct{}

func (statfsDisk) FreeGB(path string) float64 {
	var sf syscall.Statfs_t
	if err := syscall.Statfs(path, &sf); err != nil {
		return 1e9 // unknown: fail open rather than evict blindly
	}
	return float64(uint64(sf.Bavail)*uint64(sf.Bsize)) / (1 << 30)
}

// gcState is embedded in Daemon (field gcx). The zero value is usable.
type gcState struct {
	mu          sync.Mutex // serialises gc runs
	cloneMu     sync.Mutex // serialises mirror (re)creation
	fs          diskFS     // nil = real statfs
	caches      func() []gcItem
	lowNotified time.Time

	projMu sync.Mutex
	proj   map[string]*sync.RWMutex // per-project use lock, see projectLock
}

// projectLock is the per-project lock that closes the gc-vs-createRun race: task creation
// holds it shared from its mirror use (ensureMirror, fetch, rev-parse) until the task row
// is queued (after which ProjectActive / the task status protect it); eviction of a mirror
// or worktree takes it exclusively with TryLock and re-checks its guards under it. TryLock
// (never Lock) means gc triggered from inside a holder (ensureSpace) skips instead of
// deadlocking.
func (d *Daemon) projectLock(name string) *sync.RWMutex {
	d.gcx.projMu.Lock()
	defer d.gcx.projMu.Unlock()
	if d.gcx.proj == nil {
		d.gcx.proj = map[string]*sync.RWMutex{}
	}
	l := d.gcx.proj[name]
	if l == nil {
		l = &sync.RWMutex{}
		d.gcx.proj[name] = l
	}
	return l
}

var errProjectInUse = errors.New("project in use by a task being created; retry later")

func (d *Daemon) diskFS() diskFS {
	if d.gcx.fs != nil {
		return d.gcx.fs
	}
	return statfsDisk{}
}

// gcLimits returns min_free_gb, target_free_gb and keep_days_unpushed with defaults applied.
func (d *Daemon) gcLimits() (minGB, targetGB float64, keepDays int) {
	c := d.config()
	minGB, targetGB, keepDays = c.MinFreeGB, c.TargetFreeGB, c.KeepDaysUnpushed
	if minGB <= 0 {
		minGB = 3
	}
	if targetGB <= 0 {
		targetGB = 6
	}
	if targetGB < minGB {
		targetGB = minGB
	}
	if keepDays <= 0 {
		keepDays = 14
	}
	return
}

// gcItem is one evictable thing. SizeMB estimates (and, called again after Do, measures)
// the space it holds; Do performs the eviction.
type gcItem struct {
	Kind, Target, Note string
	SizeMB             func() int
	Do                 func() error
}

// ensureSpace makes sure max(min_free_gb, needGB) is free on the data filesystem,
// evicting up to target_free_gb if not. It fails fast when eviction cannot help.
func (d *Daemon) ensureSpace(ctx context.Context, needGB float64) error {
	minGB, targetGB, _ := d.gcLimits()
	required := minGB
	if needGB > required {
		required = needGB
	}
	if d.diskFS().FreeGB(d.dir) >= required {
		return nil
	}
	if targetGB < required {
		targetGB = required
	}
	rep := d.runGC(ctx, false, targetGB)
	if rep.FreeGBAfter >= required {
		return nil
	}
	freed := rep.FreeGBAfter - rep.FreeGBBefore
	if freed < 0 {
		freed = 0
	}
	return fmt.Errorf("disk full: freed %.1f GB, need %.1f GB free (have %.1f); run lidless gc --log", freed, required, rep.FreeGBAfter)
}

// gcLoop runs gc every gc_interval_min (hourly by default).
func (d *Daemon) gcLoop(ctx context.Context) {
	for {
		iv := d.config().GCIntervalMin
		if iv <= 0 {
			iv = 60
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(iv) * time.Minute):
		}
		d.reloadConfig()
		minGB, targetGB, _ := d.gcLimits()
		d.sweepTmp()
		rep := d.runGC(ctx, false, targetGB)
		if rep.FreeGBAfter < minGB && time.Since(d.gcx.lowNotified) > gcLowNotifyPeriod {
			d.gcx.lowNotified = time.Now()
			d.notifyText("lidless: board disk low", fmt.Sprintf("%.1f GB free after gc (min %.1f). Run lidless gc --log.", rep.FreeGBAfter, minGB), "warning")
		}
	}
}

// gcOp serves the `gc` RPC op. Settings["log"]=1 returns the recorded events instead.
func (d *Daemon) gcOp(ctx context.Context, req proto.Request) (proto.GCReport, error) {
	if req.Settings["log"] != "" {
		evs, err := d.st.ListGCEvents(50)
		return proto.GCReport{Events: evs}, err
	}
	d.reloadConfig()
	_, target, _ := d.gcLimits()
	return d.runGC(ctx, req.DryRun, target), nil
}

// runGC evicts in plan order until free >= target. With dry it only plans (free is
// simulated from the size estimates) and records nothing.
func (d *Daemon) runGC(ctx context.Context, dry bool, target float64) proto.GCReport {
	d.gcx.mu.Lock()
	defer d.gcx.mu.Unlock()
	fsys := d.diskFS()
	d.refreshAllSizes()
	rep := proto.GCReport{DryRun: dry, Events: []proto.GCEvent{}, FreeGBBefore: fsys.FreeGB(d.dir)}
	free := rep.FreeGBBefore
	stages := []struct {
		name string
		gen  func(*proto.GCReport) []gcItem
	}{
		{"caches", func(*proto.GCReport) []gcItem { return d.gcCaches() }},
		{"pushed worktrees", func(*proto.GCReport) []gcItem { return d.gcWorktrees(true) }},
		{"old unpushed worktrees", func(*proto.GCReport) []gcItem { return d.gcWorktrees(false) }},
		{"mirrors", d.gcMirrors},
		{"logs", func(*proto.GCReport) []gcItem { return d.gcLogs() }},
	}
	for _, st := range stages {
		if free >= target || ctx.Err() != nil {
			break
		}
		for _, it := range st.gen(&rep) {
			if free >= target || ctx.Err() != nil {
				break
			}
			before := 0
			if it.SizeMB != nil {
				before = it.SizeMB()
			}
			ev := proto.GCEvent{At: time.Now(), Kind: it.Kind, Target: it.Target, FreedMB: before, Note: it.Note}
			if dry {
				free += float64(before) / 1024
				ev.Note = strings.TrimSpace("plan: " + ev.Note)
			} else {
				if err := it.Do(); err != nil {
					ev.FreedMB, ev.Note = 0, "failed: "+err.Error()
					log.Printf("gc: %s %s: %v", it.Kind, it.Target, err)
					rep.Events = append(rep.Events, ev)
					_ = d.st.InsertGCEvent(ev)
					continue
				}
				after := 0
				if it.SizeMB != nil {
					after = it.SizeMB()
				}
				if ev.FreedMB = before - after; ev.FreedMB < 0 {
					ev.FreedMB = 0
				}
				free = fsys.FreeGB(d.dir)
				log.Printf("gc: %s %s freed %d MB (%.1f GB free)", it.Kind, it.Target, ev.FreedMB, free)
				_ = d.st.InsertGCEvent(ev)
			}
			rep.Events = append(rep.Events, ev)
		}
	}
	rep.FreeGBAfter = free
	return rep
}

// ---- sizes ----

// duMB returns the size of path in MB via du (0 if missing); falls back to a Go walk.
func duMB(path string) int {
	if _, err := os.Lstat(path); err != nil {
		return 0
	}
	if out, err := exec.Command("du", "-sk", path).Output(); err == nil {
		if f := strings.Fields(string(out)); len(f) > 0 {
			if kb, err := strconv.ParseInt(f[0], 10, 64); err == nil {
				return int((kb + 1023) / 1024)
			}
		}
	}
	var n int64
	_ = filepath.WalkDir(path, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if info, err := e.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return int((n + (1 << 20) - 1) >> 20)
}

// projectSizeMB is the mirror plus every existing worktree of the project's tasks.
func (d *Daemon) projectSizeMB(p proto.Project) int {
	n := duMB(p.Mirror)
	ts, _ := d.st.TasksOfProject(p.Name)
	for _, t := range ts {
		n += duMB(d.worktree(t.ID))
	}
	return n
}

// refreshSize recomputes and caches the size of one project (called after tasks end).
func (d *Daemon) refreshSize(name string) {
	p, err := d.st.GetProject(name)
	if err != nil {
		return
	}
	mb := 0
	if !p.Evicted {
		mb = d.projectSizeMB(p)
	}
	d.st.SetProjectSize(name, mb)
}

func (d *Daemon) refreshAllSizes() {
	ps, _ := d.st.ListProjects()
	for _, p := range ps {
		d.refreshSize(p.Name)
	}
}

// topProjects returns the n largest projects by cached size, for `status`.
func (d *Daemon) topProjects(n int) []proto.ProjectUsage {
	ps, _ := d.st.ListProjects()
	sort.SliceStable(ps, func(i, j int) bool { return ps[i].SizeMB > ps[j].SizeMB })
	var out []proto.ProjectUsage
	for _, p := range ps {
		if len(out) == n {
			break
		}
		out = append(out, proto.ProjectUsage{Name: p.Name, SizeMB: p.SizeMB, LastUsedAt: p.LastUsedAt,
			Evicted: p.Evicted, LocalOnly: p.Origin == ""})
	}
	return out
}

// ---- stage 1: caches ----

func (d *Daemon) gcCaches() []gcItem {
	if d.gcx.caches != nil {
		return d.gcx.caches()
	}
	home, _ := os.UserHomeDir()
	if home == "" {
		return nil
	}
	var items []gcItem
	tool := func(name string, args []string, dirs ...string) {
		bin := lookPathIn(name, taskPath())
		if bin == "" {
			return
		}
		sum := func() int {
			n := 0
			for _, dir := range dirs {
				n += duMB(dir)
			}
			return n
		}
		items = append(items, gcItem{Kind: "cache", Target: name + " " + strings.Join(args, " "), SizeMB: sum,
			Do: func() error {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
				defer cancel()
				cmd := exec.CommandContext(ctx, bin, args...)
				cmd.Env = append(os.Environ(), "PATH="+taskPath())
				if out, err := cmd.CombinedOutput(); err != nil {
					return fmt.Errorf("%v: %s", err, firstN(strings.TrimSpace(string(out)), 200))
				}
				return nil
			}})
	}
	tool("npm", []string{"cache", "clean", "--force"}, filepath.Join(home, ".npm", "_cacache"))
	tool("pnpm", []string{"store", "prune"}, filepath.Join(home, ".local", "share", "pnpm", "store"), filepath.Join(home, "Library", "pnpm", "store"))
	tool("uv", []string{"cache", "prune"}, filepath.Join(home, ".cache", "uv"))
	// ~/.cache/* untouched for a week
	cdir := filepath.Join(home, ".cache")
	ents, _ := os.ReadDir(cdir)
	for _, e := range ents {
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) < gcCacheMaxAge {
			continue
		}
		path := filepath.Join(cdir, e.Name())
		items = append(items, gcItem{Kind: "cache", Target: path, Note: "untouched >7d",
			SizeMB: func() int { return duMB(path) }, Do: func() error { return os.RemoveAll(path) }})
	}
	return items
}

func lookPathIn(name, path string) string {
	for _, dir := range filepath.SplitList(path) {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}

// ---- stages 2 and 3: worktrees ----

func evictableStatus(s proto.TaskStatus) bool {
	return s == proto.StatusDone || s == proto.StatusFailed || s == proto.StatusStopped
}

func endedOrCreated(t proto.Task) time.Time {
	if t.EndedAt != nil {
		return *t.EndedAt
	}
	return t.CreatedAt
}

// gcWorktrees lists worktrees of finished tasks, oldest first. pushed=true: branch pushed
// (or task cleaned); pushed=false: never pushed and older than keep_days_unpushed.
func (d *Daemon) gcWorktrees(pushed bool) []gcItem {
	_, _, keepDays := d.gcLimits()
	cutoff := time.Now().Add(-time.Duration(keepDays) * 24 * time.Hour)
	all, _ := d.st.AllTasks()
	var cands []proto.Task
	for _, t := range all {
		if !evictableStatus(t.Status) || !dirExists(d.worktree(t.ID)) {
			continue
		}
		isPushed := t.PushedAt != nil || t.Cleaned
		if pushed && isPushed || !pushed && !isPushed && endedOrCreated(t).Before(cutoff) {
			cands = append(cands, t)
		}
	}
	sort.SliceStable(cands, func(i, j int) bool { return endedOrCreated(cands[i]).Before(endedOrCreated(cands[j])) })
	var items []gcItem
	for _, t := range cands {
		id := t.ID
		note := "branch pushed"
		if !pushed {
			note = "unpushed, branch kept in mirror"
		}
		items = append(items, gcItem{Kind: "worktree", Target: id + " (" + t.Project + ")", Note: note,
			SizeMB: func() int { return duMB(d.worktree(id)) },
			Do:     func() error { return d.evictWorktree(id, false) }})
	}
	return items
}

// evictWorktree removes a task's worktree, keeping the task row, log and branch (the
// branch lives in the mirror; uncommitted work is committed onto it first).
func (d *Daemon) evictWorktree(id string, allowNeedsInput bool) error {
	t, err := d.st.GetTask(id)
	if err != nil {
		return err
	}
	l := d.projectLock(t.Project)
	if !l.TryLock() {
		return errProjectInUse
	}
	defer l.Unlock()
	return d.evictWorktreeLocked(id, allowNeedsInput)
}

// evictWorktreeLocked is evictWorktree with the project lock already held exclusively.
func (d *Daemon) evictWorktreeLocked(id string, allowNeedsInput bool) error {
	t, err := d.st.GetTask(id) // re-read under the lock: a follow-up may have re-queued it
	if err != nil {
		return err
	}
	if !evictableStatus(t.Status) && !(allowNeedsInput && t.Status == proto.StatusNeedsInput) {
		return fmt.Errorf("task %s is %s", id, t.Status)
	}
	wt := d.worktree(id)
	if dirExists(wt) {
		if out, _ := gitT(wt, "status", "--porcelain"); out != "" {
			if err := ensureExclude(wt); err != nil {
				return fmt.Errorf("keeping uncommitted work: %w", err)
			}
			if _, err := gitT(wt, "add", "-A"); err != nil {
				return err
			}
			if _, err := gitT(wt, "commit", "-m", "chore(lidless): uncommitted changes from task "+id); err != nil {
				return fmt.Errorf("keeping uncommitted work: %w", err)
			}
		}
	}
	if p, err := d.st.GetProject(t.Project); err == nil {
		_, _ = gitT(p.Mirror, "worktree", "remove", "--force", wt)
		_, _ = gitT(p.Mirror, "worktree", "prune")
	}
	if err := os.RemoveAll(wt); err != nil {
		return err
	}
	_, err = d.st.Mutate(id, func(t *proto.Task) { t.Cleaned = true })
	return err
}

// ---- stage 4: mirrors ----

func (d *Daemon) gcMirrors(rep *proto.GCReport) []gcItem {
	_, _, keepDays := d.gcLimits()
	keep := time.Duration(keepDays) * 24 * time.Hour
	ps, _ := d.st.ListProjects()
	sort.SliceStable(ps, func(i, j int) bool { return ps[i].LastUsedAt.Before(ps[j].LastUsedAt) })
	var items []gcItem
	for _, p := range ps {
		p := p
		if p.Evicted || !dirExists(p.Mirror) {
			continue
		}
		if p.Origin == "" {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("project %s is local-only, %s, can't evict", p.Name, fmtMB(d.projectSizeMB(p))))
			continue
		}
		if d.st.ProjectActive(p.Name) {
			continue
		}
		if time.Since(p.LastUsedAt) < gcRecentlyUsed {
			continue
		}
		if ok, why := d.mirrorSafeToEvict(p, keep); !ok {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("project %s not evicted: %s", p.Name, why))
			continue
		}
		items = append(items, gcItem{Kind: "mirror", Target: p.Name, Note: "origin " + p.Origin + "; re-clones on next use",
			SizeMB: func() int {
				if cur, err := d.st.GetProject(p.Name); err == nil && cur.Evicted {
					return 0
				}
				return d.projectSizeMB(p)
			},
			Do: func() error { return d.evictMirror(p.Name, keep) }})
	}
	return items
}

func fmtMB(mb int) string {
	if mb >= 1024 {
		return fmt.Sprintf("%.1f GB", float64(mb)/1024)
	}
	return fmt.Sprintf("%d MB", mb)
}

// mirrorSafeToEvict: every task branch (whatever branch_prefix it was created with, plus
// anything under the default lidless/ and the current prefix) must be on origin (same tip) or
// older than keep.
func (d *Daemon) mirrorSafeToEvict(p proto.Project, keep time.Duration) (bool, string) {
	pats := []string{"refs/heads/lidless/"}
	if pre := strings.TrimSuffix(d.branchFor("x"), "x"); pre != "lidless/" {
		pats = append(pats, "refs/heads/"+pre)
	}
	ts, _ := d.st.TasksOfProject(p.Name)
	for _, t := range ts {
		if t.Branch != "" {
			pats = append(pats, "refs/heads/"+t.Branch)
		}
	}
	out, err := gitT(p.Mirror, append([]string{"for-each-ref", "--format=%(refname:short) %(objectname) %(committerdate:unix)"}, pats...)...)
	if err != nil {
		return false, err.Error()
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || seen[f[0]] {
			continue
		}
		seen[f[0]] = true
		name, sha := f[0], f[1]
		if ts, err := strconv.ParseInt(f[2], 10, 64); err == nil && time.Since(time.Unix(ts, 0)) > keep {
			continue
		}
		if remoteHas(p.Mirror, "refs/heads/"+name, sha) {
			continue
		}
		return false, fmt.Sprintf("branch %s is not on origin and younger than %dd", name, int(keep.Hours()/24))
	}
	return true, ""
}

// remoteHas reports whether origin has ref at exactly sha (false when origin is unreachable).
func remoteHas(mirror, ref, sha string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := git(ctx, mirror, "ls-remote", "--heads", "origin", ref)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[1] == ref && f[0] == sha {
			return true
		}
	}
	return false
}

func (d *Daemon) evictMirror(name string, keep time.Duration) error {
	l := d.projectLock(name)
	if !l.TryLock() {
		return errProjectInUse
	}
	defer l.Unlock()
	p, err := d.st.GetProject(name)
	if err != nil {
		return err
	}
	if p.Origin == "" {
		return errors.New("local-only project")
	}
	if d.st.ProjectActive(name) {
		return errors.New("project has running or queued tasks")
	}
	if time.Since(p.LastUsedAt) < gcRecentlyUsed {
		return errors.New("project used in the last 10 minutes")
	}
	if ok, why := d.mirrorSafeToEvict(p, keep); !ok {
		return errors.New(why)
	}
	ts, _ := d.st.TasksOfProject(name)
	for _, t := range ts {
		if dirExists(d.worktree(t.ID)) {
			if err := d.evictWorktreeLocked(t.ID, true); err != nil {
				return err
			}
		}
	}
	if err := os.RemoveAll(p.Mirror); err != nil {
		return err
	}
	d.st.SetProjectEvicted(name, true, 0)
	return nil
}

// ---- stage 5: logs ----

func (d *Daemon) gcLogs() []gcItem {
	all, _ := d.st.AllTasks() // oldest first
	var items []gcItem
	for _, t := range all {
		if !evictableStatus(t.Status) {
			continue
		}
		age := time.Since(endedOrCreated(t))
		lp := d.logPath(t.ID)
		gz := lp + ".gz"
		switch {
		case age > gcLogDeleteAge && isFile(gz):
			items = append(items, gcItem{Kind: "logs", Target: t.ID, Note: "delete archived log >180d",
				SizeMB: func() int { return int(fileSize(gz) >> 20) }, Do: func() error { return os.Remove(gz) }})
		case age > gcLogGzipAge && isFile(lp):
			items = append(items, gcItem{Kind: "logs", Target: t.ID, Note: "gzip log >90d",
				SizeMB: func() int { return int((fileSize(lp) + fileSize(gz)) >> 20) }, Do: func() error { return gzipFile(lp) }})
		}
	}
	return items
}

func isFile(p string) bool { st, err := os.Stat(p); return err == nil && !st.IsDir() }

// gzipFile replaces path with path.gz.
func gzipFile(path string) error {
	in, err := os.Open(path)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := path + ".gz.tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(out)
	if _, err := io.Copy(zw, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := zw.Close(); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path+".gz"); err != nil {
		return err
	}
	return os.Remove(path)
}

// ---- lazy mirror recreation ----

func mirrorOK(path string) bool { return isFile(filepath.Join(path, "HEAD")) }

// ensureMirror makes sure the project's bare mirror exists. An evicted or missing mirror
// is re-cloned lazily from origin (blobless); with no origin an empty bare mirror is
// recreated (the CLI push repopulates it).
func (d *Daemon) ensureMirror(p proto.Project) (proto.Project, error) {
	if mirrorOK(p.Mirror) {
		if p.Evicted {
			d.st.SetProjectEvicted(p.Name, false, p.SizeMB)
			p.Evicted = false
		}
		return p, nil
	}
	d.gcx.cloneMu.Lock()
	defer d.gcx.cloneMu.Unlock()
	if mirrorOK(p.Mirror) { // another caller got there first
		p.Evicted = false
		return p, nil
	}
	if err := d.ensureSpace(context.Background(), 1); err != nil {
		return p, err
	}
	_ = os.RemoveAll(p.Mirror)
	if err := os.MkdirAll(filepath.Dir(p.Mirror), 0o755); err != nil {
		return p, err
	}
	if p.Origin != "" {
		if _, err := gitT("", "clone", "--bare", "--filter=blob:none", p.Origin, p.Mirror); err != nil {
			_ = os.RemoveAll(p.Mirror)
			return p, fmt.Errorf("re-clone %s from %s: %w", p.Name, p.Origin, err)
		}
		// bare clones have no fetch refspec; add one so `git fetch` updates branches.
		_, _ = gitT(p.Mirror, "config", "remote.origin.fetch", "+refs/heads/*:refs/heads/*")
		if p.DefaultBranch != "" {
			if _, err := gitT(p.Mirror, "rev-parse", "--verify", "--quiet", "refs/heads/"+p.DefaultBranch); err == nil {
				_, _ = gitT(p.Mirror, "symbolic-ref", "HEAD", "refs/heads/"+p.DefaultBranch)
			}
		}
		log.Printf("gc: re-cloned mirror of %s from origin", p.Name)
	} else {
		if _, err := gitT("", "init", "--bare", "--initial-branch=main", p.Mirror); err != nil {
			return p, err
		}
		log.Printf("gc: recreated empty mirror of %s (no origin; push to repopulate)", p.Name)
	}
	d.st.SetProjectEvicted(p.Name, false, 0)
	p.Evicted = false
	return p, nil
}

// ---- notifications ----

// notifyText sends a plain notification (not tied to a task). Never fatal.
func (d *Daemon) notifyText(title, body, tags string) {
	d.send(ntfyMsg{Title: title, Body: body, Tags: tags})
}
