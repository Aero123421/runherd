package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/github/githubtest"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

const bootTime = 20 * time.Second

var (
	linux   = api.Platform{OS: api.Linux, Arch: api.X64}
	windows = api.Platform{OS: api.Windows, Arch: api.X64}
	sizes   = map[string]config.Size{
		"linux":   {OS: api.Linux, Arch: api.X64, CPU: 1, Memory: 1 << 30, Disk: 1 << 30, Image: "linux"},
		"windows": {OS: api.Windows, Arch: api.X64, CPU: 1, Memory: 1 << 30, Disk: 1 << 30, Image: "windows"},
	}
)

// world is everything around a controller, in the fake time of synctest: GitHub,
// a database, and machines whose VMs run GitHub's runner.
type world struct {
	*testing.T
	github *githubtest.Server
	http   *http.Client
	db     *store.Store
	box    *secrets.Box
	log    *slog.Logger
	config config.GitHub
	fleet  *fleet.Fleet
	c      *Controller
	stop   func()                      // ends fleet and controller
	online atomic.Pointer[fleet.Fleet] // for the machines, which outlive a server; nil: out of reach
}

// inWorld runs fn in fake time with a controller and one Linux machine.
func inWorld(t *testing.T, fn func(w *world), edit ...func(*world)) {
	t.Helper()
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, githubtest.NewInMemory(t), edit...)
		w.serve()
		w.machine("one", linux)
		fn(w)
	})
}

func newWorld(t *testing.T, g *githubtest.Server, edit ...func(*world)) *world {
	t.Helper()
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "master.key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(t.TempDir(), "app.pem")
	if err := os.WriteFile(key, g.KeyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	w := &world{
		T: t, github: g, http: g.HTTP(), db: storetest.Open(t), box: box, log: slog.New(slog.NewTextHandler(t.Output(), nil)),
		config: config.GitHub{Name: "app", URL: g.URL, ClientID: githubtest.ClientID, PrivateKeyFile: key},
	}
	for _, e := range edit {
		e(w)
	}
	return w
}

// serve starts the fleet and the controller, as a server does. It ends with the
// test, or with w.stop.
func (w *world) serve() {
	w.Helper()
	ctx, cancel := context.WithCancel(w.Context())
	jobs := config.Jobs{MaxDuration: config.Duration(6 * time.Hour), BootTimeout: config.Duration(5 * time.Minute)}
	f, err := fleet.Open(ctx, w.db, w.box, fleet.Config{Sizes: sizes, Jobs: jobs}, w.log)
	if err != nil {
		w.Fatal(err)
	}
	w.fleet = f
	w.online.Store(f)
	w.c = &Controller{
		DB: w.db, Box: w.box, Fleet: f, Apps: []config.GitHub{w.config}, Sizes: sizes, Jobs: jobs, HTTP: w.http, Log: w.log,
		Watch: func(next http.RoundTripper) http.RoundTripper { return watched(next.RoundTrip) },
	}
	var wg sync.WaitGroup
	wg.Go(func() { f.Run(ctx) })
	wg.Go(func() {
		if sleep(ctx, time.Millisecond) == nil { // so that it finds what the test installs now
			_ = w.c.Run(ctx)
		}
	})
	w.stop = sync.OnceFunc(func() { cancel(); wg.Wait() })
	w.Cleanup(w.stop)
}

type watched func(*http.Request) (*http.Response, error)

func (w watched) RoundTrip(r *http.Request) (*http.Response, error) { return w(r) }

// machine adds a machine that plays an agent. It survives restarts of the
// server. Calling the result takes it off the network.
func (w *world) machine(name string, guests ...api.Platform) (off func()) {
	w.Helper()
	m := &machine{w: w, id: "agt-" + name, vms: map[string]*vm{}, changed: make(chan struct{}, 1)}
	m.facts = api.Facts{Hostname: name, CPUs: 64, Backends: []api.BackendFacts{{Name: "test", Guests: guests}}}
	m.state = api.AgentState{Accepting: true, CPURatio: 1, Room: api.Resources{CPU: 64, MemoryMiB: 1 << 20, DiskGiB: 1 << 20}}
	for _, g := range guests {
		m.state.Images = append(m.state.Images, api.ImageState{Name: string(g.OS), Phase: "ready"})
	}
	if err := w.fleet.AddAgent(w.Context(), &store.Agent{ID: m.id, Name: name, Facts: m.facts, State: m.state}); err != nil {
		w.Fatal(err)
	}
	ctx, cancel := context.WithCancel(w.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.run(ctx)
	}()
	off = sync.OnceFunc(func() { cancel(); <-done })
	w.Cleanup(off)
	return off
}

type machine struct {
	w       *world
	id      string
	facts   api.Facts
	state   api.AgentState
	changed chan struct{}

	mu  sync.Mutex
	vms map[string]*vm
}

type vm struct {
	status     api.InstanceStatus
	assignment chan api.Assignment
	destroy    context.CancelFunc
}

func (m *machine) run(ctx context.Context) {
	var guests sync.WaitGroup
	defer guests.Wait()
	req := api.SyncRequest{Session: "s" + strconv.FormatInt(time.Now().UnixNano(), 36), Facts: m.facts, State: m.state, WaitSeconds: 20}
	for ctx.Err() == nil {
		req.Seq++
		req.Instances = nil
		m.mu.Lock()
		for _, v := range m.vms {
			req.Instances = append(req.Instances, v.status)
		}
		m.mu.Unlock()
		poll, end := context.WithCancel(ctx)
		answered := make(chan struct{})
		go func() {
			select {
			case <-m.changed:
				end()
			case <-answered:
			}
		}()
		resp, err := api.SyncResponse{}, errors.New("no way to the server")
		if server := m.w.online.Load(); server != nil {
			resp, err = server.Sync(poll, m.id, req)
		}
		close(answered)
		end()
		if errors.Is(err, context.Canceled) {
			continue
		}
		if err != nil {
			_ = sleep(ctx, 5*time.Second)
			continue
		}
		req.Revision = resp.Revision
		m.mu.Lock()
		for id, v := range m.vms {
			if !slices.ContainsFunc(resp.Instances, func(s api.InstanceSpec) bool { return s.ID == id }) {
				v.destroy()
				delete(m.vms, id)
			}
		}
		for _, spec := range resp.Instances {
			v := m.vms[spec.ID]
			if v == nil {
				guest, destroy := context.WithCancel(ctx)
				v = &vm{status: api.InstanceStatus{ID: spec.ID, Phase: api.PhaseBooting}, assignment: make(chan api.Assignment, 1), destroy: destroy}
				m.vms[spec.ID] = v
				guests.Go(func() { m.guest(guest, v) })
			}
			if spec.Assignment != nil {
				select {
				case v.assignment <- *spec.Assignment:
				default:
				}
			}
		}
		m.mu.Unlock()
	}
}

func (m *machine) report(v *vm, change func(*api.InstanceStatus)) {
	m.mu.Lock()
	change(&v.status)
	m.mu.Unlock()
	select {
	case m.changed <- struct{}{}:
	default:
	}
}

// guest boots and then does what GitHub's runner does. A job's script is how long
// it takes.
func (m *machine) guest(ctx context.Context, v *vm) {
	if sleep(ctx, bootTime) != nil {
		return
	}
	m.report(v, func(s *api.InstanceStatus) { s.Phase = api.PhaseReady })
	var a api.Assignment
	select {
	case a = <-v.assignment:
	case <-ctx.Done():
		return
	}
	code := 0
	defer func() {
		if ctx.Err() == nil {
			m.report(v, func(s *api.InstanceStatus) { s.Phase, s.Result = api.PhaseExited, &api.RunResult{ExitCode: code} })
		}
	}()
	var conf struct {
		URL    string
		Runner int
		Secret string
	}
	b, _ := base64.StdEncoding.DecodeString(string(a.GitHub.JITConfig))
	if err := json.Unmarshal(b, &conf); err != nil {
		m.w.Errorf("bad JIT configuration: %v", err)
		return
	}
	client := m.w.github.HTTP()
	defer client.CloseIdleConnections()
	call := func(path string, in, out any) int {
		body, _ := json.Marshal(in)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, conf.URL+path, bytes.NewReader(body))
		req.Header.Set("X-Runner", strconv.Itoa(conf.Runner))
		req.Header.Set("X-Secret", conf.Secret)
		resp, err := client.Do(req)
		if err != nil {
			return 0
		}
		defer resp.Body.Close()
		if out != nil && resp.StatusCode == http.StatusOK {
			_ = json.NewDecoder(resp.Body).Decode(out)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	var job githubtest.JobMessage
	for status, listening := 0, false; status != http.StatusOK; {
		switch status = call("/runner/job", nil, &job); {
		case status == http.StatusUnauthorized: // the registration was deleted
			code = 1
			return
		case status == 0 || status >= 500:
			if sleep(ctx, time.Second) != nil {
				return
			}
		case !listening:
			listening = true
			m.report(v, func(s *api.InstanceStatus) { s.Phase, s.Listening = api.PhaseRunning, true })
		}
	}
	m.report(v, func(s *api.InstanceStatus) {
		s.Phase, s.Job = api.PhaseRunning, &api.JobReport{Repository: job.Repo, Event: job.Event, StartedAt: time.Now()}
	})
	d, _ := time.ParseDuration(job.Script)
	if sleep(ctx, d) != nil {
		return
	}
	for call("/runner/result", map[string]string{"Result": "succeeded"}, nil) == 0 {
		if sleep(ctx, time.Second) != nil {
			return
		}
	}
}

// job queues a job for a size that takes a while.
func (w *world) job(repo, size string, takes time.Duration) *githubtest.Job {
	return w.github.Queue(&githubtest.Job{Repo: repo, Label: size, Name: "job", Script: takes.String()})
}

// within waits for a condition.
func (w *world) within(d time.Duration, what string, cond func() bool) {
	w.Helper()
	for deadline := time.Now().Add(d); !cond(); time.Sleep(time.Second) {
		if time.Now().After(deadline) {
			w.Fatalf("%s: still not so after %v\n%s", what, d, w.describe())
		}
	}
}

func (w *world) describe() string {
	var b strings.Builder
	line := func(kind string, v any) {
		s, _ := json.Marshal(v)
		b.WriteString(kind + " " + string(s) + "\n")
	}
	targets, _ := w.db.Targets(context.Background())
	for _, v := range targets {
		line("target", v)
	}
	sets, _ := w.db.ScaleSets(context.Background())
	for _, v := range sets {
		line("scale set", v)
	}
	jobs, _ := w.db.Jobs(context.Background(), store.JobFilter{})
	for _, v := range jobs {
		line("job", v)
		if i, err := w.db.Instance(context.Background(), v.InstanceID); err == nil && v.State != api.JobCompleted {
			line("its VM", i)
		}
	}
	for _, v := range w.fleet.Instances(nil) {
		line("VM", v)
	}
	line("sessions", w.github.Sessions())
	line("runners", w.github.Runners())
	return b.String()
}

// succeeds waits for jobs to be done and their VMs to be gone.
func (w *world) succeeds(d time.Duration, jobs ...*githubtest.Job) {
	w.Helper()
	for _, j := range jobs {
		w.within(d, "job "+j.Name+" of "+j.Repo, func() bool { return w.github.State(j) == "completed" })
		if result, _ := w.github.Wait(j, time.Second); result != "succeeded" {
			w.Errorf("job of %s: %s\n%s", j.Repo, result, w.describe())
		}
	}
}

// quiet waits until no VM, no runner and no record of an open job is left.
func (w *world) quiet(d time.Duration) {
	w.Helper()
	w.within(d, "nothing to be left", func() bool {
		open, err := w.db.Jobs(w.Context(), store.JobFilter{States: []api.JobState{api.JobQueued, api.JobAssigned, api.JobRunning}})
		return err == nil && len(open) == 0 && len(w.fleet.Instances(nil)) == 0 && len(w.github.Runners()) == 0
	})
}

func (w *world) target(name string) store.Target {
	w.Helper()
	targets, err := w.db.Targets(w.Context())
	if err != nil {
		w.Fatal(err)
	}
	for _, t := range targets {
		if t.Name == name {
			return *t
		}
	}
	return store.Target{}
}
