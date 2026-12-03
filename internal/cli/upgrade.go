package cli

import (
	"errors"
	"flag"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/theVedanta/lidless/internal/proto"
	"github.com/theVedanta/lidless/internal/remote"
	"github.com/theVedanta/lidless/internal/setup"
)

const (
	// $HOME expands on the board, so the path matches the sudoers rule written by setup
	boardUpgradePath = "$HOME/" + proto.DataDirName + "/lidless-upgrade"
	upgradeCmd       = "sudo -n /usr/bin/install -m 0755 " + boardUpgradePath + " /usr/local/bin/lidless && sudo -n /usr/bin/systemctl restart lidless"
	noSudoRuleMsg    = "board needs the upgrade rule once: run `lidless setup` (asks the sudo password), then `lidless upgrade` works without it"
)

// sudoDenied reports whether ssh output looks like the sudo rule is missing.
func sudoDenied(out string) bool {
	o := strings.ToLower(out)
	return strings.Contains(o, "a password is required") || strings.Contains(o, "not allowed") ||
		strings.Contains(o, "may not run sudo") || strings.Contains(o, "no tty present")
}

func boardVersion(cfg *remote.Config) string {
	resp, err := cfg.Call(proto.Request{Op: "status"})
	if err != nil || resp.Status == nil {
		return ""
	}
	return resp.Status.QVersion
}

func cmdUpgrade(args []string) error {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	binary := fs.String("binary", "", "linux lidless binary to upload")
	if _, err := parseFlags(fs, args); err != nil {
		return err
	}
	cfg, err := load()
	if err != nil {
		return err
	}
	arch := "arm64"
	if out, err := remote.SSH(cfg.User, cfg.Host, false, "uname -m").Output(); err == nil && strings.TrimSpace(string(out)) == "x86_64" {
		arch = "amd64"
	}
	bin, err := setup.FindLinuxBinary(*binary, arch)
	if err != nil {
		return fmt.Errorf("%v (or pass --binary dist/lidless-linux-%s)", err, arch)
	}
	sum, err := setup.FileSHA(bin)
	if err != nil {
		return err
	}
	out, _ := remote.SSH(cfg.User, cfg.Host, false, "sha256sum /usr/local/bin/lidless 2>/dev/null").Output()
	if f := strings.Fields(string(out)); len(f) > 0 && f[0] == sum {
		fmt.Println("board already runs this build")
		return nil
	}
	before := boardVersion(cfg)

	args2 := append(remote.SSHOpts(), bin, cfg.User+"@"+cfg.Host+":"+proto.DataDirName+"/lidless-upgrade")
	if o, err := exec.Command("scp", args2...).CombinedOutput(); err != nil {
		return fmt.Errorf("upload: %s", firstErrLine(string(o), err))
	}
	o, err := remote.SSH(cfg.User, cfg.Host, false, upgradeCmd).CombinedOutput()
	if err != nil {
		if sudoDenied(string(o)) {
			return errors.New(noSudoRuleMsg)
		}
		return fmt.Errorf("upgrade: %s", firstErrLine(string(o), err))
	}

	var after string
	for i := 0; i < 30; i++ {
		time.Sleep(time.Second)
		if after = boardVersion(cfg); after != "" {
			break
		}
	}
	if after == "" {
		return errors.New("daemon did not come back within 30s: ssh to the board and check `systemctl status lidless`")
	}
	fmt.Printf("upgraded lidless on the board: %s -> %s\n", orUnknown(before), after)
	return nil
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}
