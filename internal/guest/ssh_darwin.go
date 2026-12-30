package guest

import "context"

// startSSH switches on what the settings call Remote Login. systemsetup would
// need full access to the disk for that. The system makes host keys by itself.
func startSSH(ctx context.Context) error {
	return command(ctx, "sudo", "-n", "launchctl", "load", "-w", "/System/Library/LaunchDaemons/ssh.plist")
}

func authorizeAdministrators(string) error { return nil }
