package guest

import (
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"testing"
	"time"
)

// TestRefuse runs itself as GitHub's runner, and that one runs it as the hook.
func TestRefuse(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	as := func(role, program string) *exec.Cmd {
		cmd := exec.CommandContext(t.Context(), program, "-test.run=^TestRefuse$", "-test.timeout=20s")
		cmd.Env = append(os.Environ(), "TEST_REFUSE="+role)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		ownConsole(cmd)
		return cmd
	}
	switch os.Getenv("TEST_REFUSE") {
	case "hook":
		t.Fatal(Refuse(t.Context(), os.Stdout, errors.New("a test")))
	case "runner":
		pressed := make(chan os.Signal, 1)
		signal.Notify(pressed, os.Interrupt)
		hook := as("hook", self)
		if err := hook.Start(); err != nil {
			t.Fatal(err)
		}
		ended := make(chan error, 1)
		go func() { ended <- hook.Wait() }()
		<-pressed
		select {
		case err := <-ended:
			t.Errorf("the hook did not stay, so the next step could begin: %v", err)
		case <-time.After(200 * time.Millisecond):
			_ = hook.Process.Kill()
			<-ended
		}
		return
	}

	program, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	runner := filepath.Join(t.TempDir(), listener+".exe")
	if err := os.WriteFile(runner, program, 0o700); err != nil {
		t.Fatal(err)
	}
	// Whoever starts the helper may have turned Ctrl-C off.
	if ok, _, err := kernel.NewProc("SetConsoleCtrlHandler").Call(0, 1); ok == 0 {
		t.Fatal(err)
	}
	if err := as("runner", runner).Run(); err != nil {
		t.Error(err)
	}
}
