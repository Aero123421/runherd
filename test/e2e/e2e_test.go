//go:build unix

// Package e2e runs a whole installation in one process: a fake GitHub, a server,
// agents, and VMs that are really processes.
package e2e

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"runherd/internal/agent"
	"runherd/internal/api"
	"runherd/internal/config"
	"runherd/internal/github/githubtest"
	"runherd/internal/server"
	"runherd/internal/vm/vmtest"
)

var bin string // directory with runherd-guest and run.sh

func TestMain(m *testing.M) {
	os.Exit(func() int {
		dir, err := os.MkdirTemp("", "runherd-e2e")
		if err != nil {
			panic(err)
		}
		defer os.RemoveAll(dir)
		bin = dir
		for _, p := range []string{"runherd/cmd/runherd-guest", "runherd/test/e2e/fakerunner"} {
			if out, err := exec.Command("go", "build", "-o", dir, p).CombinedOutput(); err != nil {
				panic(string(out))
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte("#!/bin/sh\nexec "+dir+"/fakerunner\n"), 0o755); err != nil {
			panic(err)
		}
		return m.Run()
	}())
}

// world is one installation.
type world struct {
	t      *testing.T
	github *githubtest.Server
	cfg    config.Server
	log    *slog.Logger
	server *server.Server
	stop   func()
}

func newWorld(t *testing.T, edit ...func(*config.Server)) *world {
	t.Helper()
	w := &world{t: t, github: githubtest.New(t)}
	var out io.Writer = io.Discard
	if testing.Verbose() {
		out = &testWriter{t: t}
	}
	w.log = slog.New(slog.NewTextHandler(out, nil))
	dir := t.TempDir()
	key, ca := filepath.Join(dir, "app.pem"), filepath.Join(dir, "github-ca.pem")
	if err := errors.Join(os.WriteFile(key, w.github.KeyPEM, 0o600), os.WriteFile(ca, w.github.CAPEM(), 0o600)); err != nil {
		t.Fatal(err)
	}
	// A fixed port lets agents find the server again after a restart.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	w.cfg = config.Server{
		DataDir: filepath.Join(dir, "server"), Listen: addr, URLs: []string{"https://" + addr}, CAFile: ca,
		UI:     config.UI{Listen: "off"},
		GitHub: []config.GitHub{{Name: "test", URL: w.github.URL, ClientID: githubtest.ClientID, PrivateKeyFile: key}},
	}
	for _, e := range edit {
		e(&w.cfg)
	}
	if err := w.cfg.Finish(); err != nil {
		t.Fatal(err)
	}
	w.start()
	return w
}

// start runs a server until stop is called or the test ends.
func (w *world) start() {
	w.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s, err := server.New(ctx, w.cfg, w.log.With("who", "server"))
	if err != nil {
		w.t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	w.server = s
	w.stop = sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			w.t.Errorf("server: %v", err)
		}
	})
	w.t.Cleanup(func() { w.stop() })
	select {
	case <-s.Addr:
	case err := <-done:
		w.t.Fatalf("the server ended: %v", err)
	case <-time.After(20 * time.Second):
		w.t.Fatal("the server did not start")
	}
}

// machine is one agent.
type machine struct {
	*vmtest.Backend
	name string
	stop func()
	run  func()
}

func (w *world) machine(name string, room api.Resources, labels map[string]string, edit ...func(*vmtest.Backend)) *machine {
	w.t.Helper()
	dir := w.t.TempDir()
	b := &vmtest.Backend{Dir: filepath.Join(dir, "vm"), Guest: filepath.Join(bin, "runherd-guest"), Runner: bin}
	for _, e := range edit {
		e(b)
	}
	facts := func(ctx context.Context) (api.Facts, error) {
		f, err := b.Probe(ctx)
		return api.Facts{Hostname: name, Platform: api.HostPlatform(), CPUs: room.CPU, MemoryMiB: room.MemoryMiB, Backends: []api.BackendFacts{f}}, err
	}
	join, err := w.server.JoinToken(w.t.Context(), "test", api.CreateJoinRequest{Labels: labels})
	if err != nil {
		w.t.Fatal(err)
	}
	f, err := facts(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	if err := agent.Join(w.t.Context(), dir, join.Join.Reveal(), name, f); err != nil {
		w.t.Fatal(err)
	}
	m := &machine{Backend: b, name: name}
	m.run = func() {
		ctx, cancel := context.WithCancel(context.Background())
		a, err := agent.New(ctx, agent.Options{
			DataDir: dir, VMDir: filepath.Join(dir, "records"), Backend: b, Facts: facts,
			State: func() api.AgentState {
				return api.AgentState{Mode: "dedicated", Accepting: true, Room: room, CPURatio: 2}
			},
			Log: w.log.With("who", name),
		})
		if err != nil {
			w.t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- a.Run(ctx) }()
		m.stop = sync.OnceFunc(func() {
			cancel()
			if err := <-done; err != nil {
				w.t.Errorf("agent %s: %v", name, err)
			}
		})
	}
	m.run()
	w.t.Cleanup(func() {
		m.stop()
		vms, _ := b.List(context.Background())
		for _, v := range vms {
			_ = b.Destroy(context.Background(), v.ID)
		}
	})
	return m
}

var big = api.Resources{CPU: 32, MemoryMiB: 128 * 1024, DiskGiB: 2000}

func (m *machine) empty(t *testing.T) {
	t.Helper()
	eventually(t, "all VMs to be destroyed", func() bool { return m.Count() == 0 })
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("gave up waiting for %s", what)
		}
	}
}

type testWriter struct {
	t  *testing.T
	mu sync.Mutex
}

func (w *testWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.t.Context().Err() == nil {
		w.t.Log(strings.TrimRight(string(p), "\n"))
	}
	return len(p), nil
}

func TestJob(t *testing.T) {
	w := newWorld(t)
	w.github.Install("acme", "Organization")
	m := w.machine("one", big, nil)

	j := w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "test", Script: "echo hello from $GITHUB_REPOSITORY"})
	result, log := w.github.Wait(j, 15*time.Second)
	if result != "succeeded" || !strings.Contains(log, "hello from acme/site") {
		t.Errorf("result = %s, log:\n%s", result, log)
	}
	if !strings.Contains(log, "Runherd: runherd-linux with 4 CPUs and 8 GiB of memory") {
		t.Errorf("the log does not say what ran the job:\n%s", log)
	}
	m.empty(t)
	eventually(t, "the runner to be gone", func() bool { return len(w.github.Runners()) == 0 })
}
