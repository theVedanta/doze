package remote

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLastOK(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, ok := LastOK(); ok {
		t.Fatal("never contacted")
	}
	if !strings.Contains(OfflineMessage(), "last seen never") {
		t.Fatal(OfflineMessage())
	}
	MarkOK()
	at, ok := LastOK()
	if !ok || time.Since(at) > time.Minute {
		t.Fatalf("%v %v", at, ok)
	}
	// throttled: a second mark within a minute keeps the mtime
	old := time.Now().Add(-30 * time.Second)
	os.Chtimes(LastOKPath(), old, old)
	MarkOK()
	if at2, _ := LastOK(); !at2.Equal(old.Truncate(time.Nanosecond)) && at2.Sub(old) > time.Second {
		t.Fatal("not throttled")
	}
	// after a minute it refreshes
	older := time.Now().Add(-2 * time.Minute)
	os.Chtimes(LastOKPath(), older, older)
	MarkOKAt(LastOKPath(), time.Now())
	if at3, _ := LastOK(); time.Since(at3) > time.Minute {
		t.Fatal("not refreshed")
	}
	if !strings.Contains(OfflineMessage(), "board offline; last seen ") || strings.Contains(OfflineMessage(), "never") {
		t.Fatal(OfflineMessage())
	}
}

func TestIsOffline(t *testing.T) {
	for _, m := range []string{"board unreachable (q@h): x", "daemon not reachable: dial", "no answer in 15s"} {
		if !IsOffline(errors.New(m)) {
			t.Errorf("%q", m)
		}
	}
	if IsOffline(errors.New("task x not found")) || IsOffline(nil) {
		t.Fatal("daemon errors are not offline")
	}
}
