package daemon

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ProjectAllowedExtra returns the project's extra --allowedTools rules (comma-separated).
func (s *Store) ProjectAllowedExtra(name string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT allowed_tools_extra FROM projects WHERE name=?`, name).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("project %q: %w", name, ErrNotFound)
	}
	return v, err
}

// AddProjectAllowed appends one rule to the project's extras (narrow write: only the
// allowed_tools_extra column, never a full-row update).
func (s *Store) AddProjectAllowed(name, rule string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := s.ProjectAllowedExtra(name)
	if err != nil {
		return err
	}
	for _, r := range splitRules(cur) {
		if r == rule {
			return nil
		}
	}
	next := strings.Trim(cur+","+rule, ",")
	_, err = s.db.Exec(`UPDATE projects SET allowed_tools_extra=? WHERE name=?`, next, name)
	return err
}

// phoneKVGet / phoneKVSet read and write the kv table (digest bookkeeping).
func (s *Store) phoneKVGet(k string) string {
	var v string
	_ = s.db.QueryRow(`SELECT v FROM kv WHERE k=?`, k).Scan(&v)
	return v
}

func (s *Store) phoneKVSet(k, v string) error {
	_, err := s.db.Exec(`INSERT INTO kv (k,v) VALUES (?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	return err
}
