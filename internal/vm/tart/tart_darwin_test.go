package tart

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestLook(t *testing.T) {
	if f := look(t.Context()); !f.appleSilicon || f.macOS == "" {
		t.Errorf("%+v", f)
	}
}

// TestThrottle does to another process what happens to a VM.
func TestThrottle(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for _, on := range []bool{true, false} {
		if err := throttle(cmd.Process.Pid, on); err != nil {
			t.Errorf("throttle(%v): %v", on, err)
		}
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if err := throttle(cmd.Process.Pid, true); err != nil {
		t.Errorf("after its end: %v", err)
	}
}

func TestConsole(t *testing.T) {
	var out strings.Builder
	path, finish, err := openConsole(&out)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("login: \n", 1000) // more than a terminal holds
	if err := os.WriteFile(path, []byte(text), 0); err != nil {
		t.Error(err)
	}
	finish()
	if got := out.String(); got != text {
		t.Errorf("%d of %d bytes arrived: %.100q", len(got), len(text), got)
	}
}
