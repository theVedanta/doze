package daemon

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

const b32 = "abcdefghijklmnopqrstuvwxyz234567"

func (d *Daemon) newID() (string, error) {
	for i := 0; i < 20; i++ {
		b := make([]byte, 6)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		for j := range b {
			b[j] = b32[int(b[j])%32]
		}
		id := string(b)
		if _, err := d.st.GetTask(id); errors.Is(err, ErrNotFound) {
			return id, nil
		}
	}
	return "", errors.New("could not allocate task id")
}

// createRun handles `run`: a new task, or a follow-up when ContinueID is set.
// It returns the task and the log offset from which this run's output starts.
func (d *Daemon) createRun(req proto.Request) (proto.Task, int64, error) {
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		return proto.Task{}, 0, errors.New("empty prompt")
	}
	if req.ContinueID != "" {
		t, err := d.st.GetTask(req.ContinueID)
		if err != nil {
			return t, 0, err
		}
		if !t.Status.Terminal() {
			return t, 0, fmt.Errorf("task %s is %s; wait for it to finish or stop it", t.ID, t.Status)
		}
		if t.SessionID == "" {
			return t, 0, fmt.Errorf("task %s has no session to resume", t.ID)
		}
		l := d.projectLock(t.Project) // gc must not evict the worktree while we re-queue
		l.RLock()
		defer l.RUnlock()
		d.st.TouchProject(t.Project)
		restoreLog(d.logPath(t.ID)) // gc may have gzipped an old log: keep one history
		off := fileSize(d.logPath(t.ID))
		marker, _ := json.Marshal(map[string]any{"type": "q_followup", "prompt": prompt, "ts": time.Now().Unix()})
		if err := appendLine(d.logPath(t.ID), marker); err != nil {
			return t, 0, err
		}
		t, err = d.st.Mutate(t.ID, func(t *proto.Task) {
			t.Status, t.EndedAt, t.Error, t.Cleaned = proto.StatusQueued, nil, "", false
			t.PublishError = "" // re-published when this run finishes
		})
		if err != nil {
			return t, 0, err
		}
		d.enqueue(t.ID)
		return t, off, nil
	}

	pname := req.Project
	if pname == "" {
		ps, _ := d.st.ListProjects()
		if len(ps) != 1 {
			return proto.Task{}, 0, errors.New("project required")
		}
		pname = ps[0].Name
	}
	// Hold the project lock (shared) from mirror use until the task row is queued, so gc
	// cannot evict the mirror between ensureMirror and the worktree add in runTask.
	l := d.projectLock(pname)
	l.RLock()
	defer l.RUnlock()
	p, err := d.st.GetProject(pname)
	if errors.Is(err, ErrNotFound) && req.BaseRef == "" {
		// `lidless -p <new> "..."` on a fresh board: create an empty project with an initial commit.
		p, err = d.createSeededProject(pname)
	}
	if err != nil {
		return proto.Task{}, 0, err
	}
	d.st.TouchProject(p.Name)                   // LRU for disk eviction
	if p, err = d.ensureMirror(p); err != nil { // lazy re-clone of an evicted mirror
		return proto.Task{}, 0, err
	}
	if fresh, ferr := d.st.GetProject(p.Name); ferr == nil {
		p = fresh // pick up last_used_at/evicted so later full-row writes don't clobber them
	}
	base := req.BaseRef
	if base == "" {
		base = "HEAD"
		if p.Origin != "" { // no explicit base: start from origin's default branch
			if ref, ferr := d.fetchBase(p); ferr == nil {
				base = ref
			} else {
				log.Printf("run %s: fetching origin base failed, using mirror HEAD: %v", p.Name, ferr)
			}
		}
	}
	sha, err := gitT(p.Mirror, "rev-parse", "--verify", base+"^{commit}")
	if err != nil {
		if req.BaseRef == "" {
			return proto.Task{}, 0, fmt.Errorf("project %s has no commits yet; push first", p.Name)
		}
		return proto.Task{}, 0, fmt.Errorf("base ref %s: %w", base, err)
	}
	id := req.TaskID
	if id == "" {
		if id, err = d.newID(); err != nil {
			return proto.Task{}, 0, err
		}
	} else if !idRe.MatchString(id) {
		return proto.Task{}, 0, fmt.Errorf("invalid task id %q", id)
	} else if _, err := d.st.GetTask(id); err == nil {
		return proto.Task{}, 0, fmt.Errorf("task %s already exists", id)
	}
	t := proto.Task{ID: id, Project: p.Name, Prompt: prompt, Status: proto.StatusQueued,
		Branch: d.branchFor(id), CreatedAt: time.Now(), BaseSHA: sha, Source: req.Source}
	if err := os.MkdirAll(d.taskDir(id), 0o755); err != nil {
		return t, 0, err
	}
	if err := d.st.InsertTask(t); err != nil {
		return t, 0, err
	}
	d.enqueue(id)
	return t, 0, nil
}

func appendLine(path string, line []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(append(line, '\n'))
	return err
}

func (d *Daemon) stopTask(id string) (proto.Task, error) {
	t, err := d.st.GetTask(id)
	if err != nil {
		return t, err
	}
	switch t.Status {
	case proto.StatusQueued:
		now := time.Now()
		return d.st.Mutate(id, func(t *proto.Task) {
			if t.Status == proto.StatusQueued {
				t.Status, t.EndedAt = proto.StatusStopped, &now
			}
		})
	case proto.StatusRunning:
		d.mu.Lock()
		d.stopReq[id] = true
		d.mu.Unlock()
		d.killTask(id)
		for i := 0; i < 50; i++ { // wait up to 10s for finalisation
			time.Sleep(200 * time.Millisecond)
			if t, err = d.st.GetTask(id); err == nil && t.Status != proto.StatusRunning {
				break
			}
		}
		return t, err
	}
	return t, fmt.Errorf("task %s is %s, not running", id, t.Status)
}

func (d *Daemon) diff(id string) (diff, summary string, err error) {
	t, err := d.st.GetTask(id)
	if err != nil {
		return "", "", err
	}
	p, err := d.st.GetProject(t.Project)
	if err != nil {
		return "", "", err
	}
	base := t.BaseSHA
	if mb, e := gitT(p.Mirror, "merge-base", t.BaseSHA, t.Branch); e == nil && mb != "" {
		base = mb
	}
	summary, _ = gitT(p.Mirror, "log", "--oneline", base+".."+t.Branch)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// git() trims; keep the trailing newline so the diff stays applicable.
	out, err := gitRaw(ctx, p.Mirror, "diff", base+".."+t.Branch)
	return out, summary, err
}

func (d *Daemon) cleanup(id string) (proto.Task, error) {
	t, err := d.st.GetTask(id)
	if err != nil {
		return t, err
	}
	if t.Status == proto.StatusRunning || t.Status == proto.StatusQueued {
		return t, fmt.Errorf("task %s is %s", id, t.Status)
	}
	if p, err := d.st.GetProject(t.Project); err == nil {
		_, _ = gitT(p.Mirror, "worktree", "remove", "--force", d.worktree(id))
		_, _ = gitT(p.Mirror, "worktree", "prune")
		// the base ref the CLI pushed is no longer needed (BaseSHA is kept on the task).
		_, _ = gitT(p.Mirror, "update-ref", "-d", "refs/lidless/base/"+id)
	}
	_ = os.RemoveAll(d.worktree(id))
	return d.st.Mutate(id, func(t *proto.Task) { t.Cleaned = true })
}

// ---- projects ----

func (d *Daemon) mirrorPath(name string) string {
	return filepath.Join(d.dir, "mirrors", name+".git")
}

func (d *Daemon) addProject(req proto.Request) (proto.Project, error) {
	name := req.Name
	if name == "" {
		name = baseName(req.URL)
	}
	if name == "" {
		name = baseName(req.Remote)
	}
	if !nameRe.MatchString(name) {
		return proto.Project{}, fmt.Errorf("invalid project name %q", name)
	}
	if _, err := d.st.GetProject(name); err == nil {
		return proto.Project{}, fmt.Errorf("project %s already exists", name)
	}
	remote := req.Remote
	if remote == "" {
		remote = normalizeRemote(req.URL)
	} else {
		remote = normalizeRemote(remote)
	}
	mirror := d.mirrorPath(name)
	if _, err := os.Stat(mirror); err == nil {
		return proto.Project{}, fmt.Errorf("mirror %s already exists on disk", mirror)
	}
	origin := proto.HTTPSOrigin(req.URL)
	if origin == "" {
		origin = proto.HTTPSOrigin(req.OriginURL)
	}
	cloneFrom := req.URL
	if origin != "" && req.URL != "" {
		cloneFrom = origin // the board authenticates over https, not ssh
	}
	if err := d.initMirror(mirror, cloneFrom); err != nil {
		_ = os.RemoveAll(mirror)
		return proto.Project{}, err
	}
	p := proto.Project{Name: name, Remote: remote, URL: req.URL, Mirror: mirror, CreatedAt: time.Now()}
	if err := d.st.InsertProject(p); err != nil {
		return p, err
	}
	if origin != "" {
		if err := d.syncOrigin(&p, origin); err != nil {
			log.Printf("projects.add %s: origin %s: %v", name, origin, err)
		}
	}
	return p, nil
}

// createSeededProject registers a new local-only project whose mirror has one empty
// commit on main, so tasks can branch from it.
func (d *Daemon) createSeededProject(name string) (proto.Project, error) {
	if !nameRe.MatchString(name) {
		return proto.Project{}, fmt.Errorf("invalid project name %q", name)
	}
	mirror := d.mirrorPath(name)
	if _, err := os.Stat(mirror); err == nil {
		return proto.Project{}, fmt.Errorf("mirror %s already exists on disk", mirror)
	}
	if err := d.initMirror(mirror, ""); err != nil {
		_ = os.RemoveAll(mirror)
		return proto.Project{}, err
	}
	tree, err := gitT(mirror, "hash-object", "-w", "-t", "tree", os.DevNull)
	if err == nil {
		var c string
		if c, err = gitT(mirror, "commit-tree", tree, "-m", "chore: initial commit"); err == nil {
			_, err = gitT(mirror, "update-ref", "refs/heads/main", c)
		}
	}
	if err != nil {
		_ = os.RemoveAll(mirror)
		return proto.Project{}, err
	}
	p := proto.Project{Name: name, Mirror: mirror, CreatedAt: time.Now()}
	return p, d.st.InsertProject(p)
}

func (d *Daemon) initMirror(mirror, url string) error {
	if err := d.ensureSpace(context.Background(), 1); err != nil {
		return err
	}
	if url != "" {
		if _, err := gitT("", "clone", "--bare", url, mirror); err != nil {
			return err
		}
		// bare clones have no fetch refspec; add one so `git fetch` updates branches.
		_, err := gitT(mirror, "config", "remote.origin.fetch", "+refs/heads/*:refs/heads/*")
		return err
	}
	if _, err := gitT("", "init", "--bare", "--initial-branch=main", mirror); err != nil {
		return err
	}
	return nil
}

func (d *Daemon) ensureProjectBase(req proto.Request) (proto.Project, error) {
	remote := normalizeRemote(req.Remote)
	if remote == "" {
		remote = normalizeRemote(req.URL)
	}
	if p, ok := d.st.ProjectByRemote(remote); ok {
		return d.ensureMirror(p)
	}
	if req.Name != "" {
		if p, err := d.st.GetProject(req.Name); err == nil && (p.Remote == "" || p.Remote == remote) {
			return d.ensureMirror(p)
		}
	}
	name := req.Name
	if name == "" {
		name = baseName(remote)
	}
	if !nameRe.MatchString(name) {
		return proto.Project{}, fmt.Errorf("invalid project name %q", name)
	}
	base := name
	for i := 2; ; i++ {
		if _, err := d.st.GetProject(name); errors.Is(err, ErrNotFound) {
			break
		}
		name = fmt.Sprintf("%s-%d", base, i)
	}
	// Empty bare mirror: the CLI pushes into it. URL is intentionally not cloned here.
	return d.addProject(proto.Request{Name: name, Remote: remote})
}

// ---- log tailing ----

// tailLog calls fn for each complete line of log.jsonl from offset. With follow it keeps
// polling until the task is terminal, then drains once more.
func (d *Daemon) tailLog(ctx context.Context, id string, offset int64, follow bool, fn func(line string) error) error {
	var f *os.File
	defer func() {
		if f != nil {
			f.Close()
		}
	}()
	var pending []byte
	buf := make([]byte, 64<<10)
	emit := func() error {
		for {
			n, _ := f.Read(buf)
			if n == 0 {
				return nil
			}
			pending = append(pending, buf[:n]...)
			for {
				i := indexByte(pending, '\n')
				if i < 0 {
					break
				}
				if err := fn(string(pending[:i])); err != nil {
					return err
				}
				pending = pending[i+1:]
			}
		}
	}
	for {
		if f == nil {
			if nf, err := os.Open(d.logPath(id)); err == nil {
				f = nf
				_, _ = f.Seek(offset, io.SeekStart)
			} else if gz := d.logPath(id) + ".gz"; isFile(gz) {
				// gc archived this (old, terminal) task's log: replay it read-only.
				return replayGzipLog(gz, offset, fn)
			}
		}
		if f != nil {
			if err := emit(); err != nil {
				return err
			}
		}
		if !follow {
			return nil
		}
		t, err := d.st.GetTask(id)
		if err != nil {
			return err
		}
		if t.Status.Terminal() {
			if f != nil {
				return emit()
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// replayGzipLog calls fn for each line of a gzipped log, skipping the first offset bytes
// of the uncompressed stream.
func replayGzipLog(path string, offset int64, fn func(line string) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer zr.Close()
	if offset > 0 {
		if _, err := io.CopyN(io.Discard, zr, offset); err != nil {
			return nil
		}
	}
	sc := bufio.NewScanner(zr)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	for sc.Scan() {
		if err := fn(sc.Text()); err != nil {
			return err
		}
	}
	return sc.Err()
}

// restoreLog un-gzips path.gz back to path when only the archive exists (a follow-up on
// a task whose log gc archived), so the new run appends to the full history instead of
// starting a fresh log that a later gzip would overwrite the archive with.
func restoreLog(path string) {
	gz := path + ".gz"
	if isFile(path) || !isFile(gz) {
		return
	}
	in, err := os.Open(gz)
	if err != nil {
		return
	}
	defer in.Close()
	zr, err := gzip.NewReader(in)
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return
	}
	if _, err := io.Copy(out, zr); err != nil || out.Close() != nil {
		out.Close()
		os.Remove(tmp)
		return
	}
	if os.Rename(tmp, path) == nil {
		os.Remove(gz)
	}
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

// taskDetail fills the extra fields of a `get` response: the commit list of the task
// branch and, for failed tasks, the tail of stderr.log.
func (d *Daemon) taskDetail(t proto.Task) (commits []string, stderrTail string) {
	if p, err := d.st.GetProject(t.Project); err == nil && t.BaseSHA != "" {
		base := t.BaseSHA
		if mb, e := gitT(p.Mirror, "merge-base", t.BaseSHA, t.Branch); e == nil && mb != "" {
			base = mb
		}
		if out, err := gitT(p.Mirror, "log", "--oneline", base+".."+t.Branch); err == nil && out != "" {
			commits = strings.Split(out, "\n")
		}
	}
	if t.Status == proto.StatusFailed {
		b, _ := os.ReadFile(filepath.Join(d.taskDir(t.ID), "stderr.log"))
		ls := strings.Split(strings.TrimSpace(string(b)), "\n")
		if len(ls) > 5 {
			ls = ls[len(ls)-5:]
		}
		stderrTail = strings.TrimSpace(strings.Join(ls, "\n"))
	}
	return
}
