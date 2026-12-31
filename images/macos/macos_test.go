package macos

import (
	"os/exec"
	"strings"
	"testing"
)

func TestProvision(t *testing.T) {
	for _, command := range [][]string{{"sh", "-n"}, {"shellcheck", "-"}} {
		if _, err := exec.LookPath(command[0]); err != nil {
			t.Logf("%s is not installed", command[0])
			continue
		}
		cmd := exec.Command(command[0], command[1:]...)
		cmd.Stdin = strings.NewReader(Provision)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: %v\n%s", command[0], err, out)
		}
	}
}

func TestProvisionHardeningAndCAPersistence(t *testing.T) {
	for _, needle := range []string{
		"mkdir -p /etc/ssh/sshd_config.d",
		`sshd -t -h "$ssh_check_key"`,
		`sshd -T -h "$ssh_check_key" -C "$ssh_ctx"`,
		"passwordauthentication no",
		"kbdinteractiveauthentication no",
		"permitrootlogin no",
		`forcecommand exec /bin/zsh -l -c "$SSH_ORIGINAL_COMMAND"`,
		`check_sshd "$user"`,
		"check_sshd root",
		"<key>EnvironmentVariables</key>",
		"<key>NODE_EXTRA_CA_CERTS</key>",
		"<key>SSL_CERT_FILE</key>",
		"<key>CURL_CA_BUNDLE</key>",
		"install -m 644 \"$tmp/zshenv\" /etc/zshenv",
	} {
		if !strings.Contains(Provision, needle) {
			t.Errorf("provision.sh missing %q", needle)
		}
	}
	checkAt := strings.Index(Provision, `check_sshd root`)
	rmKeysAt := strings.Index(Provision, `rm -f /etc/ssh/ssh_host_*`)
	if checkAt < 0 || rmKeysAt < 0 || checkAt >= rmKeysAt {
		t.Errorf("sshd effective config verification (idx %d) must run before host key removal (idx %d)", checkAt, rmKeysAt)
	}
}
