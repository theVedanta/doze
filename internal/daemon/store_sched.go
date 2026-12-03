package daemon

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

// InsertSchedule stores a new schedule.
func (s *Store) InsertSchedule(sc proto.Schedule) error {
	_, err := s.db.Exec(`INSERT INTO schedules (id,project,prompt,cron,last_run_at,last_task,created_at) VALUES (?,?,?,?,?,?,?)`,
		sc.ID, sc.Project, sc.Prompt, sc.Cron, msPtr(sc.LastRunAt), sc.LastTask, ms(sc.CreatedAt))
	return err
}

// ListSchedules returns all schedules, oldest first.
func (s *Store) ListSchedules() ([]proto.Schedule, error) {
	rows, err := s.db.Query(`SELECT id,project,prompt,cron,last_run_at,last_task,created_at FROM schedules ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []proto.Schedule
	for rows.Next() {
		var sc proto.Schedule
		var last sql.NullInt64
		var created int64
		if err := rows.Scan(&sc.ID, &sc.Project, &sc.Prompt, &sc.Cron, &last, &sc.LastTask, &created); err != nil {
			return nil, err
		}
		sc.LastRunAt = fromMS(last)
		sc.CreatedAt = time.UnixMilli(created)
		out = append(out, sc)
	}
	return out, rows.Err()
}

// DeleteSchedule removes a schedule; ErrNotFound when the id is unknown.
func (s *Store) DeleteSchedule(id string) error {
	res, err := s.db.Exec(`DELETE FROM schedules WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("schedule %s: %w", id, ErrNotFound)
	}
	return nil
}

// ScheduleExists reports whether a schedule id is in use.
func (s *Store) ScheduleExists(id string) bool {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM schedules WHERE id=?`, id).Scan(&n)
	return n > 0
}

// SetScheduleRun records that a schedule fired and which task it created.
func (s *Store) SetScheduleRun(id string, at time.Time, task string) error {
	_, err := s.db.Exec(`UPDATE schedules SET last_run_at=?, last_task=? WHERE id=?`, ms(at), task, id)
	return err
}

// CostRow is the cost of one task that has ended.
type CostRow struct {
	Project string
	At      time.Time
	USD     float64
}

// EndedCostSince lists the cost of every task that ended at or after since.
func (s *Store) EndedCostSince(since time.Time) ([]CostRow, error) {
	rows, err := s.db.Query(`SELECT project,ended_at,cost FROM tasks WHERE ended_at IS NOT NULL AND ended_at>=?`, ms(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CostRow
	for rows.Next() {
		var r CostRow
		var at int64
		if err := rows.Scan(&r.Project, &at, &r.USD); err != nil {
			return nil, err
		}
		r.At = time.UnixMilli(at)
		out = append(out, r)
	}
	return out, rows.Err()
}

// CostSince is the summed cost of tasks that ended at or after since.
func (s *Store) CostSince(since time.Time) float64 {
	var v sql.NullFloat64
	_ = s.db.QueryRow(`SELECT SUM(cost) FROM tasks WHERE ended_at IS NOT NULL AND ended_at>=?`, ms(since)).Scan(&v)
	return v.Float64
}

func (s *Store) schedKVGet(k string) string {
	var v string
	_ = s.db.QueryRow(`SELECT v FROM kv WHERE k=?`, k).Scan(&v)
	return v
}

func (s *Store) schedKVSet(k, v string) error {
	_, err := s.db.Exec(`INSERT INTO kv (k,v) VALUES (?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	return err
}
