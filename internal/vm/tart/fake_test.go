//go:build unix

package tart

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/vm"
)

// The test binary also plays Tart, because a shell script cannot take the kind of
// lock that a running VM holds.
func TestMain(m *testing.M) {
	if strings.HasPrefix(filepath.Base(os.Args[0]), "runherd-fake-tart-") {
		if err := fakeTart(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	// With the race detector every process sleeps for a second before it ends.
	os.Setenv("GORACE", "atexit_sleep_ms=0 "+os.Getenv("GORACE"))
	os.Exit(m.Run())
}

// fakeTart does to the files below TART_HOME what Tart does. Files in fake/ change
// how it behaves.
func fakeTart(args []string) error {
	home := os.Getenv("TART_HOME")
	dir := filepath.Dir(home)
	vmDir := func(name string) string { return filepath.Join(home, "vms", name) }
	cached := func(source string) string { return filepath.Join(home, "cache", url.PathEscape(source)) }
	told := func(name string) (string, bool) {
		data, err := os.ReadFile(filepath.Join(dir, "fake", name))
		return string(data), err == nil
	}
	log, err := os.OpenFile(filepath.Join(dir, "fake", "calls"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	fmt.Fprintf(log, "%s\n", strings.Join(append([]string{filepath.Base(home)}, args...), "|"))
	// Extract positional arguments (supporting optional `--` end-of-options marker).
	pos := func(a []string) []string {
		var out []string
		afterDash := false
		for _, s := range a {
			if !afterDash && s == "--" {
				afterDash = true
				continue
			}
			if !afterDash && strings.HasPrefix(s, "-") {
				continue
			}
			out = append(out, s)
		}
		return out
	}
	if args[0] != "pull" && args[0] != "clone" {
		if err := os.RemoveAll(filepath.Join(home, "tmp")); err != nil {
			return err
		}
	}
	switch args[0] {
	case "pull":
		p := pos(args[1:])
		fmt.Printf("pulling %s...\npulling manifest...\npulling disk (24.9 GB compressed)...\n0%%\n", p[0])
		partial := filepath.Join(home, "tmp", "0123456789abcdef0123456789abcdef")
		if err := os.MkdirAll(partial, 0o700); err != nil {
			return err
		}
		if message, ok := told("pull-fails"); ok {
			return errors.New(message)
		}
		fmt.Println("43%")
		for {
			if _, ok := told("pull-hangs"); !ok {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		fmt.Println("100%\npulling NVRAM...")
		os.RemoveAll(partial)
		return os.WriteFile(cached(p[0]), nil, 0o600)
	case "clone":
		p := pos(args[1:])
		if _, err := os.Stat(vmDir(p[1])); err == nil {
			return fmt.Errorf("VM %q already exists", p[1])
		}
		config, err := os.ReadFile(filepath.Join(vmDir(p[0]), "config.json"))
		if _, err2 := os.Stat(cached(p[0])); err2 == nil {
			config, err = []byte(`{"os":"darwin"}`), nil
		}
		disk, _ := os.ReadFile(filepath.Join(vmDir(p[0]), "disk.img"))
		return errors.Join(err, newVM(vmDir(p[1]), config, disk))
	case "create":
		return newVM(vmDir(args[len(args)-1]), []byte(`{"os":"linux"}`), nil)
	case "get":
		fmt.Println("{\n  \"Disk\" : 50,\n  \"DiskFormat\" : \"raw\"\n}")
	case "rename":
		p := pos(args[1:])
		return os.Rename(vmDir(p[0]), vmDir(p[1]))
	case "delete":
		p := pos(args[1:])
		if os.Remove(cached(p[0])) != nil {
			return fmt.Errorf("the specified VM %q does not exist", p[0])
		}
	case "ip":
		if ip, ok := told("ip"); ok {
			fmt.Println(ip)
		} else {
			fmt.Println("192.168.64.5")
		}
	case "exec":
		if args[1] == "-i" {
			text, err := io.ReadAll(os.Stdin)
			if err != nil || bytes.Contains(text, []byte("this fails")) {
				fmt.Println("installing things\nno such package")
				return errors.Join(errors.New("exit status 3"), err)
			}
			script, err := os.OpenFile(filepath.Join(dir, "fake", "scripts"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			_, err = script.Write(text)
			return err
		}
		if slices.Contains(args, "shutdown") {
			return os.WriteFile(filepath.Join(vmDir(args[1]), "off"), nil, 0o600)
		}
	case "run":
		p := pos(args[1:])
		return fakeRun(dir, vmDir(p[0]), args, told)
	}
	return nil
}

func newVM(dir string, config, disk []byte) error {
	return errors.Join(os.MkdirAll(dir, 0o700),
		os.WriteFile(filepath.Join(dir, "config.json"), config, 0o600),
		os.WriteFile(filepath.Join(dir, "disk.img"), disk, 0o600))
}

func fakeRun(dir, vm string, args []string, told func(string) (string, bool)) error {
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt)
	if message, ok := told("run-fails"); ok {
		return errors.New(message)
	}
	if _, ok := told("run-hangs"); !ok {
		f, err := os.OpenFile(filepath.Join(vm, "config.json"), os.O_RDWR, 0)
		if err != nil {
			return err
		}
		// The lock stands in for a running VM. Keep the file alive until exit.
		defer f.Close()
		if err := unix.FcntlFlock(f.Fd(), unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK}); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(vm, "control.sock"), nil, 0o600); err != nil {
			return err
		}
	}
	if text, ok := told("guest-prints"); ok { // and changes its disk, and switches itself off
		for _, a := range args {
			if path, ok := strings.CutPrefix(a, "--serial-path="); ok {
				if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
					return err
				}
			}
		}
		disk, err := os.OpenFile(filepath.Join(vm, "disk.img"), os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		_, err = disk.WriteAt([]byte("changed"), 0)
		return errors.Join(err, disk.Close())
	}
	for {
		if _, err := os.Stat(filepath.Join(vm, "off")); err == nil {
			return nil
		}
		select {
		case <-interrupted:
			return nil
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// files stands in for the part of the agent that downloads Linux images.
type files struct {
	path string

	mu   sync.Mutex
	want []api.ImageSpec
}

func (f *files) Want(s api.AgentSettings) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.want = s.Images
}

func (f *files) States() []api.ImageState {
	f.mu.Lock()
	defer f.mu.Unlock()
	var states []api.ImageState
	for _, s := range f.want {
		states = append(states, api.ImageState{Name: s.Name, Phase: "ready"})
	}
	return states
}

func (f *files) File(name string) (string, func(), error) {
	if f.path == "" {
		return "", nil, fmt.Errorf("the image %s is not here yet", name)
	}
	return f.path, func() {}, nil
}

// fakeMac is a backend on a Mac that has everything it needs.
func fakeMac(t *testing.T, dir string) *Backend {
	t.Helper()
	bin := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// pgrep sees every test process on the host. Only backends reopening this
	// same directory should see and stop each other's simulated VMs.
	id := sha256.Sum256([]byte(dir))
	program := fmt.Sprintf("runherd-fake-tart-%x", id[:8])
	if err := errors.Join(os.MkdirAll(filepath.Join(dir, "fake"), 0o700), os.Symlink(self, filepath.Join(bin, program))); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(filepath.ListSeparator)+os.Getenv("PATH"))
	b := newBackend(Options{Dir: dir, Images: &files{}, Log: slog.New(slog.NewTextHandler(t.Output(), nil))})
	b.program = program
	if err := b.prepare(); err != nil {
		t.Fatal(err)
	}
	b.look = func(context.Context) facts { return goodMac }
	b.throttle = func(int, bool) error { return nil }
	b.o.Space = func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 1e12, Free: 5e11}, nil }
	b.images.settle, b.images.pause = 20*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() {
		for _, prefix := range []string{guestPrefix, workPrefix} {
			all, _ := b.vms(prefix)
			for _, name := range all {
				if err := b.remove(context.Background(), name); err != nil {
					t.Error(err)
				}
			}
		}
	})
	return b
}

// tell changes how the fake behaves; an empty text means as usual.
func (b *Backend) tell(t *testing.T, name, text string) {
	t.Helper()
	path := filepath.Join(b.path("fake"), name)
	var err error
	if text == "" {
		err = os.Remove(path)
	} else {
		err = os.WriteFile(path, []byte(text), 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// calls returns what Tart was asked to do, without arguments that differ each time.
func (b *Backend) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(b.path("fake"), "calls"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(strings.ReplaceAll(string(data), b.o.Dir, "DIR")), "\n")
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("this did not happen in time: %s", what)
		}
	}
}

// image puts a finished macOS image in place.
func (b *Backend) image(t *testing.T, name, build string) {
	t.Helper()
	if err := newVM(b.vmDir(imageName(macosPrefix, name, build)), []byte(`{"os":"darwin"}`), nil); err != nil {
		t.Fatal(err)
	}
}

func guest(t *testing.T, id string, system api.OS, image string) vm.Spec {
	t.Helper()
	helper := filepath.Join(t.TempDir(), "helper")
	if err := os.WriteFile(helper, []byte("the program"), 0o600); err != nil {
		t.Fatal(err)
	}
	return vm.Spec{
		ID: id, Platform: api.Platform{OS: system, Arch: api.ARM64}, Image: image,
		Resources: api.Resources{CPU: 3, MemoryMiB: 6144, DiskGiB: 100},
		Bootstrap: api.Bootstrap{Version: 1, Instance: id, AgentURL: "http://_gateway:7470", Token: "secret"}, GuestBinary: helper,
	}
}

func wanted(name, build, source, script string) api.ImageSpec {
	return api.ImageSpec{
		Name: name, Platform: api.Platform{OS: api.MacOS, Arch: api.ARM64},
		Build: &api.ImageBuild{ID: build, Source: source, Provision: script},
	}
}

func parse[T any](t *testing.T, path string) T {
	t.Helper()
	var v T
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &v)
	}
	if err != nil {
		t.Fatal(err)
	}
	return v
}
