//go:build unix

// Package e2e runs a whole installation in one process: a fake GitHub, a server,
// agents, and VMs that are really processes.
package e2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/Aero123421/runherd/internal/agent"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/cache"
	"github.com/Aero123421/runherd/internal/client"
	"github.com/Aero123421/runherd/internal/client/clienttest"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/github/githubtest"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/server"
	"github.com/Aero123421/runherd/internal/store/storetest"
	"github.com/Aero123421/runherd/internal/vm"
	"github.com/Aero123421/runherd/internal/vm/vmtest"
)

var bin string // directory with runherd-guest and the runner

func TestMain(m *testing.M) {
	os.Exit(func() int {
		dir, err := os.MkdirTemp("", "runherd-e2e")
		if err != nil {
			panic(err)
		}
		defer os.RemoveAll(dir)
		bin = dir
		for name, p := range map[string]string{"runherd-guest": "github.com/Aero123421/runherd/cmd/runherd-guest", "runner/Runner.Listener": "github.com/Aero123421/runherd/test/e2e/fakerunner"} {
			if out, err := exec.Command("go", "build", "-o", filepath.Join(dir, name), p).CombinedOutput(); err != nil {
				panic(string(out))
			}
		}
		runner := filepath.Join(dir, "runner")
		node := filepath.Join(runner, "externals", "node24", "bin", "node")
		if err := errors.Join(
			os.WriteFile(filepath.Join(runner, "run.sh"), []byte("#!/bin/sh\nexec \"${0%/*}/Runner.Listener\"\n"), 0o755),
			os.MkdirAll(filepath.Dir(node), 0o755), os.Link(filepath.Join(runner, "Runner.Listener"), node),
		); err != nil {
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
	w := newWorldIdle(t, edit...)
	w.start()
	return w
}

func newWorldIdle(t *testing.T, edit ...func(*config.Server)) *world {
	t.Helper()
	w := &world{t: t, github: githubtest.New(t)}
	var out io.Writer = io.Discard
	if testing.Verbose() {
		out = &testWriter{t: t}
	}
	w.log = slog.New(slog.NewTextHandler(out, nil))
	dir := clienttest.SocketDir(t)
	key, ca := filepath.Join(dir, "app.pem"), filepath.Join(dir, "github-ca.pem")
	if err := errors.Join(os.WriteFile(key, w.github.KeyPEM, 0o600), os.WriteFile(ca, w.github.CAPEM(), 0o600)); err != nil {
		t.Fatal(err)
	}
	// A fixed port lets agents find the server again after a restart.
	addr := freeAddr(t)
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
	return w
}

var testAddresses sync.Map

// Keep addresses outside the usual ephemeral range and reserve them across
// parallel tests, even while a server is restarting or waiting to take over.
func freeAddr(t *testing.T) string {
	t.Helper()
	for range 100 {
		addr := fmt.Sprintf("127.0.0.1:%d", 20000+rand.IntN(12000))
		if _, taken := testAddresses.LoadOrStore(addr, struct{}{}); taken {
			continue
		}
		l, err := net.Listen("tcp", addr)
		if err == nil {
			defer l.Close()
			t.Cleanup(func() { testAddresses.Delete(addr) })
			return addr
		}
		testAddresses.Delete(addr)
	}
	t.Fatal("no address is free")
	return ""
}

// start runs a server until stop is called or the test ends.
func (w *world) start() {
	w.t.Helper()
	w.server, w.stop = w.run(w.cfg, "server")
	w.t.Cleanup(func() { w.stop() })
	w.leads(w.server)
}

// run starts a server, which need not lead at once.
func (w *world) run(cfg config.Server, name string) (s *server.Server, stop func()) {
	w.t.Helper()
	s, cancel, done := w.launch(cfg, name)
	return s, sync.OnceFunc(func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			w.t.Errorf("%s: %v", name, err)
		}
	})
}

// launch starts a server and separates canceling it from reading its exit error.
func (w *world) launch(cfg config.Server, name string) (s *server.Server, cancel context.CancelFunc, done <-chan error) {
	w.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s, err := server.New(ctx, cfg, w.log.With("who", name))
	if err != nil {
		cancel()
		w.t.Fatal(err)
	}
	ch := make(chan error, 1)
	go func() { ch <- s.Run(ctx) }()
	return s, cancel, ch
}

// leads waits until s leads.
func (w *world) leads(s *server.Server) {
	w.t.Helper()
	select {
	case <-s.Addr:
	case <-time.After(20 * time.Second):
		w.t.Fatal("the server did not start")
	}
}

// machine is one agent.
type machine struct {
	*vmtest.Backend
	t     *testing.T
	name  string
	dir   string
	disks blob.Options                    // of its cache, from the next run on
	line  func(net.Listener) net.Listener // to other machines, from the next run on
	blobs *blob.Store
	stop  func()
	run   func()
}

func (w *world) machine(name string, room api.Resources, labels map[string]string, edit ...func(*vmtest.Backend)) *machine {
	w.t.Helper()
	dir, peer := w.t.TempDir(), freeAddr(w.t)
	b := &vmtest.Backend{Dir: filepath.Join(dir, "vm"), Guest: filepath.Join(bin, "runherd-guest"), Runner: filepath.Join(bin, "runner")}
	for _, e := range edit {
		e(b)
	}
	facts := func(ctx context.Context) (api.Facts, error) {
		f, err := b.Probe(ctx)
		return api.Facts{Hostname: name, Platform: api.HostPlatform(), CPUs: room.CPU, MemoryMiB: room.MemoryMiB, Backends: []api.BackendFacts{f},
			PeerURL: "https://" + peer}, err
	}
	check := func(err error) {
		w.t.Helper()
		if err != nil {
			w.t.Fatal(err)
		}
	}
	join, err := w.server.JoinToken(w.t.Context(), "test", api.CreateJoinRequest{Labels: labels})
	check(err)
	f, err := facts(w.t.Context())
	check(err)
	check(agent.Join(w.t.Context(), dir, join.Join.Reveal(), name, f))
	log := w.log.With("who", name)
	m := &machine{Backend: b, t: w.t, name: name, dir: dir, disks: blob.Options{
		Tiers: []config.Tier{{Path: filepath.Join(dir, "ssd"), Kind: "ssd"}}, Log: log,
		Space: func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 1 << 40, Free: 1 << 40}, nil },
	}}
	// The parts are put together like in package host.
	m.run = func() {
		w.t.Helper()
		parent, cancel := context.WithCancel(context.Background())
		g, ctx := errgroup.WithContext(parent)
		link, err := agent.OpenLink(dir)
		check(err)
		peerTLS, err := link.PeerTLS()
		check(err)
		for _, t := range m.disks.Tiers {
			check(os.MkdirAll(t.Path, 0o700))
		}
		m.blobs, err = blob.Open(ctx, m.disks)
		check(err)
		store := cache.New(cache.Options{Blobs: m.blobs, Server: link, Peer: peerTLS, Log: log})
		l, err := net.Listen("tcp", peer)
		check(err)
		if m.line != nil {
			l = m.line(l)
		}
		a, err := agent.New(ctx, agent.Options{
			Link: link, VMDir: filepath.Join(dir, "records"), Backend: b, Cache: store, Facts: facts,
			GuestBinary: func(api.Platform) (string, error) { return b.Guest, nil },
			State: func() api.AgentState {
				return api.AgentState{Mode: "dedicated", Accepting: true, Room: room, CPURatio: 2}
			},
			Log: log,
		})
		check(err)
		g.Go(func() error { return store.ServePeers(ctx, l) })
		g.Go(func() error { return m.blobs.Run(ctx) })
		g.Go(func() error { return store.Run(ctx) })
		g.Go(func() error { return a.Run(ctx) })
		m.stop = sync.OnceFunc(func() {
			cancel()
			if err := g.Wait(); err != nil {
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
	t.Parallel()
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

func TestProxy(t *testing.T) {
	t.Parallel()
	w := newWorld(t, func(c *config.Server) {
		c.Network = config.ServerNetwork{Proxy: "http://proxy.lan:3128", NoProxy: []string{".lan"}}
	})
	w.github.Install("acme", "Organization")
	w.machine("one", big, nil)
	j := w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "test", Script: "echo $https_proxy, but not for $no_proxy"})
	if result, log := w.github.Wait(j, 15*time.Second); result != "succeeded" ||
		!strings.Contains(log, "http://proxy.lan:3128, but not for localhost,127.0.0.1,::1,cache.runherd.internal,.lan\n") {
		t.Errorf("result = %s, log:\n%s", result, log)
	}
}

// ok waits for jobs and checks that they succeeded.
func (w *world) ok(jobs ...*githubtest.Job) {
	w.t.Helper()
	for _, j := range jobs {
		if result, log := w.github.Wait(j, 40*time.Second); result != "succeeded" {
			w.t.Errorf("%s: result = %s, log:\n%s", j.Name, result, log)
		}
	}
}

// gate is a file that jobs wait for, so that a test can act while they run.
type gate struct{ dir string }

func newGate(t *testing.T) gate { return gate{t.TempDir()} }

func (g gate) script() string {
	return "touch " + g.dir + "/started-$GITHUB_JOB; while [ ! -e " + g.dir + "/open ]; do sleep 0.05; done; echo through"
}
func (g gate) started(t *testing.T, n int) {
	t.Helper()
	eventually(t, "jobs to start", func() bool {
		m, _ := filepath.Glob(g.dir + "/started-*")
		return len(m) >= n
	})
}
func (g gate) open(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(g.dir+"/open", nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestManyJobs(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.github.Install("acme", "Organization")
	w.github.Install("me", "User", "me/site", "me/no-ci")
	small := api.Resources{CPU: 8, MemoryMiB: 64 * 1024, DiskGiB: 1000}
	one, two := w.machine("one", small, nil), w.machine("two", small, nil)
	var jobs []*githubtest.Job
	for i := range 30 {
		repo := "acme/site"
		if i%3 == 0 {
			repo = "me/site"
		}
		jobs = append(jobs, w.github.Queue(&githubtest.Job{Repo: repo, Label: "runherd-linux", Name: "job", Script: "sleep 0.1"}))
	}
	w.ok(jobs...)
	one.empty(t)
	two.empty(t)
	if len(one.Started()) == 0 || len(two.Started()) == 0 {
		t.Errorf("the work was not shared: %d and %d VMs", len(one.Started()), len(two.Started()))
	}
	if n := len(one.Started()) + len(two.Started()); n > 40 {
		t.Errorf("%d VMs were started for 30 jobs", n)
	}
	for _, s := range w.github.ScaleSets() {
		if strings.Contains(s, "no-ci") {
			t.Errorf("a repository without workflows got a scale set: %s", s)
		}
	}
	eventually(t, "all runners to be gone", func() bool { return len(w.github.Runners()) == 0 })
}

func TestForks(t *testing.T) {
	t.Parallel()
	for _, allow := range []bool{false, true} {
		w := newWorld(t, func(c *config.Server) { c.GitHub[0].AllowForks = allow })
		w.github.Install("acme", "Organization")
		m := w.machine("one", big, nil)
		fork := w.github.Queue(&githubtest.Job{Repo: "acme/site", Head: "stranger/site", Event: "pull_request", Label: "runherd-linux", Name: "fork", Script: "echo ran", Always: "echo even so"})
		own := w.github.Queue(&githubtest.Job{Repo: "acme/site", Head: "acme/site", Event: "pull_request", Label: "runherd-linux", Name: "own", Script: "echo ran"})
		w.ok(own)
		result, log := w.github.Wait(fork, 20*time.Second)
		ran, always := strings.Contains(log, "ran\n"), strings.Contains(log, "even so")
		if ran != allow || always != allow || (result == "succeeded") != allow {
			t.Errorf("allow=%v: result = %s, log:\n%s", allow, result, log)
		}
		if !allow && !strings.Contains(log, "comes from a fork") {
			t.Errorf("the log does not say why:\n%s", log)
		}
		m.empty(t)
	}
}

func TestCancel(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.github.Install("acme", "Organization")
	// No machine has room, so the job waits.
	m := w.machine("one", api.Resources{CPU: 4, MemoryMiB: 8 * 1024, DiskGiB: 100}, nil)
	g := newGate(t)
	first := w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "first", Script: g.script()})
	g.started(t, 1)
	second := w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "second", Script: "echo ran"})
	time.Sleep(200 * time.Millisecond)
	w.github.Cancel(second)
	g.open(t)
	w.ok(first)
	third := w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "third", Script: "echo ran"})
	w.ok(third)
	m.empty(t)
}

func TestBrokenStarts(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.github.Install("acme", "Organization")
	broken := w.machine("broken", big, nil, func(b *vmtest.Backend) {
		b.StartError = func(vm.Spec) error { return errors.New("the disk is full") }
	})
	first := w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "first", Script: "true"})
	time.Sleep(300 * time.Millisecond)
	good := w.machine("good", api.Resources{CPU: 4, MemoryMiB: 16 * 1024, DiskGiB: 200}, nil)
	w.ok(first)
	good.empty(t)
	broken.empty(t)
}

func TestVMDies(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.github.Install("acme", "Organization")
	m := w.machine("one", big, nil)
	g := newGate(t)
	lost := w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "lost", Script: g.script()})
	g.started(t, 1)
	vms, _ := m.List(t.Context())
	m.Kill(vms[0].ID)
	m.empty(t)
	// GitHub notices after a while. The job must not start again by itself.
	time.Sleep(500 * time.Millisecond)
	if n := len(m.Started()); n != 1 {
		t.Errorf("%d VMs were started for a job that had begun", n)
	}
	w.github.Cancel(lost)
	w.ok(w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "next", Script: "true"}))
}

func TestRestarts(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.github.Install("acme", "Organization")
	m := w.machine("one", big, nil)
	g := newGate(t)
	running := w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "running", Script: g.script()})
	g.started(t, 1)

	w.stop()
	meanwhile := w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "meanwhile", Script: "true"})
	w.start()
	w.ok(meanwhile)

	m.stop()
	m.run()
	w.ok(w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "after", Script: "true"}))

	w.github.DropSessions()
	w.ok(w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "new session", Script: "true"}))

	g.open(t)
	w.ok(running)
	m.empty(t)
	if n := len(m.Started()); n != 4 {
		t.Errorf("%d VMs for 4 jobs", n)
	}
	eventually(t, "all runners to be gone", func() bool { return len(w.github.Runners()) == 0 })
}

// TestTakeover has two servers on one database. The second one goes on when the
// first disappears.
func TestTakeover(t *testing.T) {
	t.Parallel()
	database := storetest.PostgresURL(t)
	var standby config.Server
	w := newWorld(t, func(c *config.Server) {
		c.Database, c.MasterKey.File = database, filepath.Join(t.TempDir(), "master.key")
		other := freeAddr(t)
		c.URLs = append(c.URLs, "https://"+other)
		standby = *c
		standby.Listen, standby.DataDir = other, clienttest.SocketDir(t)
		// Before the first server runs, because both have the same list of Apps.
		if err := standby.Finish(); err != nil {
			t.Fatal(err)
		}
	})
	w.github.Install("acme", "Organization")
	m := w.machine("one", big, nil)
	g := newGate(t)
	running := w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "running", Script: g.script()})
	g.started(t, 1)

	second, stop := w.run(standby, "standby")
	t.Cleanup(stop)
	select {
	case <-second.Addr:
		t.Fatal("two servers lead at the same time")
	case <-time.After(300 * time.Millisecond):
	}
	socket := client.Local(filepath.Join(standby.DataDir, client.SocketName))
	eventually(t, "the second server to stand by", func() bool {
		return errors.Is(socket.Do(t.Context(), http.MethodGet, "whoami", nil, nil), client.ErrStandby)
	})
	w.stop()
	meanwhile := w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "meanwhile", Script: "true"})
	w.leads(second)
	eventually(t, "its commands", func() bool { return socket.Do(t.Context(), http.MethodGet, "whoami", nil, nil) == nil })
	w.ok(meanwhile)
	g.open(t)
	w.ok(running)
	m.empty(t)
	if n := len(m.Started()); n != 2 {
		t.Errorf("%d VMs for 2 jobs", n)
	}
}

// terminateLeadLock closes only the single advisory-lock backend connection
// owned by the leader in ctrl's current per-test database.
func terminateLeadLock(t *testing.T, ctrl *pgx.Conn) {
	t.Helper()
	const lockLead = int64(0x7268657200000001)
	rows, err := ctrl.Query(t.Context(), `SELECT l.pid
		FROM pg_locks l
		JOIN pg_database d ON d.oid = l.database
		WHERE l.locktype = 'advisory' AND l.granted
		  AND d.datname = current_database()
		  AND l.pid <> pg_backend_pid()
		  AND ((l.classid::bigint << 32) | (l.objid::bigint & 4294967295)) = $1`, lockLead)
	if err != nil {
		t.Fatal("could not query advisory lock owner:", err)
	}
	var pids []int32
	for rows.Next() {
		var pid int32
		if err := rows.Scan(&pid); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		pids = append(pids, pid)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatal(err)
	}
	rows.Close()
	if len(pids) != 1 {
		t.Fatalf("found %d advisory lock backends in test database, want 1", len(pids))
	}
	var terminated bool
	if err := ctrl.QueryRow(t.Context(), "SELECT pg_terminate_backend($1)", pids[0]).Scan(&terminated); err != nil {
		t.Fatal("could not terminate leader advisory lock backend:", err)
	}
	if !terminated {
		t.Fatalf("pg_terminate_backend(%d) returned false", pids[0])
	}
}

// TestTakeoverLostLock drops only the leader's PostgreSQL advisory-lock
// connection and verifies that the leader steps down with ErrNotLeader, the
// standby takes over with a fresh token, and work continues without restarting
// the running VM.
func TestTakeoverLostLock(t *testing.T) {
	t.Parallel()
	database := storetest.PostgresURL(t)
	var standby config.Server
	w := newWorldIdle(t, func(c *config.Server) {
		c.Database, c.MasterKey.File = database, filepath.Join(t.TempDir(), "master.key")
		other := freeAddr(t)
		c.URLs = append(c.URLs, "https://"+other)
		standby = *c
		standby.Listen, standby.DataDir = other, clienttest.SocketDir(t)
		if err := standby.Finish(); err != nil {
			t.Fatal(err)
		}
	})
	first, cancelFirst, firstDone := w.launch(w.cfg, "server")
	w.server = first
	firstWaited := false
	t.Cleanup(func() {
		cancelFirst()
		if !firstWaited {
			<-firstDone
		}
	})
	w.leads(first)

	w.github.Install("acme", "Organization")
	m := w.machine("one", big, nil)
	g := newGate(t)
	running := w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "running", Script: g.script()})
	g.started(t, 1)

	second, stopSecond := w.run(standby, "standby")
	t.Cleanup(stopSecond)
	select {
	case <-second.Addr:
		t.Fatal("two servers lead at the same time")
	case <-time.After(300 * time.Millisecond):
	}
	socket := client.Local(filepath.Join(standby.DataDir, client.SocketName))
	eventually(t, "the second server to stand by", func() bool {
		return errors.Is(socket.Do(t.Context(), http.MethodGet, "whoami", nil, nil), client.ErrStandby)
	})

	ctrl, err := pgx.Connect(t.Context(), database)
	if err != nil {
		t.Fatal("could not connect to test database")
	}
	defer ctrl.Close(context.Background())

	var oldToken []byte
	if err := ctrl.QueryRow(t.Context(), "SELECT value FROM kv WHERE id = 'lead.token'").Scan(&oldToken); err != nil {
		t.Fatal("could not read lead token:", err)
	}
	terminateLeadLock(t, ctrl)

	meanwhile := w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "meanwhile", Script: "echo continued"})

	select {
	case err := <-firstDone:
		firstWaited = true
		if !errors.Is(err, api.ErrNotLeader) {
			t.Fatalf("deposed leader exited with %v, want api.ErrNotLeader", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the deposed leader did not step down after losing its advisory lock")
	}

	w.leads(second)
	eventually(t, "standby commands to answer", func() bool {
		return socket.Do(t.Context(), http.MethodGet, "whoami", nil, nil) == nil
	})
	var newToken []byte
	if err := ctrl.QueryRow(t.Context(), "SELECT value FROM kv WHERE id = 'lead.token'").Scan(&newToken); err != nil {
		t.Fatal("could not read new lead token:", err)
	}
	if bytes.Equal(oldToken, newToken) {
		t.Fatal("the standby reused the previous leader token")
	}

	w.ok(meanwhile)
	if _, log := w.github.Wait(meanwhile, 0); !strings.Contains(log, "continued") {
		t.Errorf("meanwhile job did not print expected output:\n%s", log)
	}
	g.open(t)
	w.ok(running)
	m.empty(t)
	if n := len(m.Started()); n != 2 {
		t.Errorf("%d VMs for 2 jobs", n)
	}
}

func TestWarmVMs(t *testing.T) {
	t.Parallel()
	w := newWorld(t, func(c *config.Server) { c.Warm = map[string]config.Warm{"runherd-linux": {Count: 2}} })
	w.github.Install("acme", "Organization")
	m := w.machine("one", big, nil, func(b *vmtest.Backend) { b.StartDelay = 4 * time.Second })
	eventually(t, "two VMs to wait", func() bool { return m.Count() == 2 })
	time.Sleep(200 * time.Millisecond)
	warm := m.Started()
	job := w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: "quick", Script: "echo $ACTIONS_RUNNER_HOOK_JOB_STARTED"})
	w.ok(job)
	if _, log := w.github.Wait(job, 0); !strings.Contains(log, warm[0].ID) && !strings.Contains(log, warm[1].ID) {
		t.Errorf("the job waited for a VM of its own although two were ready:\n%s", log)
	}
	eventually(t, "the used VM to be replaced", func() bool { return m.Count() == 2 && len(m.Started()) == 3 })
}

func TestMaxJobs(t *testing.T) {
	t.Parallel()
	w := newWorld(t, func(c *config.Server) { c.GitHub[0].MaxJobs = 2 })
	w.github.Install("acme", "Organization")
	m := w.machine("one", big, nil)
	g := newGate(t)
	var jobs []*githubtest.Job
	for _, name := range []string{"a", "b", "c"} {
		jobs = append(jobs, w.github.Queue(&githubtest.Job{Repo: "acme/site", Label: "runherd-linux", Name: name, Script: g.script()}))
	}
	g.started(t, 2)
	time.Sleep(300 * time.Millisecond)
	if n := m.Count(); n != 2 {
		t.Errorf("%d VMs although only 2 jobs may run", n)
	}
	g.open(t)
	w.ok(jobs...)
}
