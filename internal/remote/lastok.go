package remote

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LastOKPath is the file whose mtime records the last successful board contact.
func LastOKPath() string { return filepath.Join(Dir(), "last_ok") }

// MarkOK records a successful board contact (throttled to once a minute).
func MarkOK() { MarkOKAt(LastOKPath(), time.Now()) }

// MarkOKAt is MarkOK for an explicit path and time.
func MarkOKAt(path string, now time.Time) {
	if fi, err := os.Stat(path); err == nil && now.Sub(fi.ModTime()) < time.Minute {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	if os.WriteFile(path, []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o600) == nil {
		_ = os.Chtimes(path, now, now)
	}
}

// LastOK returns the time of the last successful board contact.
func LastOK() (time.Time, bool) {
	fi, err := os.Stat(LastOKPath())
	if err != nil {
		return time.Time{}, false
	}
	return fi.ModTime(), true
}

// IsOffline reports whether err means the board could not be reached (as opposed to the
// daemon answering with an error).
func IsOffline(err error) bool {
	if err == nil {
		return false
	}
	m := err.Error()
	return strings.Contains(m, "board unreachable") || strings.Contains(m, "daemon not reachable") ||
		strings.Contains(m, "no answer in") || strings.Contains(m, "executable file not found")
}

// OfflineMessage is "board offline; last seen <time>".
func OfflineMessage() string {
	if t, ok := LastOK(); ok {
		return "board offline; last seen " + t.Local().Format("Jan 2 15:04")
	}
	return "board offline; last seen never"
}
