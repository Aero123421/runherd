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
