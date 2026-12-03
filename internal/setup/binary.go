package setup

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
	"github.com/theVedanta/lidless/internal/remote"
)

// boardArch maps `uname -m` to a Go arch ("" if unsupported).
func boardArch(uname string) string {
	switch strings.TrimSpace(uname) {
	case "aarch64", "arm64":
		return "arm64"
	case "x86_64", "amd64":
		return "amd64"
	}
	return ""
}

// FindLinuxBinary locates the linux/<arch> lidless binary to ship to the board: explicit
// (if non-empty), next to the running binary, ./dist, the running binary itself when it
// already is linux/<arch>, or the matching release asset (downloaded and checksum-verified
// into ~/.lidless/bin).
func FindLinuxBinary(explicit, arch string) (string, error) {
	if explicit != "" {
		if _, err := os.Stat(explicit); err != nil {
			return "", err
		}
		return explicit, nil
	}
	if arch == "" {
		arch = "arm64"
	}
	name := "lidless-linux-" + arch
	var cands []string
	if exe, err := os.Executable(); err == nil {
		cands = append(cands, filepath.Join(filepath.Dir(exe), name))
	}
	cands = append(cands, filepath.Join("dist", name), filepath.Join(remote.Dir(), "bin", proto.Version, name))
	for _, c := range cands {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	if runtime.GOOS == "linux" && runtime.GOARCH == arch {
		return os.Executable()
	}
	if !strings.HasPrefix(proto.Version, "v") {
		return "", fmt.Errorf("no %s next to this dev build: run `make install` (or `make dist`)", name)
	}
	return downloadRelease(proto.Version, name)
}

// downloadRelease fetches a release asset plus checksums.txt and verifies the sha256.
func downloadRelease(version, name string) (string, error) {
	base := "https://github.com/" + proto.Repo + "/releases/download/" + version + "/"
	c := &http.Client{Timeout: 5 * time.Minute}
	sums, err := httpGet(c, base+"checksums.txt", 1<<20)
	if err != nil {
		return "", err
	}
	want := ""
	sc := bufio.NewScanner(strings.NewReader(string(sums)))
	for sc.Scan() {
		if f := strings.Fields(sc.Text()); len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			want = f[0]
		}
	}
	if want == "" {
		return "", fmt.Errorf("%s is not in the %s release checksums", name, version)
	}
	b, err := httpGet(c, base+name, 200<<20)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	if hex.EncodeToString(h[:]) != want {
		return "", fmt.Errorf("checksum mismatch for %s %s", name, version)
	}
	dir := filepath.Join(remote.Dir(), "bin", version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p+".tmp", b, 0o755); err != nil {
		return "", err
	}
	return p, os.Rename(p+".tmp", p)
}

func httpGet(c *http.Client, url string, max int64) ([]byte, error) {
	resp, err := c.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("download %s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if int64(len(b)) > max {
		return nil, errors.New("download too large: " + url)
	}
	return b, err
}

// FileSHA returns the hex sha256 of a file.
func FileSHA(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
