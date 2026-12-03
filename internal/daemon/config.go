package daemon

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// DefaultAllowedTools is the default claude --allowedTools list.
const DefaultAllowedTools = "Read,Edit,Write,Glob,Grep,Bash(git *),Bash(jj *),Bash(gh *),Bash(npm *),Bash(go *),Bash(python3 *),Bash(make *),Bash(ls *),Bash(cat *),Bash(node *),Bash(npx *),Bash(pnpm *),Bash(yarn *),Bash(tsc *),Bash(tsx *),Bash(rg *),Bash(uv *)"

// Config lives in <data>/config.json; missing keys take defaults.
type Config struct {
	MaxConcurrent int     `json:"max_concurrent"`
	MemoryMax     string  `json:"memory_max"`
	CPUQuota      string  `json:"cpu_quota"`
	AllowedTools  string  `json:"allowed_tools"`
	NtfyTopic     string  `json:"ntfy_topic"` // optional: also send to ntfy.sh/<topic> (web push is the default)
	WebURL        string  `json:"web_url"`
	WebPort       int     `json:"web_port"`
	ClaudeBin     string  `json:"claude_bin"`
	UseSystemd    *bool   `json:"use_systemd,omitempty"` // nil = auto-probe
	HangMinutes   int     `json:"hang_minutes"`
	MaxBudgetUSD  float64 `json:"max_budget_usd"` // 0 = unset
	// PermissionMode for board tasks. "auto" (default) lets Claude's classifier approve or
	// deny tool calls itself, so headless tasks don't stop at needs_input over a permission;
	// "acceptEdits" is the stricter allowlist-only mode.
	PermissionMode string `json:"permission_mode"`

	// disk self-management (gc.go)
	MinFreeGB        float64 `json:"min_free_gb"`        // default 3
	TargetFreeGB     float64 `json:"target_free_gb"`     // default 6
	GCIntervalMin    int     `json:"gc_interval_min"`    // default 60
	KeepDaysUnpushed int     `json:"keep_days_unpushed"` // default 14

	// publish on completion (publish.go)
	Publish      string `json:"publish"`                 // pr (default) | push | off
	BranchPrefix string `json:"branch_prefix"`           // default "lidless/"
	AgentTrailer *bool  `json:"agent_trailer,omitempty"` // nil = true

	// self-update (selfupdate.go): the GitHub repo lidless is built from on the board
	SelfRepo string `json:"self_repo"`

	// time zone for schedules (and digest_time): IANA name, default UTC
	TZ string `json:"tz"`

	// morning digest (digestpush.go): "" = off, e.g. "08:30" in the tz above
	DigestTime string `json:"digest_time"`

	// guardrails (guard.go, claudeupdate.go)
	DailyBudgetUSD        float64 `json:"daily_budget_usd"`             // 0 = off; rolling 24h across tasks
	ThermalPauseC         float64 `json:"thermal_pause_c"`              // default 80
	ThermalResumeC        float64 `json:"thermal_resume_c"`             // default 70
	ClaudeUpdateCheckDays int     `json:"claude_update_check_days"`     // default 7; <0 disables
	ClaudeAutoUpdate      bool    `json:"claude_auto_update"`           // install when a newer version exists
	ClaudeInstallCmd      string  `json:"claude_install_cmd,omitempty"` // default: official installer
	ClaudeLatestURL       string  `json:"claude_latest_url,omitempty"`  // default: official release channel
}

func (c *Config) applyDefaults() {
	c.applyGuardDefaults()
	switch c.Publish {
	case "pr", "push", "off":
	default:
		c.Publish = "pr"
	}
	if c.BranchPrefix == "" {
		c.BranchPrefix = "lidless/"
	}
	if c.MaxConcurrent <= 0 {
		c.MaxConcurrent = 2
	}
	if c.MemoryMax == "" {
		c.MemoryMax = "1500M"
	}
	if c.CPUQuota == "" {
		c.CPUQuota = "150%"
	}
	if c.AllowedTools == "" {
		c.AllowedTools = DefaultAllowedTools
	}
	if c.WebPort == 0 {
		c.WebPort = 80 // falls back to 7777 when the service may not bind low ports
	}
	if c.HangMinutes == 0 {
		c.HangMinutes = 15
	}
	if c.ClaudeBin == "" {
		c.ClaudeBin = defaultClaudeBin()
	}
	if c.MinFreeGB <= 0 {
		c.MinFreeGB = 3
	}
	if c.TargetFreeGB <= 0 {
		c.TargetFreeGB = 6
	}
	if c.GCIntervalMin <= 0 {
		c.GCIntervalMin = 60
	}
	if c.KeepDaysUnpushed <= 0 {
		c.KeepDaysUnpushed = 14
	}
}

func defaultClaudeBin() string {
	if h, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(h, ".local", "bin", "claude")
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	if p, err := exec.LookPath("claude"); err == nil {
		return p
	}
	return "claude"
}

func loadConfig(dir string) (Config, error) {
	var c Config
	path := filepath.Join(dir, "config.json")
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &c); err != nil {
			return c, err
		}
	case errors.Is(err, os.ErrNotExist):
	default:
		return c, err
	}
	hadBin := c.ClaudeBin != ""
	c.applyDefaults()
	if c.NtfyTopic == "" {
		c.NtfyTopic = os.Getenv("LIDLESS_NTFY_TOPIC")
	}
	if errors.Is(err, os.ErrNotExist) {
		out := c
		if !hadBin {
			out.ClaudeBin = "" // keep auto-detection dynamic
		}
		nb, _ := json.MarshalIndent(out, "", "  ")
		_ = os.WriteFile(path, nb, 0o600)
	}
	return c, nil
}

// reloadConfig re-reads <data>/config.json so `lidless config push` applies without a restart.
// It is a no-op when the file is missing or invalid (the current config stays).
func (d *Daemon) reloadConfig() {
	if _, err := os.Stat(filepath.Join(d.dir, "config.json")); err != nil {
		return
	}
	c, err := loadConfig(d.dir)
	if err != nil {
		return
	}
	d.cfgMu.Lock()
	d.cfg = c
	d.cfgMu.Unlock()
}

// config returns a snapshot of the current config.
func (d *Daemon) config() Config {
	d.cfgMu.RLock()
	defer d.cfgMu.RUnlock()
	return d.cfg
}

// loc is the configured schedule time zone (config tz); UTC when unset or invalid.
func (d *Daemon) loc() *time.Location {
	tz := d.config().TZ
	if tz == "" {
		return time.UTC
	}
	l, err := time.LoadLocation(tz)
	if err != nil {
		return time.UTC
	}
	return l
}

func (c Config) permissionMode() string {
	switch c.PermissionMode {
	case "acceptEdits", "auto", "dontAsk", "bypassPermissions":
		return c.PermissionMode
	}
	return "auto"
}
