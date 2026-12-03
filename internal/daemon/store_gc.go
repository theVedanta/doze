package daemon

import (
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

// InsertGCEvent records one eviction (or housekeeping) action.
func (s *Store) InsertGCEvent(e proto.GCEvent) error {
	_, err := s.db.Exec(`INSERT INTO gc_events (at,kind,target,freed_mb,note) VALUES (?,?,?,?,?)`,
		ms(e.At), e.Kind, e.Target, e.FreedMB, e.Note)
	return err
}

// ListGCEvents returns the most recent gc events, newest first.
func (s *Store) ListGCEvents(limit int) ([]proto.GCEvent, error) {
	rows, err := s.db.Query(`SELECT at,kind,target,freed_mb,note FROM gc_events ORDER BY at DESC, rowid DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []proto.GCEvent
	for rows.Next() {
		var e proto.GCEvent
		var at int64
		if err := rows.Scan(&at, &e.Kind, &e.Target, &e.FreedMB, &e.Note); err != nil {
			return nil, err
		}
		e.At = time.UnixMilli(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// TasksOfProject returns every task of a project, oldest first.
func (s *Store) TasksOfProject(project string) ([]proto.Task, error) {
	return s.queryTasks(`SELECT `+taskCols+` FROM tasks WHERE project=? ORDER BY created_at ASC, id`, project)
}

// AllTasks returns every task, oldest first.
func (s *Store) AllTasks() ([]proto.Task, error) {
	return s.queryTasks(`SELECT ` + taskCols + ` FROM tasks ORDER BY created_at ASC, id`)
}

// ProjectActive reports whether a project has a running or queued task.
func (s *Store) ProjectActive(project string) bool {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE project=? AND status IN ('running','queued')`, project).Scan(&n)
	return n > 0
}

// SetProjectSize caches the on-disk size of a project (mirror + worktrees).
func (s *Store) SetProjectSize(name string, mb int) {
	_, _ = s.db.Exec(`UPDATE projects SET size_mb=? WHERE name=?`, mb, name)
}

// SetProjectEvicted flips the evicted flag (and resets the cached size) without
// touching any other column.
func (s *Store) SetProjectEvicted(name string, evicted bool, mb int) {
	_, _ = s.db.Exec(`UPDATE projects SET evicted=?, size_mb=? WHERE name=?`, boolInt(evicted), mb, name)
}

// RecentTasksOfProject returns a project's newest tasks first.
func (s *Store) RecentTasksOfProject(project string, limit int) ([]proto.Task, error) {
	return s.queryTasks(`SELECT `+taskCols+` FROM tasks WHERE project=? ORDER BY created_at DESC, id LIMIT ?`, project, limit)
}

// ProjectTaskCounts returns, per project, the number of tasks in each status and when
// its newest task was created.
func (s *Store) ProjectTaskCounts() (map[string]TaskCounts, map[string]time.Time, error) {
	rows, err := s.db.Query(`SELECT project,status,COUNT(*),MAX(created_at) FROM tasks GROUP BY project,status`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	counts, last := map[string]TaskCounts{}, map[string]time.Time{}
	for rows.Next() {
		var p, st string
		var n int
		var at int64
		if err := rows.Scan(&p, &st, &n, &at); err != nil {
			return nil, nil, err
		}
		if counts[p] == nil {
			counts[p] = TaskCounts{}
		}
		counts[p][proto.TaskStatus(st)] = n
		if t := time.UnixMilli(at); t.After(last[p]) {
			last[p] = t
		}
	}
	return counts, last, rows.Err()
}
