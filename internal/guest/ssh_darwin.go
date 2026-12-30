package guest

import "context"

// startSSH switches on what the settings call Remote Login. systemsetup would
// need full access to the disk for that. The system makes host keys by itself.
func startSSH(ctx context.Context) error {
	if err := command(ctx, "sudo", "-n", "launchctl", "enable", "system/com.openssh.sshd"); err != nil {
		return err
	}
	// This fails when it is loaded already. Whoever waits for the port finds out
	// whether it works.
	_ = command(ctx, "sudo", "-n", "launchctl", "bootstrap", "system", "/System/Library/LaunchDaemons/ssh.plist")
	return nil
}

func authorizeAdministrators(string) error { return nil }
