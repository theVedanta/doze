package daemon

import (
	"database/sql"
	"time"
)

// migratePush creates the web push subscription table (one row per browser/device).
func migratePush(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS push_subs (
  endpoint TEXT PRIMARY KEY,
  p256dh TEXT NOT NULL,
  auth TEXT NOT NULL,
  ua TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
)`)
	return err
}

// SavePushSub inserts or refreshes a subscription (keys can change for an endpoint).
func (s *Store) SavePushSub(p pushSub, ua string) error {
	_, err := s.db.Exec(`INSERT INTO push_subs (endpoint,p256dh,auth,ua,created_at) VALUES (?,?,?,?,?)
ON CONFLICT(endpoint) DO UPDATE SET p256dh=excluded.p256dh, auth=excluded.auth, ua=excluded.ua`,
		p.Endpoint, p.Keys.P256dh, p.Keys.Auth, firstN(ua, 200), time.Now().Unix())
	return err
}

// DeletePushSub removes a subscription; deleting an unknown endpoint is not an error.
func (s *Store) DeletePushSub(endpoint string) error {
	_, err := s.db.Exec(`DELETE FROM push_subs WHERE endpoint=?`, endpoint)
	return err
}

// ListPushSubs returns every subscription, oldest first.
func (s *Store) ListPushSubs() ([]pushSub, error) {
	rows, err := s.db.Query(`SELECT endpoint,p256dh,auth FROM push_subs ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pushSub
	for rows.Next() {
		var p pushSub
		if err := rows.Scan(&p.Endpoint, &p.Keys.P256dh, &p.Keys.Auth); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PushSubCount is the number of subscribed devices.
func (s *Store) PushSubCount() int {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM push_subs`).Scan(&n)
	return n
}
