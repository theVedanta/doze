package setup

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/theVedanta/lidless/internal/remote"
)

// The UNO Q shows up over USB-C as an adb device. adb is the only thing setup needs from
// the Android platform-tools; when it is missing it is fetched once into ~/.lidless.

func adbLocal() string {
	exe := "adb"
	if runtime.GOOS == "windows" {
		exe = "adb.exe"
	}
	return filepath.Join(remote.Dir(), "platform-tools", exe)
}

// adbBin is the adb to run: PATH first, then the copy setup downloaded.
func adbBin() string {
	if p, err := exec.LookPath("adb"); err == nil {
		return p
	}
	if st, err := os.Stat(adbLocal()); err == nil && !st.IsDir() {
		return adbLocal()
	}
	return ""
}

func platformToolsURL() (string, error) {
	switch {
	case runtime.GOOS == "darwin":
		return "https://dl.google.com/android/repository/platform-tools-latest-darwin.zip", nil
	case runtime.GOOS == "linux" && runtime.GOARCH == "amd64":
		return "https://dl.google.com/android/repository/platform-tools-latest-linux.zip", nil
	case runtime.GOOS == "windows":
		return "https://dl.google.com/android/repository/platform-tools-latest-windows.zip", nil
	}
	return "", errors.New("no prebuilt adb for this platform; install it with your package manager (e.g. sudo apt install adb)")
}

// fetchADB downloads platform-tools and unpacks it into ~/.lidless/platform-tools.
func fetchADB() error {
	url, err := platformToolsURL()
	if err != nil {
		return err
	}
	c := &http.Client{Timeout: 3 * time.Minute}
	resp, err := c.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("download %s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 200<<20))
	if err != nil {
		return err
	}
	return unzipTo(b, remote.Dir())
}

func unzipTo(b []byte, dest string) error {
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return err
	}
	for _, f := range zr.File {
		name := filepath.Clean(f.Name)
		if !strings.HasPrefix(name, "platform-tools") || strings.Contains(name, "..") || filepath.IsAbs(name) {
			continue
		}
		p := filepath.Join(dest, name)
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if f.Mode()&0o111 != 0 {
			mode = 0o755
		}
		w, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err == nil {
			_, err = io.Copy(w, rc)
			w.Close()
		}
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
