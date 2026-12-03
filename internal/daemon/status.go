package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
)

// parseCPUStat reads the aggregate "cpu" line of /proc/stat.
func parseCPUStat(text string) (idle, total uint64, ok bool) {
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 || f[0] != "cpu" {
			continue
		}
		for i, s := range f[1:] {
			v, err := strconv.ParseUint(s, 10, 64)
			if err != nil {
				return 0, 0, false
			}
			if i < 8 { // user nice system idle iowait irq softirq steal
				total += v
			}
			if i == 3 || i == 4 {
				idle += v
			}
		}
		return idle, total, true
	}
	return 0, 0, false
}

func cpuPercent(i0, t0, i1, t1 uint64) float64 {
	if t1 <= t0 {
		return 0
	}
	return 100 * (1 - float64(i1-i0)/float64(t1-t0))
}

type meminfo struct{ MemTotal, MemUsed, SwapTotal, SwapUsed int }

// parseMeminfo returns MB values; used = MemTotal - MemAvailable.
func parseMeminfo(text string) meminfo {
	kb := map[string]int{}
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 {
			v, _ := strconv.Atoi(f[1])
			kb[strings.TrimSuffix(f[0], ":")] = v
		}
	}
	avail, ok := kb["MemAvailable"]
	if !ok {
		avail = kb["MemFree"] + kb["Buffers"] + kb["Cached"]
	}
	return meminfo{
		MemTotal: kb["MemTotal"] / 1024, MemUsed: (kb["MemTotal"] - avail) / 1024,
		SwapTotal: kb["SwapTotal"] / 1024, SwapUsed: (kb["SwapTotal"] - kb["SwapFree"]) / 1024,
	}
}

func parseLoad1(text string) float64 {
	f := strings.Fields(text)
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return v
}

func parseUptime(text string) (time.Duration, bool) {
	f := strings.Fields(text)
	if len(f) == 0 {
		return 0, false
	}
	v, err := strconv.ParseFloat(f[0], 64)
	return time.Duration(v * float64(time.Second)), err == nil
}

func formatUptime(d time.Duration) string {
	m := int(d.Minutes())
	days, hours, mins := m/1440, m%1440/60, m%60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh %dm", days, hours, mins)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, mins)
	}
	return fmt.Sprintf("%dm", mins)
}

// parseMilliTemp converts a thermal_zone temp file ("48500") to Celsius.
func parseMilliTemp(text string) (float64, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil {
		return 0, false
	}
	return v / 1000, true
}

func readStr(p string) string { b, _ := os.ReadFile(p); return string(b) }

func (d *Daemon) status() proto.Status {
	s := proto.Status{QVersion: proto.Version, MaxConcurrent: d.config().MaxConcurrent}
	s.Hostname, _ = os.Hostname()
	if i0, t0, ok := parseCPUStat(readStr("/proc/stat")); ok {
		time.Sleep(200 * time.Millisecond)
		if i1, t1, ok := parseCPUStat(readStr("/proc/stat")); ok {
			s.CPUPercent = cpuPercent(i0, t0, i1, t1)
		}
	}
	s.Load1 = parseLoad1(readStr("/proc/loadavg"))
	m := parseMeminfo(readStr("/proc/meminfo"))
	s.MemTotalMB, s.MemUsedMB, s.SwapTotalMB, s.SwapUsedMB = m.MemTotal, m.MemUsed, m.SwapTotal, m.SwapUsed
	zones, _ := filepath.Glob("/sys/class/thermal/thermal_zone*/temp")
	for _, z := range zones {
		if c, ok := parseMilliTemp(readStr(z)); ok && c > s.TempC {
			s.TempC = c
		}
	}
	var sf syscall.Statfs_t
	if syscall.Statfs(d.dir, &sf) == nil {
		s.DiskFreeGB = float64(uint64(sf.Bavail)*uint64(sf.Bsize)) / (1 << 30)
	}
	s.RootFreeGB = d.diskFS().FreeGB("/")
	s.Projects = d.topProjects(5)
	if up, ok := parseUptime(readStr("/proc/uptime")); ok {
		s.Uptime = formatUptime(up)
	}
	s.Running = d.st.CountStatus(proto.StatusRunning)
	s.Queued = d.st.CountStatus(proto.StatusQueued)
	s.ClaudeVersion = d.claudeVersion()
	s.QueuePaused, s.PauseReason = d.pauseState()
	s.WebURL, _ = d.webURL.Load().(string)
	s.HTTPSError = d.httpsError()
	s.PushDevices = d.st.PushSubCount()
	switch {
	case os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") != "":
		s.ClaudeAuth = "oauth"
	case os.Getenv("ANTHROPIC_API_KEY") != "":
		s.ClaudeAuth = "api_key"
	}
	return s
}

func (d *Daemon) claudeVersion() string {
	d.verMu.Lock()
	defer d.verMu.Unlock()
	if d.claudeVer != "" && time.Since(d.verAt) < 10*time.Minute {
		return d.claudeVer
	}
	cmd := exec.Command(d.config().ClaudeBin, "--version")
	cmd.Env = append(os.Environ(), "DISABLE_AUTOUPDATER=1")
	done := make(chan []byte, 1)
	go func() { out, _ := cmd.Output(); done <- out }()
	select {
	case out := <-done:
		d.claudeVer = strings.TrimSpace(string(out))
	case <-time.After(5 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		d.claudeVer = "unknown"
	}
	d.verAt = time.Now()
	return d.claudeVer
}
