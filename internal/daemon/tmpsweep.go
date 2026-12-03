package daemon

// /tmp on the board is a RAM-backed tmpfs. Claude's sandbox points package-manager caches
// there (/tmp/claude/uvcache, npmcache, ...), so a single Python or Node task can leave
// gigabytes of RAM pinned (and push the board into swap) long after it finished. When no
// task is running, those caches are deleted.

import (
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/theVedanta/lidless/internal/proto"
)

// tmpCacheRoots are the RAM-backed dirs whose cache subdirs are swept; swapped in tests.
var tmpCacheRoots = []string{"/tmp/claude", "/tmp/claude-" + uidStr()}

func uidStr() string { return strconv.Itoa(os.Getuid()) }

// isCacheDir matches the cache dirs tools create under the sandbox tmp dir.
func isCacheDir(name string) bool {
	n := strings.ToLower(name)
	return strings.HasSuffix(n, "cache") || strings.HasSuffix(n, "-cache") ||
		n == ".cache" || n == "pnpm-store" || n == "go-build"
}

// sweepTmp deletes tmpfs caches when the board is idle. Returns bytes freed.
func (d *Daemon) sweepTmp() int64 {
	if d.st.CountStatus(proto.StatusRunning) > 0 {
		return 0
	}
	var freed int64
	for _, root := range tmpCacheRoots {
		ents, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if !e.IsDir() || !isCacheDir(e.Name()) {
				continue
			}
			p := filepath.Join(root, e.Name())
			n := dirBytes(p)
			if os.RemoveAll(p) == nil {
				freed += n
			}
		}
	}
	if freed > 1<<20 {
		log.Printf("tmp: swept %d MB of caches from RAM-backed /tmp", freed>>20)
	}
	return freed
}

func dirBytes(p string) int64 {
	var n int64
	_ = filepath.WalkDir(p, func(_ string, e os.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			if fi, err := e.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}
