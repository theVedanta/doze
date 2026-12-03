package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSweepTmp(t *testing.T) {
	d, _ := newTestDaemon(t)
	root := t.TempDir()
	old := tmpCacheRoots
	tmpCacheRoots = []string{root}
	t.Cleanup(func() { tmpCacheRoots = old })
	for _, n := range []string{"uvcache", "npmcache", "keep-me"} {
		os.MkdirAll(filepath.Join(root, n), 0o755)
		os.WriteFile(filepath.Join(root, n, "f"), make([]byte, 2048), 0o644)
	}
	if freed := d.sweepTmp(); freed != 4096 {
		t.Fatalf("freed %d", freed)
	}
	for n, want := range map[string]bool{"uvcache": false, "npmcache": false, "keep-me": true} {
		if _, err := os.Stat(filepath.Join(root, n)); (err == nil) != want {
			t.Errorf("%s exists=%v want %v", n, err == nil, want)
		}
	}
}
