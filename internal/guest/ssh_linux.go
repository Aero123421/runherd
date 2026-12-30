package guest

import (
	"context"
	"os"
	"path/filepath"
)

func startSSH(ctx context.Context) error {
	// The first thing that gitlab-runner wants is a container, so Docker starts at the
	// same time. An image may be without it.
	_ = command(ctx, "systemctl", "start", "--no-block", "docker.service")

	// Images have no host keys, or all their VMs would share them. One is enough, and
	// this kind takes no time to make.
	keys, err := filepath.Glob("/etc/ssh/ssh_host_*_key")
	if err != nil {
		return err
	}
	if len(keys) == 0 {
		if err := command(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", "/etc/ssh/ssh_host_ed25519_key"); err != nil {
			return err
		}
	}
	// Debian and Ubuntu call it ssh, the others sshd.
	name := "ssh.service"
	if _, err := os.Stat("/usr/lib/systemd/system/" + name); err != nil {
		name = "sshd.service"
	}
	return command(ctx, "systemctl", "start", name)
}

func authorizeAdministrators(string) error { return nil }
