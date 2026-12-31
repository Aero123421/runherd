package fleet

import (
	"cmp"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

// pool is a fleet with a clock and machines that do at once what they are told.
type pool struct {
	testing.TB
	*Fleet
	clock   time.Time
	seq     uint64
	vms     map[string]map[string]api.InstanceStatus // by machine
	state   map[string]*api.AgentState
	restart func(cfg Config) // of the server
}

func newPool(t testing.TB, cfg Config) *pool {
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
	db := storetest.Open(t)
	p := &pool{TB: t, clock: time.Now(), vms: map[string]map[string]api.InstanceStatus{}, state: map[string]*api.AgentState{}}
	p.restart = func(cfg Config) {
		cfg.Jobs.MaxDuration = config.Duration(6 * time.Hour)
		cfg.Jobs.BootTimeout = cmp.Or(cfg.Jobs.BootTimeout, config.Duration(5*time.Minute))
		f, err := Open(t.Context(), db, box, cfg, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		f.now, f.opened = func() time.Time { return p.clock }, p.clock
		for _, a := range f.agents {
			a.seen = p.clock
		}
		p.Fleet = f
	}
	p.restart(cfg)
	return p
}

// add enrolls a machine for Linux VMs.
func (p *pool) add(name string, cpus int, memGiB int64) {
	p.Helper()
	if err := p.AddAgent(p.Context(), &store.Agent{ID: name, Name: name, CreatedAt: p.clock}); err != nil {
		p.Fatal(err)
	}
	p.vms[name] = map[string]api.InstanceStatus{}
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
			p.sync(name)
		}
		if err := p.Tick(p.Context()); err != nil {
			p.Fatal(err)
		}
	}
}

// sync has a machine report once and do what the answer says.
func (p *pool) sync(name string) {
	p.Helper()
	p.seq++
	req := api.SyncRequest{
		Session: "s", Seq: p.seq, State: *p.state[name], WaitSeconds: 0,
		Facts: api.Facts{Backends: []api.BackendFacts{{Name: "x", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}}},
	}
	for _, s := range p.vms[name] {
		req.Instances = append(req.Instances, s)
	}
	resp, err := p.Sync(p.Context(), name, req)
	if err != nil {
		p.Fatal(err)
	}
	next := map[string]api.InstanceStatus{}
	for _, i := range resp.Instances {
		s := p.vms[name][i.ID]
		s.ID, s.Phase = i.ID, cmp.Or(s.Phase, api.PhaseReady)
		next[i.ID] = s
	}
	p.vms[name] = next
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

// says has a machine report something else about a VM from now on.
func (p *pool) says(id string, change func(s *api.InstanceStatus)) {
	for _, vms := range p.vms {
		if s, ok := vms[id]; ok {
			change(&s)
			vms[id] = s
		}
	}
}

func (p *pool) fails(ids ...string) {
	for _, id := range ids {
		p.says(id, func(s *api.InstanceStatus) { s.Phase, s.Message = api.PhaseFailed, "no luck" })
	}
}

// rests returns for how long a machine takes no VMs, and why.
func (p *pool) rests(name string) (time.Duration, string) {
	for _, m := range p.Machines() {
		if m.Name == name && !m.RestingUntil.IsZero() {
			return m.RestingUntil.Sub(p.clock), m.RestReason
		}
	}
	return 0, ""
}

func (p *pool) is(id string, want api.InstanceState) {
	p.Helper()
	if i, _ := p.Instance(id); i.State != want {
		p.Errorf("the VM is %s, want %s: %s", i.State, want, i.Reason)
	}
}

func (p *pool) assign(id string) {
	p.Helper()
	if err := p.Assign(p.Context(), id, api.Assignment{}); err != nil {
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
	i, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g", SSHKey: "key"})
	if err != nil || i.State != api.InstanceReady || i.Purpose != api.PurposeGitLab || i.Group != "g" || i.SSHKey != "key" {
		t.Errorf("a job did not get a VM that was ready: %+v, %v", i, err)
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

	// A job does not go where VMs fail, even if one waits there.
	p.fails(p.launch("small", "x"))
	p.step(time.Second)
	next := p.launch("small", "x")
	if p.on(next) != "" || len(p.warmOnes()) == 0 {
		t.Errorf("the job is on %q, which rests", p.on(next))
	}
	p.end(next)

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
	p.assign(job)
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

// TestFailures checks for how long a machine rests, and what makes it forget.
func TestFailures(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 64, 64)
	p.step(0)
	fresh := func(n int) (ids []string) {
		for range n {
			ids = append(ids, p.launch("small", "x"))
		}
		p.step(time.Second)
		return ids
	}
	wants := func(want time.Duration) {
		t.Helper()
		if got, why := p.rests("m"); got != want || want > 0 && why != "no luck" {
			t.Errorf("rests for %v (%s), want %v", got, why, want)
		}
	}

	// VMs that fail together count once, even when they do not at the same moment.
	three := fresh(3)
	p.fails(three[0], three[1])
	p.step(0)
	wants(time.Minute)
	p.fails(three[2])
	p.step(time.Minute)
	wants(0)

	// That the next ones start is no reason to forget. That a job does is one.
	next := fresh(1)
	p.fails(next...)
	p.step(0)
	wants(2 * time.Minute)
	p.step(2 * time.Minute)
	next = fresh(1)
	p.assign(next[0])
	p.says(next[0], func(s *api.InstanceStatus) { s.Phase, s.Job = api.PhaseRunning, &api.JobReport{} })
	p.step(0)
	p.fails(fresh(1)...)
	p.step(0)
	wants(time.Minute)
}

// TestRunnerEnds has runners end without a job. The one that ends with 1 does so
// because it has been removed at GitHub.
func TestRunnerEnds(t *testing.T) {
	for code, want := range map[int]string{0: "its runner ended without a job", 7: "its runner ended without a job (exit code 7)", 1: ""} {
		p := newPool(t, Config{})
		p.add("m", 8, 64)
		p.step(0)
		id := p.launch("small", "x")
		p.step(0)
		p.assign(id)
		if want == "" {
			if err := p.RunnerRemoved(t.Context(), id); err != nil {
				t.Fatal(err)
			}
		}
		p.says(id, func(s *api.InstanceStatus) {
			s.Phase, s.Listening, s.Result = api.PhaseExited, true, &api.RunResult{ExitCode: code}
		})
		p.step(0)
		if rest, why := p.rests("m"); (rest == time.Minute) != (want != "") || why != want {
			t.Errorf("rests for %v: %s", rest, why)
		}
	}
}

// TestGiveUp has runners that get no job.
func TestGiveUp(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 64)
	p.step(0)
	giveUp := func(listening bool) (blamed, noGitHub bool) {
		t.Helper()
		id := p.launch("small", "x")
		p.step(0)
		p.assign(id)
		p.says(id, func(s *api.InstanceStatus) { s.Phase, s.Listening = api.PhaseRunning, listening })
		p.step(0)
		if err := p.GiveUp(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		p.is(id, api.InstanceEnding)
		m := p.Machines()[0]
		p.step(time.Hour)
		return !m.RestingUntil.IsZero(), !m.NoGitHubSince.IsZero()
	}
	if blamed, noGitHub := giveUp(true); blamed || noGitHub {
		t.Error("a machine was blamed although its runner got through to GitHub")
	}
	if blamed, noGitHub := giveUp(false); !blamed || !noGitHub {
		t.Error("nobody learns that runners on this machine do not get through to GitHub")
	}
	if blamed, noGitHub := giveUp(true); blamed || noGitHub {
		t.Error("a runner has got through, but the machine is still blamed")
	}
}

// TestLimit checks who counts for a limit, with jobs that no machine can take
// yet.
func TestLimit(t *testing.T) {
	p := newPool(t, Config{Warm: map[string]config.Warm{"small": {Count: 1}}})
	p.add("m", 64, 64)
	p.step(0)
	p.step(0)
	ask := func(app, size string, machines map[string]string) string {
		t.Helper()
		i, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: size, App: app, Machines: machines, Max: 2})
		if err != nil {
			t.Fatal(err)
		}
		return i.ID
	}
	for range 3 {
		ask("a", "small", map[string]string{"is": "off"})
	}
	first, second := ask("a", "large", nil), ask("a", "large", nil)
	if p.on(first) == "" || p.on(second) == "" {
		t.Fatal("jobs for a machine that is off use up the limit")
	}
	third := ask("a", "small", nil)
	p.step(time.Second)
	p.is(third, api.InstancePending)
	if n := len(p.warmOnes()); n != 1 {
		t.Errorf("%d VMs wait, want 1: a limit holds for them as well", n)
	}
	if p.on(ask("b", "large", nil)) == "" {
		t.Error("the limit of one App holds for another")
	}

	// As soon as there is room, the VM that is ready already is used.
	p.end(first)
	ready := p.warmOnes()[0].ID
	p.step(time.Second)
	if i, _ := p.Instance(ready); i.App != "a" || i.Purpose != api.PurposeGitHub {
		t.Errorf("the VM that was ready is there for %s", i.Purpose)
	}
	if _, ok := p.Instance(third); ok {
		t.Error("the job has two VMs")
	}
}

// TestRestart checks what a server makes of the VMs that it finds.
func TestRestart(t *testing.T) {
	size := config.Size{OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "wrong"}
	cfg := Config{Sizes: map[string]config.Size{"small": size}, Warm: map[string]config.Warm{"small": {Count: 1}}}
	p := newPool(t, cfg)
	p.add("m", 8, 64)
	p.step(0)
	id := p.launch("small", "x")
	p.step(time.Hour)
	p.is(id, api.InstancePending)

	size.Image = "linux"
	cfg.Sizes["small"] = size
	p.restart(cfg)
	if _, ok := p.Instance(id); ok {
		t.Error("a VM still waits for the image of an earlier configuration")
	}
	p.step(0)
	if w := p.warmOnes(); len(w) != 1 || p.on(w[0].ID) != "m" {
		t.Errorf("the VM for later is not on its way: %+v", w)
	}

	// The server is away for longer than a VM may take to start. The VM has not
	// started when the machine comes back, which takes a while the second time.
	cfg.Warm, cfg.Jobs.BootTimeout = nil, config.Duration(20*time.Second)
	p.restart(cfg)
	p.step(0)
	id = p.launch("small", "x")
	p.vms["m"][id] = api.InstanceStatus{ID: id, Phase: api.PhaseBooting}
	p.clock = p.clock.Add(7 * time.Minute)
	p.restart(cfg)
	p.step(0)
	p.is(id, api.InstanceBooting)
	p.says(id, func(s *api.InstanceStatus) { s.Phase = api.PhaseReady })
	p.restart(cfg)
	p.clock = p.clock.Add(80 * time.Second)
	if err := p.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.step(0)
	p.is(id, api.InstanceReady)
	if rest, why := p.rests("m"); rest > 0 {
		t.Errorf("the machine rests for %v: %s", rest, why)
	}

	// Its clock is wrong when it starts, or was when the job began.
	p.assign(id)
	for _, ahead := range []time.Duration{9 * time.Hour, -9 * time.Hour} {
		p.clock = p.clock.Add(ahead)
		p.restart(cfg)
		p.step(5 * time.Hour)
		p.is(id, api.InstanceAssigned)
	}
	p.step(time.Hour + 2*time.Minute)
	p.is(id, api.InstanceEnding)

	// Or it was wrong when the job ended, and the VM did not.
	id = p.launch("small", "x")
	p.step(0)
	p.assign(id)
	if err := p.Finished(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	p.clock = p.clock.Add(-9 * time.Hour)
	p.restart(cfg)
	p.step(2 * time.Minute)
	p.is(id, api.InstanceEnding)
}

// TestMaxDuration checks from when on the time of a job counts.
func TestMaxDuration(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 64)
	p.step(0)
	i, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g"})
	if err != nil {
		t.Fatal(err)
	}
	p.step(0)
	p.assign(i.ID)
	p.step(24 * time.Hour)
	p.is(i.ID, api.InstanceAssigned)
	if err := p.Started(t.Context(), i.ID, ""); err != nil {
		t.Fatal(err)
	}
	p.step(6 * time.Hour)
	p.is(i.ID, api.InstanceRunning)
	p.step(2 * time.Minute)
	p.is(i.ID, api.InstanceEnding)
}

// TestBackAgain has a machine fall silent until its VM is given up, and come back.
func TestBackAgain(t *testing.T) {
	for name, c := range map[string]struct {
		runner   string
		assigned bool
		then     func(p *pool, id string)
		stays    bool
	}{
		"a job has started":       {"r", true, func(*pool, string) {}, true},
		"a job starts soon after": {"r", true, func(p *pool, _ string) { p.sync("m") }, true},
		"its runner is removed": {"r", true, func(p *pool, id string) {
			p.sync("m")
			if err := p.RunnerRemoved(p.Context(), id); err != nil {
				p.Fatal(err)
			}
			p.sync("m")
		}, false},
		"it has no runner":         {"", true, func(p *pool, _ string) { p.sync("m") }, false},
		"GitHub made it no runner": {"r", false, func(p *pool, _ string) { p.sync("m") }, false},
		"somebody has ended it":    {"r", true, func(p *pool, id string) { p.end(id) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPool(t, Config{})
			p.add("m", 8, 64)
			p.step(0)
			id := p.launch("small", "x")
			p.step(0)
			if err := p.Update(t.Context(), id, func(i *store.Instance) { i.Runner = c.runner }); err != nil {
				t.Fatal(err)
			}
			if c.assigned {
				p.assign(id)
			}
			p.step(0)
			vms := p.vms["m"]
			delete(p.vms, "m")
			p.step(abandonAfter + time.Second)
			p.is(id, api.InstanceEnding)
			p.vms["m"] = vms
			c.then(p, id)
			p.says(id, func(s *api.InstanceStatus) { s.Phase, s.Job = api.PhaseRunning, &api.JobReport{} })
			p.sync("m")
			if _, stays := p.vms["m"][id]; stays != c.stays {
				t.Errorf("the machine keeps the VM: %v, want %v", stays, c.stays)
			}
			if i, _ := p.Instance(id); c.stays && (i.State != api.InstanceRunning || i.Failed || i.Reason != "" || i.Report == nil) {
				t.Errorf("%+v", i)
			}
		})
	}
}

// BenchmarkLaunch asks for one more VM while many wait for busy machines.
func BenchmarkLaunch(b *testing.B) {
	p := newPool(b, Config{})
	for i := range 100 {
		p.add(fmt.Sprint("m", i), 8, 16)
	}
	p.step(0)
	for range 100*4 + 1000 {
		p.launch("small", "x")
	}
	for b.Loop() {
		p.end(p.launch("small", "x"))
	}
}
