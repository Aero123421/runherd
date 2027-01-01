package fleet

import (
	"cmp"
	"context"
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
	t.Helper()
	return newPoolWithDB(t, cfg, storetest.Open(t))
}

func newPoolWithDB(t testing.TB, cfg Config, db *store.Store) *pool {
	t.Helper()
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
	if err := p.Update(t.Context(), job, func(i *store.Instance) { i.Runner = "runner-1" }); err != nil {
		t.Fatal(err)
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

// TestWarmSizeChangeRestart checks that restart preserves matching warm VMs and
// retires stale ones across size changes, states, and removal.
func TestWarmSizeChangeRestart(t *testing.T) {
	cases := []struct {
		name    string
		change  func(*config.Size)
		booting bool
		remove  bool
		purpose api.Purpose
	}{
		{name: "matching"},
		{name: "cpu", change: func(s *config.Size) { s.CPU = 4 }},
		{name: "memory", change: func(s *config.Size) { s.Memory = 8 * config.GiB }},
		{name: "disk", change: func(s *config.Size) { s.Disk = 20 * config.GiB }},
		{name: "image", change: func(s *config.Size) { s.Image = "linux-new" }, purpose: api.PurposeGitLab},
		{name: "platform", change: func(s *config.Size) { s.Arch = api.ARM64 }},
		{name: "booting", change: func(s *config.Size) { s.CPU, s.Image = 4, "linux-new" }, booting: true},
		{name: "removed", remove: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newPool(t, Config{Warm: map[string]config.Warm{"small": {Count: 1}}})
			p.add("m", 4, 8) // tight capacity: replacement only fits once stale VM retires
			p.state["m"].Images = append(p.state["m"].Images, api.ImageState{Name: "linux-new", Phase: "ready"})
			p.step(0)
			p.step(time.Second)
			oldID := p.warmOnes()[0].ID
			if tc.booting {
				if err := p.Update(t.Context(), oldID, func(i *store.Instance) { i.State, i.ReadyAt = api.InstanceBooting, time.Time{} }); err != nil {
					t.Fatal(err)
				}
				p.says(oldID, func(s *api.InstanceStatus) { s.Phase = api.PhaseBooting })
			}

			nextSize := p.cfg.Sizes["small"]
			nextCfg := Config{Sizes: map[string]config.Size{}, Warm: map[string]config.Warm{}}
			if !tc.remove {
				if tc.change != nil {
					tc.change(&nextSize)
				}
				nextCfg.Sizes["small"], nextCfg.Warm["small"] = nextSize, config.Warm{Count: 1}
			}
			p.restart(nextCfg)

			if tc.change == nil && !tc.remove {
				if i, ok := p.Instance(oldID); !ok || i.State != api.InstanceReady {
					t.Fatalf("matching warm VM = %+v (ok=%v), want ready", i, ok)
				}
				if got := p.warm(&store.Instance{
					Size: "small", Platform: nextSize.Platform(), Resources: nextSize.Resources(), Image: nextSize.Image,
				}); got != nil {
					t.Fatalf("offered VM %s before its first heartbeat", got.ID)
				}
				p.sync("m")
				if job := p.launch("small", "x"); job != oldID {
					t.Fatalf("job got %s, want matching warm VM %s", job, oldID)
				}
				return
			}
			if i, ok := p.Instance(oldID); !ok || i.State != api.InstanceEnding {
				t.Fatalf("stale warm VM = %+v (ok=%v), want ending", i, ok)
			}
			if !tc.remove {
				job, err := p.Launch(t.Context(), Launch{Purpose: cmp.Or(tc.purpose, api.PurposeGitHub), Size: "small", Group: "g"})
				if err != nil || job.ID == oldID || job.Platform != nextSize.Platform() || job.Resources != nextSize.Resources() || job.Image != nextSize.Image {
					t.Fatalf("job = %+v (err=%v), want new VM with %v %+v %q", job, err, nextSize.Platform(), nextSize.Resources(), nextSize.Image)
				}
				p.end(job.ID)
			}
			p.step(time.Second)
			p.step(time.Second)
			if _, ok := p.Instance(oldID); ok {
				t.Errorf("stale warm VM %s still live after sync", oldID)
			}
			w := p.warmOnes()
			if tc.remove && len(w) != 0 {
				t.Errorf("warmOnes after removal = %+v, want none", w)
			} else if !tc.remove && (len(w) != 1 || w[0].ID == oldID || w[0].Platform != nextSize.Platform() || w[0].Resources != nextSize.Resources() || w[0].Image != nextSize.Image || (nextSize.Arch == api.X64 && w[0].State != api.InstanceReady)) {
				t.Errorf("warm replacement = %+v, want %v %+v %q", w, nextSize.Platform(), nextSize.Resources(), nextSize.Image)
			}
		})
	}
}

// TestWarmPolicyAndActiveJobs checks that policy-only restarts keep matching
// warm VMs, an in-memory size change blocks claiming a stale warm VM before the
// next tick, and active jobs survive a named size change with their original spec.
func TestWarmPolicyAndActiveJobs(t *testing.T) {
	hours, err := config.ParseHours("00:00-24:00")
	if err != nil {
		t.Fatal(err)
	}
	p := newPool(t, Config{Warm: map[string]config.Warm{"small": {Count: 1}}})
	p.add("m", 8, 16)
	p.state["m"].Images = append(p.state["m"].Images, api.ImageState{Name: "linux-new", Phase: "ready"})
	p.step(0)
	p.step(time.Second)
	oldSize := p.cfg.Sizes["small"]
	keepID := p.warmOnes()[0].ID

	cfg := Config{
		Sizes: map[string]config.Size{"small": oldSize},
		Warm:  map[string]config.Warm{"small": {Count: 2, Hours: hours}},
		Jobs:  config.Jobs{BootTimeout: config.Duration(10 * time.Minute)},
	}
	p.restart(cfg)
	p.step(time.Second)
	if w := p.warmOnes(); len(w) != 2 || !slices.ContainsFunc(w, func(i store.Instance) bool { return i.ID == keepID && i.State == api.InstanceReady }) {
		t.Fatalf("after count increase: warmOnes = %+v, want %s kept plus one new", w, keepID)
	}
	cfg.Warm = map[string]config.Warm{"small": {Count: 1, Hours: hours}}
	p.restart(cfg)
	if err := p.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if w := p.warmOnes(); len(w) != 1 || w[0].ID != keepID {
		t.Fatalf("after count decrease: warmOnes = %+v, want %s kept", w, keepID)
	}

	p.sync("m")
	active := p.launch("small", "x")
	if active != keepID {
		t.Fatalf("after sync, claimed %s, want matching warm VM %s", active, keepID)
	}
	p.assign(active)
	if err := p.Started(t.Context(), active, "job-1"); err != nil {
		t.Fatal(err)
	}
	p.step(time.Second)
	staleWarmID := p.warmOnes()[0].ID // idle warm VM created after active claimed keepID

	newSize := oldSize
	newSize.CPU, newSize.Image = 4, "linux-new"
	p.cfg.Sizes["small"] = newSize // in-memory change before Tick
	if job := p.launch("small", "y"); job == staleWarmID {
		t.Fatalf("claimed stale warm VM %s before next tick", staleWarmID)
	} else {
		p.end(job)
	}

	cfg.Sizes["small"] = newSize
	p.restart(cfg)
	if i, ok := p.Instance(staleWarmID); !ok || i.State != api.InstanceEnding {
		t.Fatalf("stale warm VM = %+v (ok=%v), want ending", i, ok)
	}
	checkActive := func(when string) {
		t.Helper()
		if i, ok := p.Instance(active); !ok || i.State != api.InstanceRunning || i.Resources != oldSize.Resources() || i.Image != oldSize.Image {
			t.Errorf("active job %s = %+v (ok=%v), want running with old spec", when, i, ok)
		}
	}
	checkActive("after restart")
	p.step(time.Second)
	p.step(time.Second)
	if _, ok := p.Instance(staleWarmID); ok {
		t.Errorf("stale warm VM %s still live after sync", staleWarmID)
	}
	checkActive("after sync")
	if w := p.warmOnes(); len(w) != 1 || w[0].State != api.InstanceReady || w[0].Resources != newSize.Resources() || w[0].Image != newSize.Image {
		t.Errorf("replacement warm VM = %+v, want ready %+v %q", w, newSize.Resources(), newSize.Image)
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

func TestJobReportStart(t *testing.T) {
	var saved []store.Instance
	p := newPool(t, Config{Saved: func(prev, next store.Instance) {
		if prev.StartedAt.IsZero() && !next.StartedAt.IsZero() {
			saved = append(saved, next)
		}
	}})
	p.add("m", 8, 16)
	p.step(0)

	// 1. report -> exit -> gone before late GitHub Started.
	id := p.launch("small", "x")
	p.step(0)
	p.assign(id)
	p.clock = p.clock.Add(5 * time.Second)
	reportAt := p.clock
	p.says(id, func(s *api.InstanceStatus) {
		s.Phase, s.Job = api.PhaseRunning, &api.JobReport{StartedAt: reportAt.Add(-5 * time.Hour)}
	})
	p.sync("m")
	i, ok := p.Instance(id)
	if !ok || !i.StartedAt.Equal(reportAt) || i.State != api.InstanceAssigned || i.JobID != "" {
		t.Fatalf("after report: %+v (ok=%v), want StartedAt=%v State=assigned JobID=\"\"", i, ok, reportAt)
	}
	p.clock = p.clock.Add(30 * time.Second)
	exitAt := p.clock
	p.says(id, func(s *api.InstanceStatus) {
		s.Phase, s.Result = api.PhaseExited, &api.RunResult{ExitCode: 0}
	})
	p.sync("m")
	delete(p.vms["m"], id)
	p.sync("m")
	if err := p.Started(t.Context(), id, "job_late"); err != store.ErrNotFound {
		t.Fatalf("late Started err = %v, want ErrNotFound", err)
	}
	gone, err := p.db.Instance(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if gone.State != api.InstanceGone || !gone.StartedAt.Equal(reportAt) || !gone.FinishedAt.Equal(exitAt) ||
		gone.Report == nil || gone.Result == nil || gone.Reason != "" || gone.JobID != "" {
		t.Fatalf("gone VM = %+v", gone)
	}

	// 2. Non-refused report followed by Started keeps the first server timestamp.
	id2 := p.launch("small", "x")
	p.step(0)
	p.assign(id2)
	first2 := p.clock
	p.says(id2, func(s *api.InstanceStatus) {
		s.Phase, s.Job = api.PhaseRunning, &api.JobReport{StartedAt: first2.Add(3 * time.Hour)}
	})
	p.sync("m")
	p.clock = p.clock.Add(10 * time.Second)
	if err := p.Started(t.Context(), id2, "job_2"); err != nil {
		t.Fatal(err)
	}
	if i, _ := p.Instance(id2); !i.StartedAt.Equal(first2) || i.State != api.InstanceRunning || i.JobID != "job_2" {
		t.Fatalf("report then Started = %+v, want StartedAt=%v State=running JobID=job_2", i, first2)
	}

	// 3. GitHub Started followed by non-refused report keeps the first server timestamp.
	id3 := p.launch("small", "x")
	p.step(0)
	p.assign(id3)
	first3 := p.clock
	if err := p.Started(t.Context(), id3, "job_3"); err != nil {
		t.Fatal(err)
	}
	p.clock = p.clock.Add(10 * time.Second)
	p.says(id3, func(s *api.InstanceStatus) {
		s.Phase, s.Job = api.PhaseRunning, &api.JobReport{StartedAt: first3.Add(-time.Hour)}
	})
	p.sync("m")
	if i, _ := p.Instance(id3); !i.StartedAt.Equal(first3) {
		t.Fatalf("Started then report = %+v, want StartedAt=%v", i, first3)
	}

	// 4. Refused JobReport does not set StartedAt.
	id4 := p.launch("small", "x")
	p.step(0)
	p.assign(id4)
	p.says(id4, func(s *api.InstanceStatus) {
		s.Phase, s.Job = api.PhaseRunning, &api.JobReport{Refused: "forks may not run here", StartedAt: p.clock}
	})
	p.sync("m")
	if i, _ := p.Instance(id4); !i.StartedAt.IsZero() || i.Report == nil || i.Report.Refused == "" {
		t.Fatalf("refused report = %+v, want zero StartedAt", i)
	}

	// 5. Old live VM with Report != nil and zero StartedAt does not synthesize StartedAt on restart.
	id5 := p.launch("small", "x")
	p.step(0)
	p.assign(id5)
	if err := p.Update(t.Context(), id5, func(i *store.Instance) {
		i.Report = &api.JobReport{Repository: "acme/site"}
	}); err != nil {
		t.Fatal(err)
	}
	p.says(id5, func(s *api.InstanceStatus) {
		s.Phase, s.Job = api.PhaseRunning, &api.JobReport{Repository: "acme/site", StartedAt: p.clock}
	})
	p.clock = p.clock.Add(time.Minute)
	p.restart(Config{})
	p.sync("m")
	if i, _ := p.Instance(id5); !i.StartedAt.IsZero() {
		t.Fatalf("restarted old VM = %+v, want zero StartedAt", i)
	}

	if len(saved) != 3 {
		t.Fatalf("StartedAt transitions = %d, want 3", len(saved))
	}
}

func TestSavedCallback(t *testing.T) {
	type event struct {
		prev, next store.Instance
	}
	var got []event
	p := newPool(t, Config{Saved: func(prev, next store.Instance) { got = append(got, event{prev, next}) }})
	p.add("m", 4, 8)
	p.step(0)

	id := p.launch("small", "x")
	p.step(0)
	// Failed save (canceled ctx hits PutInstance) must not invoke Saved.
	before := len(got)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := p.Update(canceled, id, func(i *store.Instance) { i.Runner = "r1" }); err == nil {
		t.Fatal("expected canceled update to fail")
	}
	if len(got) != before {
		t.Fatalf("Saved called on failed save: got %d events, want %d", len(got), before)
	}

	// Transition directly to InstanceGone still delivers prev/next synchronously.
	if err := p.Update(t.Context(), id, func(i *store.Instance) {
		i.State, i.FinishedAt, i.Result = api.InstanceGone, p.now(), &api.RunResult{}
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != before+1 || !got[len(got)-1].prev.FinishedAt.IsZero() || got[len(got)-1].next.State != api.InstanceGone {
		t.Fatalf("unexpected final event: %+v", got[before:])
	}

	// Reopening with an existing running VM must not replay Saved.
	now := p.now()
	if err := p.db.PutInstance(t.Context(), &store.Instance{
		ID: "ins_prior", Purpose: api.PurposeGitHub, Size: "small", State: api.InstanceRunning,
		CreatedAt: now, PlacedAt: now, ReadyAt: now, AssignedAt: now, StartedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	got = nil
	if _, err := Open(t.Context(), p.db, p.box, Config{Saved: func(prev, next store.Instance) { got = append(got, event{prev, next}) }}, p.log); err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("Saved replayed %d events on Open", len(got))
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
