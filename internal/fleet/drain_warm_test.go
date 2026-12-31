package fleet

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/scheduler"
	"github.com/Aero123421/runherd/internal/store"
)

func TestEndIfDrained(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 16)
	p.rawSync("m", "ses-1", 1, "")
	id := p.launch("small", "ss-1")

	if err := p.EndIfDrained(t.Context(), "missing", "drain", nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing err = %v, want ErrNotFound", err)
	}
	if err := p.EndIfDrained(t.Context(), id, "drain", func(*store.Instance) bool { return true }); !errors.Is(err, ErrState) {
		t.Fatalf("undrained err = %v, want ErrState", err)
	}

	// Drain machine, then simulate a resume winning the lock before EndIfDrained.
	if _, err := p.UpdateAgent(t.Context(), "m", func(a *store.Agent) error { a.Drained = true; return nil }); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	done := make(chan error, 1)
	go func() {
		done <- p.EndIfDrained(t.Context(), id, "the machine is drained", func(i *store.Instance) bool {
			return i.Purpose == api.PurposeWarm && !i.HadJob() && i.Runner == "" && i.AssignedAt.IsZero()
		})
	}()
	time.Sleep(10 * time.Millisecond)
	p.agents["m"].row.Drained = false
	p.mu.Unlock()
	if err := <-done; !errors.Is(err, ErrState) {
		t.Fatalf("resumed race err = %v, want ErrState", err)
	}
	if i, ok := p.Instance(id); !ok || i.State == api.InstanceEnding {
		t.Fatalf("resumed machine VM should be spared, got %+v (ok=%v)", i, ok)
	}

	// Drain again and simulate a warm claim winning the lock before EndIfDrained.
	p2 := newPool(t, Config{Warm: map[string]config.Warm{"small": {Count: 1}}})
	p2.add("m", 8, 16)
	p2.step(0)
	warmOnes := p2.warmOnes()
	if len(warmOnes) != 1 {
		t.Fatalf("warmOnes = %+v, want 1", warmOnes)
	}
	warmID := warmOnes[0].ID
	if _, err := p2.UpdateAgent(t.Context(), "m", func(a *store.Agent) error { a.Drained = true; return nil }); err != nil {
		t.Fatal(err)
	}
	isIdleWarm := func(i *store.Instance) bool {
		return i.AgentID == "m" && i.Purpose == api.PurposeWarm && !i.HadJob() && i.Runner == "" && i.AssignedAt.IsZero()
	}
	p2.mu.Lock()
	done = make(chan error, 1)
	go func() {
		done <- p2.EndIfDrained(t.Context(), warmID, "the machine is drained", isIdleWarm)
	}()
	time.Sleep(10 * time.Millisecond)
	if err := p2.save(t.Context(), p2.live[warmID], func(i *store.Instance) { i.Purpose = api.PurposeGitHub }); err != nil {
		p2.mu.Unlock()
		t.Fatal(err)
	}
	p2.mu.Unlock()
	if err := <-done; !errors.Is(err, ErrState) {
		t.Fatalf("claimed race err = %v, want ErrState", err)
	}
	if i, ok := p2.Instance(warmID); !ok || i.State == api.InstanceEnding || i.Purpose != api.PurposeGitHub {
		t.Fatalf("repurposed VM should be spared, got %+v (ok=%v)", i, ok)
	}

	// Idle warm VM on drained machine IS ended.
	p2.mu.Lock()
	idleWarm := &store.Instance{
		ID: "ins-idle-warm", Purpose: api.PurposeWarm, Size: "small",
		Platform: p2.cfg.Sizes["small"].Platform(), Resources: p2.cfg.Sizes["small"].Resources(), Image: "linux",
		AgentID: "m", State: api.InstanceReady, CreatedAt: p2.clock,
	}
	if err := p2.save(t.Context(), idleWarm, func(*store.Instance) {}); err != nil {
		p2.mu.Unlock()
		t.Fatal(err)
	}
	p2.addLive(idleWarm)
	p2.mu.Unlock()

	if err := p2.EndIfDrained(t.Context(), idleWarm.ID, "the machine is drained", isIdleWarm); err != nil {
		t.Fatalf("idle warm EndIfDrained err = %v", err)
	}
	if i, ok := p2.Instance(idleWarm.ID); !ok || i.State != api.InstanceEnding {
		t.Fatalf("idle warm VM should be ending, got %+v (ok=%v)", i, ok)
	}

	// keepWarm must spare a warm VM that already received a Runner name.
	runnerWarm := &store.Instance{
		ID: "ins-runner-warm", Purpose: api.PurposeWarm, Size: "small",
		Platform: p2.cfg.Sizes["small"].Platform(), Resources: p2.cfg.Sizes["small"].Resources(), Image: "linux",
		AgentID: "m", State: api.InstanceReady, Runner: "small-runner", CreatedAt: p2.clock,
	}
	p2.mu.Lock()
	if err := p2.save(t.Context(), runnerWarm, func(*store.Instance) {}); err != nil {
		p2.mu.Unlock()
		t.Fatal(err)
	}
	p2.addLive(runnerWarm)
	p2.mu.Unlock()
	if err := p2.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if i, ok := p2.Instance(runnerWarm.ID); !ok || i.State == api.InstanceEnding {
		t.Fatalf("warm VM with runner should be spared by keepWarm, got %+v (ok=%v)", i, ok)
	}
}

func TestAssignRejectsDrainedMachine(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 16)
	p.step(0)
	id := p.launch("small", "ss-1")
	p.step(0)
	p.is(id, api.InstanceReady)

	if _, err := p.UpdateAgent(t.Context(), "m", func(a *store.Agent) error { a.Drained = true; return nil }); err != nil {
		t.Fatal(err)
	}
	err := p.Assign(t.Context(), id, api.Assignment{})
	if !errors.Is(err, ErrDrained) || !errors.Is(err, ErrState) {
		t.Fatalf("Assign on drained machine = %v, want ErrDrained (wrapping ErrState)", err)
	}
	if i, ok := p.Instance(id); !ok || i.State != api.InstanceReady || len(i.Assignment) != 0 {
		t.Fatalf("VM after rejected Assign = %+v (ok=%v), want ready without assignment", i, ok)
	}

	// Resuming the machine allows Assign to succeed.
	if _, err := p.UpdateAgent(t.Context(), "m", func(a *store.Agent) error { a.Drained = false; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := p.Assign(t.Context(), id, api.Assignment{}); err != nil {
		t.Fatalf("Assign after resume err = %v", err)
	}
	p.is(id, api.InstanceAssigned)
}

func TestMakeRoomDeterministicOrder(t *testing.T) {
	p := newPool(t, Config{
		Sizes: map[string]config.Size{
			"small": {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
			"large": {OS: api.Linux, Arch: api.X64, CPU: 4, Memory: 8 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		},
	})
	p.add("m-a", 4, 8)
	p.add("m-b", 4, 8)
	p.step(0)

	// m-a has two ready warm VMs (same age, IDs w-1 and w-2); m-b has one ready and one booting.
	base := p.clock
	mkWarm := func(id, agentID string, state api.InstanceState, created time.Time) *store.Instance {
		return &store.Instance{
			ID: id, Purpose: api.PurposeWarm, Size: "small",
			Platform: p.cfg.Sizes["small"].Platform(), Resources: p.cfg.Sizes["small"].Resources(), Image: "linux",
			AgentID: agentID, State: state, CreatedAt: created,
		}
	}
	run := func(order []string, idleOrder []*store.Instance) (held string, ended []string) {
		f := newPool(t, p.cfg)
		f.clock = base
		f.add("m-a", 4, 8)
		f.add("m-b", 4, 8)
		f.step(0)
		f.mu.Lock()
		for _, w := range idleOrder {
			cp := *w
			if err := f.save(t.Context(), &cp, func(*store.Instance) {}); err != nil {
				f.mu.Unlock()
				t.Fatal(err)
			}
			f.addLive(&cp)
		}
		all := f.machines()
		machines := make([]*scheduler.Machine, 0, len(order))
		for _, id := range order {
			idx := slices.IndexFunc(all, func(m *scheduler.Machine) bool { return m.ID == id })
			machines = append(machines, all[idx])
		}
		idle := map[string][]*store.Instance{}
		for _, v := range f.live {
			if v.Purpose == api.PurposeWarm {
				idle[v.AgentID] = append(idle[v.AgentID], v)
			}
		}
		job := &store.Instance{
			ID: "ins-job", Purpose: api.PurposeGitHub, Size: "large",
			Platform: f.cfg.Sizes["large"].Platform(), Resources: f.cfg.Sizes["large"].Resources(), Image: "linux",
			State: api.InstancePending, CreatedAt: base,
		}
		h, err := f.makeRoom(t.Context(), base, machines, job, map[string][]*store.Instance{}, idle)
		f.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if h != nil {
			held = h.ID
		}
		for _, v := range f.Instances(func(i *store.Instance) bool { return i.State == api.InstanceEnding }) {
			ended = append(ended, v.ID)
		}
		slices.Sort(ended)
		return held, ended
	}

	// On tie in count (2 VMs each), m-b wins because it only evicts 1 ready VM instead of 2.
	vms := []*store.Instance{
		mkWarm("w-a1", "m-a", api.InstanceReady, base),
		mkWarm("w-a2", "m-a", api.InstanceReady, base),
		mkWarm("w-b1", "m-b", api.InstanceReady, base),
		mkWarm("w-b2", "m-b", api.InstanceBooting, base),
	}
	rev := slices.Clone(vms)
	slices.Reverse(rev)
	held1, ended1 := run([]string{"m-a", "m-b"}, vms)
	held2, ended2 := run([]string{"m-b", "m-a"}, rev)
	if held1 != "m-b" || held2 != "m-b" {
		t.Fatalf("held = %q, %q; want m-b both times", held1, held2)
	}
	if !slices.Equal(ended1, []string{"w-b1", "w-b2"}) || !slices.Equal(ended2, []string{"w-b1", "w-b2"}) {
		t.Fatalf("ended = %v, %v; want [w-b1 w-b2]", ended1, ended2)
	}

	// Single machine with 2 ready VMs and 1 booting VM needing only 2 CPUs: evicts booting VM first.
	vms2 := []*store.Instance{
		mkWarm("w-old", "m-a", api.InstanceReady, base.Add(-2*time.Minute)),
		mkWarm("w-new", "m-a", api.InstanceReady, base.Add(-time.Minute)),
		mkWarm("w-boot", "m-a", api.InstanceBooting, base.Add(-3*time.Minute)),
	}
	f := newPool(t, p.cfg)
	f.clock = base
	f.add("m-a", 6, 12)
	f.step(0)
	f.mu.Lock()
	for _, w := range vms2 {
		cp := *w
		if err := f.save(t.Context(), &cp, func(*store.Instance) {}); err != nil {
			f.mu.Unlock()
			t.Fatal(err)
		}
		f.addLive(&cp)
	}
	idle := map[string][]*store.Instance{}
	for _, v := range f.live {
		idle[v.AgentID] = append(idle[v.AgentID], v)
	}
	job := &store.Instance{
		ID: "ins-job2", Purpose: api.PurposeGitHub, Size: "small",
		Platform: f.cfg.Sizes["small"].Platform(), Resources: f.cfg.Sizes["small"].Resources(), Image: "linux",
		State: api.InstancePending, CreatedAt: base,
	}
	_, err := f.makeRoom(t.Context(), base, f.machines(), job, map[string][]*store.Instance{}, idle)
	f.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if i, _ := f.Instance("w-boot"); i.State != api.InstanceEnding {
		t.Fatalf("w-boot should be evicted first, got %s", i.State)
	}
	if i, _ := f.Instance("w-old"); i.State == api.InstanceEnding {
		t.Fatalf("w-old should be kept")
	}
	if i, _ := f.Instance("w-new"); i.State == api.InstanceEnding {
		t.Fatalf("w-new should be kept")
	}

	// Tie-breaker in warmExcluding picks lowest ID when State and CreatedAt are equal.
	f2 := newPool(t, p.cfg)
	f2.clock = base
	f2.add("m-a", 8, 16)
	f2.step(0)
	f2.mu.Lock()
	for _, id := range []string{"ins-z", "ins-a", "ins-m"} {
		w := mkWarm(id, "m-a", api.InstanceReady, base)
		if err := f2.save(t.Context(), w, func(*store.Instance) {}); err != nil {
			f2.mu.Unlock()
			t.Fatal(err)
		}
		f2.addLive(w)
	}
	got := f2.warm(&store.Instance{
		Purpose: api.PurposeGitHub, Size: "small",
		Platform: f2.cfg.Sizes["small"].Platform(), Resources: f2.cfg.Sizes["small"].Resources(), Image: "linux",
	})
	f2.mu.Unlock()
	if got == nil || got.ID != "ins-a" {
		t.Fatalf("warm() = %v, want ins-a", got)
	}
}
