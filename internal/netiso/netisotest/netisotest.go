//go:build linux

// Package netisotest keeps tests that change network settings away from those of
// the machine.
package netisotest

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// The namespace of the main thread is what /proc/net shows for the process. Only
// the main goroutine runs there, so that no Space takes it away. It also is the
// one thread that lives until the end, which Pdeathsig needs.
func init() { runtime.LockOSThread() }

// Root says why a test cannot run, or "" when it can.
func Root() string {
	if os.Getenv("RUNHERD_TEST_ROOT") == "" {
		return "set RUNHERD_TEST_ROOT=1 to test with real packets, as root"
	}
	return ""
}

// Main runs the tests of a package. When they are to do more than usual, it runs
// them in a new process with a network and mounts of its own.
func Main(m *testing.M) {
	const inside = "RUNHERD_TEST_INSIDE"
	if os.Getenv(inside) != "" {
		if err := Up("lo"); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(m.Run())
	}
	if os.Getenv("RUNHERD_TEST_ROOT") == "" && os.Getenv("RUNHERD_TEST_VM") == "" {
		os.Exit(m.Run())
	}
	cmd := exec.Command("/proc/self/exe", os.Args[1:]...)
	cmd.Env = append(os.Environ(), inside+"=1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Unshareflags: unix.CLONE_NEWNET | unix.CLONE_NEWNS, Pdeathsig: unix.SIGKILL}
	err := cmd.Run()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		os.Exit(max(1, exit.ExitCode()))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot start the tests in a network namespace:", err)
		os.Exit(1)
	}
}

// Space is a network namespace.
type Space struct {
	FD   int
	jobs chan func()
}

// New makes a namespace that lasts until the test ends.
func New(t *testing.T) *Space {
	s := &Space{jobs: make(chan func())}
	ready := make(chan error)
	go func() {
		runtime.LockOSThread() // never unlocked, so the thread ends with the goroutine
		err := unix.Unshare(unix.CLONE_NEWNET)
		if err == nil {
			s.FD, err = unix.Open(fmt.Sprintf("/proc/self/task/%d/ns/net", unix.Gettid()), unix.O_RDONLY|unix.O_CLOEXEC, 0)
		}
		ready <- err
		if err != nil {
			return
		}
		for f := range s.jobs {
			f()
		}
	}()
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { close(s.jobs); unix.Close(s.FD) })
	s.Do(t, func() error { return Up("lo") })
	return s
}

// Do runs f in the namespace. Sockets that it opens stay there.
func (s *Space) Do(t *testing.T, f func() error) {
	t.Helper()
	if err := s.Try(f); err != nil {
		t.Fatal(err)
	}
}

// Try is Do for things that may fail.
func (s *Space) Try(f func() error) error {
	done := make(chan error)
	s.jobs <- func() { done <- f() }
	return <-done
}

// Up takes an interface into use.
func Up(name string) error {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return err
	}
	return netlink.LinkSetUp(link)
}
