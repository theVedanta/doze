package daemon

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"github.com/theVedanta/lidless/internal/proto"
)

// Store is the SQLite-backed task/project store.
type Store struct {
	db *sql.DB
	mu sync.Mutex // serialises read-modify-write in Mutate
}

const schema = `
CREATE TABLE IF NOT EXISTS tasks (
  id TEXT PRIMARY KEY,
  project TEXT NOT NULL,
  prompt TEXT NOT NULL,
  status TEXT NOT NULL,
  branch TEXT NOT NULL,
  session_id TEXT NOT NULL DEFAULT '',
  cost REAL NOT NULL DEFAULT 0,
  turns INTEGER NOT NULL DEFAULT 0,
  result TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  commits INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  started_at INTEGER,
  ended_at INTEGER,
  cleaned INTEGER NOT NULL DEFAULT 0,
  base_sha TEXT NOT NULL DEFAULT '',
  denials TEXT NOT NULL DEFAULT '',
  question TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS tasks_created ON tasks(created_at);
CREATE TABLE IF NOT EXISTS projects (
  name TEXT PRIMARY KEY,
  remote TEXT NOT NULL DEFAULT '',
  url TEXT NOT NULL DEFAULT '',
  mirror TEXT NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS kv (k TEXT PRIMARY KEY, v TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS schedules (
  id TEXT PRIMARY KEY,
  project TEXT NOT NULL,
  prompt TEXT NOT NULL,
  cron TEXT NOT NULL,
  last_run_at INTEGER,
  last_task TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS gc_events (
  at INTEGER NOT NULL,
  kind TEXT NOT NULL,
  target TEXT NOT NULL,
  freed_mb INTEGER NOT NULL DEFAULT 0,
  note TEXT NOT NULL DEFAULT ''
);
`

var ErrNotFound = errors.New("not found")

func OpenStore(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	if err := migratePush(db); err != nil { // store_push.go
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

// migrate adds columns introduced after the first release to existing databases.
func migrate(db *sql.DB) error {
	if err := addColumns(db, "tasks", map[string]string{
		"denials": "TEXT NOT NULL DEFAULT ''", "question": "TEXT NOT NULL DEFAULT ''",
		"pr_url": "TEXT NOT NULL DEFAULT ''", "pushed_at": "INTEGER", "publish_error": "TEXT NOT NULL DEFAULT ''",
		"source": "TEXT NOT NULL DEFAULT ''", "title": "TEXT NOT NULL DEFAULT ''",
	}); err != nil {
		return err
	}
	return addColumns(db, "projects", map[string]string{
		"origin": "TEXT NOT NULL DEFAULT ''", "default_branch": "TEXT NOT NULL DEFAULT ''",
		"last_used_at": "INTEGER NOT NULL DEFAULT 0", "size_mb": "INTEGER NOT NULL DEFAULT 0",
		"evicted": "INTEGER NOT NULL DEFAULT 0", "publish": "TEXT NOT NULL DEFAULT ''",
		"preview_cmd": "TEXT NOT NULL DEFAULT ''", "allowed_tools_extra": "TEXT NOT NULL DEFAULT ''",
	})
}

// addColumns adds any missing columns (name -> SQL type/default) to table.
func addColumns(db *sql.DB, table string, cols map[string]string) error {
	have := map[string]bool{}
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		have[name] = true
	}
	rows.Close()
	for c, typ := range cols {
		if !have[c] {
			if _, err := db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + c + ` ` + typ); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) Close() error { return s.db.Close() }

func ms(t time.Time) int64 { return t.UnixMilli() }

func msPtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UnixMilli()
}

func fromMS(n sql.NullInt64) *time.Time {
	if !n.Valid {
		return nil
	}
	t := time.UnixMilli(n.Int64)
	return &t
}

const taskCols = `id,project,prompt,status,branch,session_id,cost,turns,result,error,commits,created_at,started_at,ended_at,cleaned,base_sha,denials,question,pr_url,pushed_at,publish_error,source,title`

type scanner interface{ Scan(...any) error }

func scanTask(r scanner) (proto.Task, error) {
	var t proto.Task
	var created int64
	var started, ended, pushed sql.NullInt64
	var cleaned int
	var status, denials string
	err := r.Scan(&t.ID, &t.Project, &t.Prompt, &status, &t.Branch, &t.SessionID, &t.CostUSD, &t.Turns,
		&t.Result, &t.Error, &t.Commits, &created, &started, &ended, &cleaned, &t.BaseSHA, &denials, &t.Question,
		&t.PRURL, &pushed, &t.PublishError, &t.Source, &t.Title)
	if err != nil {
		return t, err
	}
	if denials != "" {
		_ = json.Unmarshal([]byte(denials), &t.Denials)
	}
	t.Status = proto.TaskStatus(status)
	t.CreatedAt = time.UnixMilli(created)
	t.StartedAt = fromMS(started)
	t.EndedAt = fromMS(ended)
	t.PushedAt = fromMS(pushed)
	t.Cleaned = cleaned != 0
	t.FillElapsed()
	t.Title = t.DisplayTitle()
	return t, nil
}

func (s *Store) InsertTask(t proto.Task) error {
	_, err := s.db.Exec(`INSERT INTO tasks (`+taskCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.Project, t.Prompt, string(t.Status), t.Branch, t.SessionID, t.CostUSD, t.Turns, t.Result, t.Error,
		t.Commits, ms(t.CreatedAt), msPtr(t.StartedAt), msPtr(t.EndedAt), boolInt(t.Cleaned), t.BaseSHA, denialsJSON(t), t.Question,
		t.PRURL, msPtr(t.PushedAt), t.PublishError, t.Source, t.Title)
	return err
}

func denialsJSON(t proto.Task) string {
	if len(t.Denials) == 0 {
		return ""
	}
	b, _ := json.Marshal(t.Denials)
	return string(b)
}

func (s *Store) updateTask(t proto.Task) error {
	_, err := s.db.Exec(`UPDATE tasks SET project=?,prompt=?,status=?,branch=?,session_id=?,cost=?,turns=?,result=?,error=?,
		commits=?,started_at=?,ended_at=?,cleaned=?,base_sha=?,denials=?,question=?,pr_url=?,pushed_at=?,publish_error=?,source=?,title=? WHERE id=?`,
		t.Project, t.Prompt, string(t.Status), t.Branch, t.SessionID, t.CostUSD, t.Turns, t.Result, t.Error,
		t.Commits, msPtr(t.StartedAt), msPtr(t.EndedAt), boolInt(t.Cleaned), t.BaseSHA, denialsJSON(t), t.Question,
		t.PRURL, msPtr(t.PushedAt), t.PublishError, t.Source, t.Title, t.ID)
	return err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Store) GetTask(id string) (proto.Task, error) {
	t, err := scanTask(s.db.QueryRow(`SELECT `+taskCols+` FROM tasks WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return t, fmt.Errorf("task %s: %w", id, ErrNotFound)
	}
	return t, err
}

// Mutate atomically reads, modifies and writes back a task.
func (s *Store) Mutate(id string, fn func(*proto.Task)) (proto.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.GetTask(id)
	if err != nil {
		return t, err
	}
	fn(&t)
	t.FillElapsed()
	return t, s.updateTask(t)
}

func (s *Store) queryTasks(q string, args ...any) ([]proto.Task, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []proto.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListTasks returns tasks newest first.
func (s *Store) ListTasks(limit int) ([]proto.Task, error) {
	return s.queryTasks(`SELECT `+taskCols+` FROM tasks ORDER BY created_at DESC, id LIMIT ?`, limit)
}

// TasksByStatus returns tasks with a status, oldest first (FIFO).
func (s *Store) TasksByStatus(st proto.TaskStatus) ([]proto.Task, error) {
	return s.queryTasks(`SELECT `+taskCols+` FROM tasks WHERE status=? ORDER BY created_at ASC, id`, string(st))
}

func (s *Store) CountStatus(st proto.TaskStatus) int {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE status=?`, string(st)).Scan(&n)
	return n
}

const projectCols = `name,remote,url,mirror,created_at,origin,default_branch,last_used_at,size_mb,evicted,publish,preview_cmd`

func scanProject(r scanner) (proto.Project, error) {
	var p proto.Project
	var c, lu int64
	var ev int
	err := r.Scan(&p.Name, &p.Remote, &p.URL, &p.Mirror, &c, &p.Origin, &p.DefaultBranch, &lu, &p.SizeMB, &ev, &p.Publish, &p.PreviewCmd)
	p.CreatedAt = time.UnixMilli(c)
	if lu > 0 {
		p.LastUsedAt = time.UnixMilli(lu)
	}
	p.Evicted = ev != 0
	return p, err
}

func (s *Store) InsertProject(p proto.Project) error {
	_, err := s.db.Exec(`INSERT INTO projects (`+projectCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.Name, p.Remote, p.URL, p.Mirror, ms(p.CreatedAt), p.Origin, p.DefaultBranch, lastUsedMS(p),
		p.SizeMB, boolInt(p.Evicted), p.Publish, p.PreviewCmd)
	return err
}

func lastUsedMS(p proto.Project) int64 {
	if p.LastUsedAt.IsZero() {
		return 0
	}
	return ms(p.LastUsedAt)
}

// UpdateProject writes back every mutable project field. Daemon code must not call it
// with a copy read before a slow operation (it would clobber gc's last_used_at, size_mb and
// evicted); use the narrow Set* writers instead. Kept for tests and offline tooling.
func (s *Store) UpdateProject(p proto.Project) error {
	_, err := s.db.Exec(`UPDATE projects SET remote=?,url=?,mirror=?,origin=?,default_branch=?,last_used_at=?,size_mb=?,evicted=?,publish=?,preview_cmd=? WHERE name=?`,
		p.Remote, p.URL, p.Mirror, p.Origin, p.DefaultBranch, lastUsedMS(p), p.SizeMB, boolInt(p.Evicted), p.Publish, p.PreviewCmd, p.Name)
	return err
}

// SetProjectOrigin writes only origin and default_branch, so concurrent writers of other
// columns (last_used_at, size_mb, evicted by gc; publish/preview by projects.set) are
// never clobbered by a stale copy of the row.
func (s *Store) SetProjectOrigin(name, origin, defaultBranch string) error {
	_, err := s.db.Exec(`UPDATE projects SET origin=?,default_branch=? WHERE name=?`, origin, defaultBranch, name)
	return err
}

// SetProjectDefaultBranch writes only default_branch.
func (s *Store) SetProjectDefaultBranch(name, defaultBranch string) error {
	_, err := s.db.Exec(`UPDATE projects SET default_branch=? WHERE name=?`, defaultBranch, name)
	return err
}

// SetProjectPublish writes only the publish mode.
func (s *Store) SetProjectPublish(name, mode string) error {
	_, err := s.db.Exec(`UPDATE projects SET publish=? WHERE name=?`, mode, name)
	return err
}

// SetProjectPreview writes only the preview command.
func (s *Store) SetProjectPreview(name, cmd string) error {
	_, err := s.db.Exec(`UPDATE projects SET preview_cmd=? WHERE name=?`, cmd, name)
	return err
}

// TouchProject bumps last_used_at (LRU for disk eviction).
func (s *Store) TouchProject(name string) {
	_, _ = s.db.Exec(`UPDATE projects SET last_used_at=? WHERE name=?`, ms(time.Now()), name)
}

func (s *Store) GetProject(name string) (proto.Project, error) {
	p, err := scanProject(s.db.QueryRow(`SELECT `+projectCols+` FROM projects WHERE name=?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return p, fmt.Errorf("project %q: %w", name, ErrNotFound)
	}
	return p, err
}

func (s *Store) ListProjects() ([]proto.Project, error) {
	rows, err := s.db.Query(`SELECT ` + projectCols + ` FROM projects ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []proto.Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) ProjectByRemote(remote string) (proto.Project, bool) {
	if remote == "" {
		return proto.Project{}, false
	}
	ps, _ := s.ListProjects()
	for _, p := range ps {
		if p.Remote == remote {
			return p, true
		}
	}
	return proto.Project{}, false
}
