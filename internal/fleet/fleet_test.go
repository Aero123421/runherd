package fleet

import (
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"runherd/internal/api"
	"runherd/internal/config"
	"runherd/internal/secrets"
	"runherd/internal/store"
	"runherd/internal/store/storetest"
)

// pool is a fleet with a clock and machines that do at once what they are told.
type pool struct {
	*testing.T
	*Fleet
	clock time.Time
	seq   uint64
	vms   map[string]map[string]api.InstancePhase // by machine
	state map[string]*api.AgentState
}

func newPool(t *testing.T, cfg Config) *pool {
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sizes == nil {
		cfg.Sizes = map[string]config.Size{
			"small": {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
			"large": {OS: api.Linux, Arch: api.X64, CPU: 8, Memory: 16 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		}
	}
	cfg.Jobs = config.Jobs{MaxDuration: config.Duration(6 * time.Hour), BootTimeout: config.Duration(5 * time.Minute)}
	f, err := Open(t.Context(), storetest.Open(t), box, cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	p := &pool{T: t, Fleet: f, clock: time.Now(), vms: map[string]map[string]api.InstancePhase{}, state: map[string]*api.AgentState{}}
	f.now = func() time.Time { return p.clock }
	return p
}

// add enrolls a machine for Linux VMs.
func (p *pool) add(name string, cpus int, memGiB int64) {
	p.Helper()
	if err := p.AddAgent(p.Context(), &store.Agent{ID: name, Name: name, CreatedAt: p.clock}); err != nil {
		p.Fatal(err)
	}
	p.vms[name] = map[string]api.InstancePhase{}
	p.state[name] = &api.AgentState{
		Accepting: true, Room: api.Resources{CPU: cpus, MemoryMiB: memGiB << 10, DiskGiB: 1000}, CPURatio: 1,
		Images: []api.ImageState{{Name: "linux", Phase: "ready"}},
	}
}

// step lets time pass and all machines report, twice, so that they have done what
// the server wanted and told it so.
func (p *pool) step(d time.Duration) {
	p.Helper()
	p.clock = p.clock.Add(d)
	for range 2 {
		for _, name := range slices.Sorted(func(yield func(string) bool) {
			for n := range p.vms {
				if !yield(n) {
					return
				}
			}
		}) {
			p.seq++
			req := api.SyncRequest{
				Session: "s", Seq: p.seq, State: *p.state[name], WaitSeconds: 0,
				Facts: api.Facts{Backends: []api.BackendFacts{{Name: "x", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}}},
			}
			for id, phase := range p.vms[name] {
				req.Instances = append(req.Instances, api.InstanceStatus{ID: id, Phase: phase})
			}
			resp, err := p.Sync(p.Context(), name, req)
			if err != nil {
				p.Fatal(err)
			}
			next := map[string]api.InstancePhase{}
			for _, i := range resp.Instances {
				next[i.ID] = api.PhaseReady
			}
			p.vms[name] = next
		}
		if err := p.Tick(p.Context()); err != nil {
			p.Fatal(err)
		}
	}
}

func (p *pool) launch(size, owner string) string {
	p.Helper()
	i, err := p.Launch(p.Context(), Launch{Purpose: api.PurposeGitHub, Size: size, ScaleSetID: owner})
	if err != nil {
		p.Fatal(err)
	}
	return i.ID
}

// end lets the job in a VM finish.
func (p *pool) end(id string) {
	p.Helper()
	if err := p.End(p.Context(), id, "done"); err != nil {
		p.Fatal(err)
	}
}

func (p *pool) on(id string) string {
	i, _ := p.Instance(id)
	return i.AgentID
}

func (p *pool) warmOnes() []store.Instance {
	return p.Instances(func(i *store.Instance) bool { return i.Purpose == api.PurposeWarm && i.State != api.InstanceEnding })
}

func TestTurns(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 4, 64) // two small ones
	p.step(0)
	var many []string
	for range 6 {
		p.clock = p.clock.Add(time.Second)
		many = append(many, p.launch("small", "busy"))
	}
	p.clock = p.clock.Add(time.Second)
	one := p.launch("small", "quiet")
	p.step(time.Second)
	if p.on(many[0]) == "" || p.on(many[1]) == "" || p.on(many[2]) != "" {
		t.Fatal("the first two should run")
	}
	p.end(many[0])
	p.step(time.Second)
	if p.on(one) == "" {
		t.Error("a repository with one job waits for all jobs of another")
	}
}

func TestWarmVMs(t *testing.T) {
	p := newPool(t, Config{Warm: map[string]config.Warm{"small": {Count: 2}}})
	p.add("a", 8, 64)
	p.step(0)
	p.step(time.Second)
	if w := p.warmOnes(); len(w) != 2 || w[0].State != api.InstanceReady || w[1].State != api.InstanceReady {
		t.Fatalf("got %+v", w)
	}

	// A job takes one, and another one follows.
	if i, _ := p.Instance(p.launch("small", "x")); i.State != api.InstanceReady {
		t.Errorf("a job did not get a VM that was ready: %s", i.State)
	}
	p.step(time.Second)
	if n := len(p.warmOnes()); n != 2 {
		t.Errorf("%d VMs wait, want 2", n)
	}

	// Eight CPUs: six are taken, the large one needs all of them.
	for _, i := range p.Instances(func(i *store.Instance) bool { return i.Purpose != api.PurposeWarm }) {
		p.end(i.ID)
	}
	large := p.launch("large", "x")
	p.step(time.Second)
	p.step(time.Second)
	if p.on(large) == "" {
		t.Error("waiting VMs keep a job from starting")
	}
	for range 5 {
		p.step(time.Second)
	}
	if p.on(large) == "" || len(p.warmOnes()) != 2 {
		t.Errorf("the VMs for later should wait until there is room again: %+v", p.warmOnes())
	}
	p.end(large)
	p.step(time.Second)
	p.step(time.Second)

	// Fresh ones replace them after a day, but not all at the same time.
	old := p.warmOnes()
	isOld := func(i store.Instance) bool {
		return slices.ContainsFunc(old, func(o store.Instance) bool { return o.ID == i.ID })
	}
	p.clock = p.clock.Add(warmFor + time.Minute)
	for range 20 {
		p.step(time.Second)
		if !slices.ContainsFunc(p.warmOnes(), func(i store.Instance) bool { return i.State == api.InstanceReady }) {
			t.Fatal("no VM is ready while they are being replaced")
		}
	}
	if w := p.warmOnes(); len(w) != 2 || slices.ContainsFunc(w, isOld) {
		t.Errorf("%d VMs wait, some of them for more than a day", len(w))
	}

	// The owner of the machine is back.
	p.state["a"].Accepting, p.state["a"].Reason = false, "its owner uses it"
	p.step(time.Second)
	if n := len(p.vms["a"]); n != 0 {
		t.Errorf("%d VMs still wait on a machine that somebody uses", n)
	}
	job := p.launch("small", "x")
	p.add("b", 8, 64)
	p.step(time.Second)
	if got := p.on(job); got != "b" {
		t.Errorf("the job is on %q", got)
	}
}

func TestLargeJobsGetTheirTurn(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 64)
	p.step(0)
	running := []string{}
	for range 4 {
		running = append(running, p.launch("small", "x"))
	}
	p.step(time.Second)
	large := p.launch("large", "y")
	for n := range 200 { // small ones keep coming, and one ends every ten seconds
		running = append(running, p.launch("small", "x"))
		p.step(10 * time.Second)
		if p.on(large) != "" {
			if n < 12 {
				t.Errorf("a machine was kept free after only %d s", n*10)
			}
			return
		}
		for i, id := range running {
			if p.on(id) != "" {
				p.end(id)
				running = slices.Delete(running, i, i+1)
				break
			}
		}
	}
	t.Error("the large job never started")
}

// TestNobodyCanRunIt checks that a job for a machine that does not exist is in
// nobody's way.
func TestNobodyCanRunIt(t *testing.T) {
	p := newPool(t, Config{Warm: map[string]config.Warm{"small": {Count: 1}}})
	p.add("m", 8, 64)
	p.step(time.Second)
	if _, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "large", ScaleSetID: "x", Machines: map[string]string{"team": "nobody"}}); err != nil {
		t.Fatal(err)
	}
	p.step(time.Hour)
	if n := len(p.warmOnes()); n != 1 {
		t.Fatalf("%d VMs wait, want 1", n)
	}
	large := p.launch("large", "y")
	p.step(time.Second)
	p.step(time.Second)
	if p.on(large) == "" {
		t.Error("a job that cannot run keeps another one from running")
	}
}

// TestImageBuild has a machine that builds an image. What that takes is not there
// for jobs, but the machine is as large as before for those who can wait.
func TestImageBuild(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 64)
	p.state["m"].Building, p.state["m"].MaxVMs = api.Resources{CPU: 4, MemoryMiB: 4 << 10, DiskGiB: 64}, 2
	p.step(0)
	large, small, next := p.launch("large", "x"), p.launch("small", "y"), p.launch("small", "z")
	p.step(time.Second)
	if p.on(large) != "" || p.on(small) == "" || p.on(next) != "" {
		t.Errorf("beside the build run the large job (%q) and the small ones (%q, %q)", p.on(large), p.on(small), p.on(next))
	}
	p.end(next)
	if _, never := p.Blocked("large", nil); never {
		t.Error("the machine counts as too small for good")
	}
	if got := p.Machines()[0].Used; got.CPU != 6 || got.MemoryMiB != 8<<10 {
		t.Errorf("used = %+v", got)
	}
	p.state["m"].Building = api.Resources{}
	p.end(small)
	p.step(time.Second)
	p.step(time.Second)
	if p.on(large) == "" {
		t.Error("the large job does not start after the build")
	}
}

// TestLostMachine checks that jobs move on when a machine falls silent.
func TestLostMachine(t *testing.T) {
	p := newPool(t, Config{})
	p.add("a", 8, 64)
	p.step(0)
	job := p.launch("small", "x")
	p.step(time.Second)
	if p.on(job) != "a" {
		t.Fatal("the job did not start")
	}
	delete(p.vms, "a")
	p.add("b", 8, 64)
	p.step(abandonAfter / 2)
	p.step(abandonAfter/2 + time.Second)
	if i, _ := p.Instance(job); i.State != api.InstanceEnding || !i.Failed {
		t.Errorf("the VM on the lost machine is %s", i.State)
	}
	if err := p.Started(t.Context(), job, "job"); err != nil {
		t.Fatal(err)
	}
	if i, _ := p.Instance(job); i.State != api.InstanceRunning {
		t.Errorf("GitHub says that the job runs, but its VM is %s", i.State)
	}
	p.step(forgetAfter)
	if _, ok := p.Instance(job); ok {
		t.Error("a VM on a machine that never came back is still there")
	}
}
