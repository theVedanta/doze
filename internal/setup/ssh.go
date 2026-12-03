package setup

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// pubKey returns the laptop public key, generating an ed25519 pair if none exists.
func pubKey() (string, error) {
	h, _ := os.UserHomeDir()
	for _, n := range []string{"id_ed25519.pub", "id_rsa.pub"} {
		if b, err := os.ReadFile(filepath.Join(h, ".ssh", n)); err == nil && len(bytes.TrimSpace(b)) > 0 {
			return strings.TrimSpace(string(b)), nil
		}
	}
	_ = os.MkdirAll(filepath.Join(h, ".ssh"), 0o700)
	priv := filepath.Join(h, ".ssh", "id_ed25519")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", priv).CombinedOutput(); err != nil {
		return "", fmt.Errorf("ssh-keygen: %v: %s", err, out)
	}
	b, err := os.ReadFile(priv + ".pub")
	return strings.TrimSpace(string(b)), err
}

const installKeyCmd = `mkdir -p ~/.ssh && chmod 700 ~/.ssh && touch ~/.ssh/authorized_keys && read -r k && { grep -qxF "$k" ~/.ssh/authorized_keys || echo "$k" >> ~/.ssh/authorized_keys; } && chmod 600 ~/.ssh/authorized_keys`

// installKeyWithPassword pushes pub to user@host using password auth via SSH_ASKPASS.
func installKeyWithPassword(user, host, password, pub string) error {
	dir, err := os.MkdirTemp("", "q-askpass")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	askpass := filepath.Join(dir, "askpass.sh")
	if err := os.WriteFile(askpass, []byte("#!/bin/sh\nprintf '%s\\n' \"$LIDLESS_SETUP_PW\"\n"), 0o700); err != nil {
		return err
	}
	cmd := exec.Command("ssh",
		"-o", "PreferredAuthentications=password,keyboard-interactive",
		"-o", "PubkeyAuthentication=no",
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "ControlMaster=no", "-o", "ControlPath=none",
		"-o", "ConnectTimeout=10",
		"-o", "NumberOfPasswordPrompts=1",
		user+"@"+host, installKeyCmd)
	cmd.Env = append(os.Environ(), "SSH_ASKPASS="+askpass, "SSH_ASKPASS_REQUIRE=force", "DISPLAY=:0", "LIDLESS_SETUP_PW="+password)
	cmd.Stdin = strings.NewReader(pub + "\n")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}
