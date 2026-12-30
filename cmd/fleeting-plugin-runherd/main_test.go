//go:build unix

package main

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"gitlab.com/gitlab-org/fleeting/fleeting"
)

// TestMain lets this binary also be the plugin, which answers on a socket for as
// long as it lives, and gitlab-runner, which starts the plugin.
func TestMain(m *testing.M) {
	role, socket, _ := strings.Cut(os.Getenv("RUNHERD_TEST_ROLE"), " ")
	switch role {
	case "plugin":
		l, err := net.Listen("unix", socket)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		go func() {
			for {
				if c, err := l.Accept(); err == nil {
					fmt.Fprintln(c, os.Getpid())
					c.Close()
				}
			}
		}()
		main()
	case "gitlab-runner":
		os.Setenv("RUNHERD_TEST_ROLE", "plugin "+socket)
		_, err := fleeting.RunPlugin(os.Args[0], []byte("{}"))
		fmt.Println("started", err)
		time.Sleep(time.Minute)
	default:
		os.Exit(m.Run())
	}
}

func TestSignals(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "s")
	runner := exec.Command(os.Args[0])
	runner.Env = append(os.Environ(), "RUNHERD_TEST_ROLE=gitlab-runner "+socket)
	out, err := runner.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runner.Process.Kill(); _ = runner.Wait() }()
	if line, err := bufio.NewReader(out).ReadString('\n'); line != "started <nil>\n" {
		t.Fatalf("got %q, %v", line, err)
	}
	plugin := func() (pid int) {
		c, err := net.Dial("unix", socket)
		if err != nil {
			return 0
		}
		defer c.Close()
		_, _ = fmt.Fscan(c, &pid)
		return pid
	}
	pid := plugin()
	if pid == 0 {
		t.Fatal("the plugin does not run")
	}
	for _, s := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT} {
		if err := syscall.Kill(pid, s); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if plugin() != pid {
		t.Error("a signal ended the plugin while gitlab-runner has jobs")
	}
	_ = runner.Process.Kill()
	for end := time.Now().Add(10 * time.Second); plugin() != 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("the plugin outlives gitlab-runner")
		}
	}
}
