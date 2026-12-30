package guest

import (
	"bytes"
	"os/exec"
	"regexp"
	"testing"
)

func TestSystem(t *testing.T) {
	if used, err := usedMiB(); used < 100 || err != nil {
		t.Errorf("%d MiB of memory are in use, %v", used, err)
	}
	routes, err := exec.Command("/usr/sbin/netstat", "-rn", "-f", "inet").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(routes, []byte("\ndefault ")) {
		t.Skip("this Mac has no gateway")
	}
	if got, err := defaultGateway(); err != nil || !regexp.MustCompile(`\ndefault +`+regexp.QuoteMeta(got)+` `).Match(routes) {
		t.Errorf("the gateway is %q, %v, with these routes:\n%s", got, err, routes)
	}
}
