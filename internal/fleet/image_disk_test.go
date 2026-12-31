package fleet

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/store"
)

func TestImageDiskFloorSchedulingAndAccounting(t *testing.T) {
	disks := map[string]int64{
		"linux":      64,
		"linux-tiny": 16,
		"win-big":    120,
	}
	cfg := Config{
		Sizes: map[string]config.Size{
			"tiny":        {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
			"big-user":    {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 120 * config.GiB, Image: "linux"},
			"custom-16":   {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux-tiny"},
			"custom-20":   {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 20 * config.GiB, Image: "linux-tiny"},
			"win-under":   {OS: api.Windows, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 64 * config.GiB, Image: "win-big"},
			"mac-unknown": {OS: api.MacOS, Arch: api.ARM64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "macos"},
		},
		ImageDiskGiB: func(name string) int64 { return disks[name] },
	}
	p := newPool(t, cfg)
	p.add("m", 8, 64)
	p.state["m"].Room.DiskGiB = 100
	p.state["m"].Images = []api.ImageState{
		{Name: "linux", Phase: "ready"},
		{Name: "linux-tiny", Phase: "ready"},
		{Name: "win-big", Phase: "ready"},
		{Name: "macos", Phase: "ready"},
	}
	p.step(0)

	// 10 GiB request on 64 GiB virtual image reserves 64 GiB.
	first, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "tiny", App: "a", ScaleSetID: "a1"})
	if err != nil {
		t.Fatal(err)
	}
	if first.Resources.DiskGiB != 64 || first.AgentID != "m" {
		t.Fatalf("first = %+v, want DiskGiB=64 on m", first)
	}
	if got := p.Machines()[0].Used.DiskGiB; got != 64 {
		t.Fatalf("Used.DiskGiB = %d, want 64", got)
	}

	// Second 10 GiB (effective 64 GiB) VM cannot fit alongside the first on 100 GiB.
	second := p.launch("tiny", "b")
	if p.on(second) != "" {
		t.Fatalf("second VM overcommitted disk on %s", p.on(second))
	}
	p.end(second)
	p.end(first.ID)
	p.step(time.Second)

	// Larger user value (120 GiB on 64 GiB image) is preserved.
	if got := p.EffectiveResources(cfg.Sizes["big-user"]).DiskGiB; got != 120 {
		t.Fatalf("big-user effective DiskGiB = %d, want 120", got)
	}
	// Specific image floor applies: 16 GiB imported Linux image does not floor to 64 GiB.
	if got := p.EffectiveResources(cfg.Sizes["custom-16"]).DiskGiB; got != 16 {
		t.Fatalf("custom-16 effective DiskGiB = %d, want 16", got)
	}
	if got := p.EffectiveResources(cfg.Sizes["custom-20"]).DiskGiB; got != 20 {
		t.Fatalf("custom-20 effective DiskGiB = %d, want 20", got)
	}
	// Larger imported image (120 GiB) floors 64 GiB request to 120 GiB.
	if got := p.EffectiveResources(cfg.Sizes["win-under"]).DiskGiB; got != 120 {
		t.Fatalf("win-under effective DiskGiB = %d, want 120", got)
	}
	// Unknown image (e.g., macOS built locally without server manifest) keeps configured disk.
	if got := p.EffectiveResources(cfg.Sizes["mac-unknown"]).DiskGiB; got != 10 {
		t.Fatalf("mac-unknown effective DiskGiB = %d, want 10", got)
	}

	// Machine with 50 GiB free disk cannot run 10 GiB size backed by 64 GiB image.
	p.state["m"].Room.DiskGiB = 50
	p.step(time.Second)
	verdicts, never := p.Blocked("tiny", nil)
	if never || len(verdicts) != 1 || !strings.Contains(verdicts[0].Reason, "64 needed") {
		t.Fatalf("Blocked(tiny) = (%+v, never=%v), want temporary 64 GiB verdict", verdicts, never)
	}
	if third := p.launch("tiny", "c"); p.on(third) != "" {
		t.Fatalf("third VM placed on 50 GiB disk machine: %s", p.on(third))
	}
}

func TestImageDiskFloorWarmPoolAndGrowth(t *testing.T) {
	var imgDisk atomic.Int64
	imgDisk.Store(64)
	cfg := Config{
		Sizes: map[string]config.Size{
			"tiny": {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		},
		Warm: map[string]config.Warm{
			"tiny": {Count: 1, Max: 3, IdleTimeout: config.Duration(10 * time.Minute)},
		},
		ImageDiskGiB: func(name string) int64 {
			if name == "linux" {
				return imgDisk.Load()
			}
			return 0
		},
	}
	p := newPool(t, cfg)
	p.add("m", 8, 64)
	p.state["m"].Room.DiskGiB = 300
	p.step(0)
	p.step(time.Second)

	w := p.warmOnes()
	if len(w) != 1 || w[0].State != api.InstanceReady || w[0].Resources.DiskGiB != 64 {
		t.Fatalf("warmOnes = %+v, want 1 ready VM with DiskGiB=64", w)
	}
	if got := p.Machines()[0].Used.DiskGiB; got != 64 {
		t.Fatalf("Used.DiskGiB for warm VM = %d, want 64", got)
	}

	// Claiming the warm VM keeps adaptive demand tracking working even though size.Disk < image disk.
	job1 := p.launch("tiny", "x")
	if job1 != w[0].ID {
		t.Fatalf("job1 = %s, want warm VM %s", job1, w[0].ID)
	}
	job2 := p.launch("tiny", "y")
	p.step(time.Second)
	// 2 running jobs plus any adaptive warm VMs created at the floored 64 GiB size.
	wantUsed := int64(2+len(p.warmOnes())) * 64
	if got := p.Machines()[0].Used.DiskGiB; got != wantUsed {
		t.Fatalf("Used.DiskGiB for 2 jobs + %d warm = %d, want %d", len(p.warmOnes()), got, wantUsed)
	}
	p.end(job1)
	p.end(job2)
	p.step(time.Second)
	p.step(time.Second)
	if got := len(p.warmOnes()); got < 2 {
		t.Fatalf("adaptive warm pool did not scale up for floored size: warm=%d", got)
	}

	// Start a running job at 64 GiB, then grow the image virtual disk to 120 GiB.
	runningID := p.launch("tiny", "z")
	p.assign(runningID)
	if err := p.Started(t.Context(), runningID, "j-run"); err != nil {
		t.Fatal(err)
	}
	imgDisk.Store(120)

	// Before Tick retires stale 64 GiB warm VMs, Launch must not claim them.
	for _, old := range p.warmOnes() {
		if old.Resources.DiskGiB != 64 {
			t.Fatalf("expected existing warm VM at 64 GiB, got %+v", old)
		}
	}
	afterGrow, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "tiny", App: "a", ScaleSetID: "a1"})
	if err != nil {
		t.Fatal(err)
	}
	if afterGrow.Resources.DiskGiB != 120 {
		t.Fatalf("afterGrow = %+v, want fresh VM with DiskGiB=120", afterGrow)
	}

	// Tick retires stale 64 GiB warm VMs and keeps the running job intact.
	if err := p.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r, ok := p.Instance(runningID); !ok || r.State != api.InstanceRunning {
		t.Fatalf("running job = %+v (ok=%v), want still running", r, ok)
	}
	p.end(afterGrow.ID)
	p.step(time.Second)
	p.step(time.Second)
	for _, nw := range p.warmOnes() {
		if nw.State == api.InstanceReady && nw.Resources.DiskGiB != 120 {
			t.Fatalf("ready warm VM after growth = %+v, want DiskGiB=120", nw)
		}
	}
}

func TestImageDiskFloorPreActivationAndRollback(t *testing.T) {
	var imgDisk atomic.Int64
	cfg := Config{
		Sizes: map[string]config.Size{
			"tiny": {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		},
		ImageDiskGiB: func(name string) int64 {
			if name == "linux" {
				return imgDisk.Load()
			}
			return 0
		},
	}
	p := newPool(t, cfg)
	p.add("m", 8, 64)
	p.state["m"].Room.DiskGiB = 100
	p.state["m"].Images = nil // image not built yet
	p.step(0)

	// Launched before active manifest exists: pending instance records configured 10 GiB.
	pendingID := p.launch("tiny", "x")
	if i, _ := p.Instance(pendingID); i.State != api.InstancePending || i.Resources.DiskGiB != 10 {
		t.Fatalf("pending = %+v, want pending with DiskGiB=10", i)
	}

	// Image finishes building with 64 GiB virtual disk and becomes ready.
	imgDisk.Store(64)
	p.state["m"].Images = []api.ImageState{{Name: "linux", Phase: "ready"}}
	p.step(time.Second)
	if i, _ := p.Instance(pendingID); i.State != api.InstanceReady || i.Resources.DiskGiB != 64 {
		t.Fatalf("placed pending = %+v, want ready with floored DiskGiB=64", i)
	}
	if got := p.Machines()[0].Used.DiskGiB; got != 64 {
		t.Fatalf("Used.DiskGiB = %d, want 64", got)
	}

	// Pre-activation pending VM can also claim a warm VM created at the floored size.
	p.end(pendingID)
	p.step(time.Second)
	warmID := "ins_warm_64"
	warm := &store.Instance{
		ID: warmID, AgentID: "m", Purpose: api.PurposeWarm, Size: "tiny",
		Platform: cfg.Sizes["tiny"].Platform(), Resources: api.Resources{CPU: 2, MemoryMiB: 4 << 10, DiskGiB: 64},
		Image: "linux", State: api.InstanceReady, CreatedAt: p.clock, ReadyAt: p.clock,
	}
	if err := p.db.PutInstance(t.Context(), warm); err != nil {
		t.Fatal(err)
	}
	p.addLive(warm)
	p.vms["m"][warmID] = api.InstanceStatus{ID: warmID, Phase: api.PhaseReady}
	preAct := &store.Instance{
		ID: "ins_pre_act", Purpose: api.PurposeGitHub, Size: "tiny",
		Platform: cfg.Sizes["tiny"].Platform(), Resources: api.Resources{CPU: 2, MemoryMiB: 4 << 10, DiskGiB: 10},
		Image: "linux", State: api.InstancePending, CreatedAt: p.clock,
	}
	if err := p.db.PutInstance(t.Context(), preAct); err != nil {
		t.Fatal(err)
	}
	p.addLive(preAct)
	if err := p.place(t.Context()); err != nil {
		t.Fatal(err)
	}
	if w, ok := p.Instance(warmID); !ok || w.Purpose != api.PurposeGitHub || w.Resources.DiskGiB != 64 {
		t.Fatalf("warm VM was not claimed by pre-activation pending request: %+v (ok=%v)", w, ok)
	}
	p.end(warmID)
	p.step(time.Second)

	// Instance placed on a 120 GiB image keeps 120 GiB reservation after rollback to 64 GiB.
	imgDisk.Store(120)
	p.state["m"].Room.DiskGiB = 200
	p.step(time.Second)
	big, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "tiny", App: "a", ScaleSetID: "a1"})
	if err != nil || big.Resources.DiskGiB != 120 {
		t.Fatalf("big = %+v (err=%v), want DiskGiB=120", big, err)
	}
	imgDisk.Store(64)
	if got := p.Machines()[0].Used.DiskGiB; got != 120 {
		t.Fatalf("Used.DiskGiB after rollback = %d, want 120 preserved", got)
	}
}

func TestImageDiskFloorPreFixRunningAndMakeRoom(t *testing.T) {
	cfg := Config{
		Sizes: map[string]config.Size{
			"tiny": {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		},
		ImageDiskGiB: func(name string) int64 {
			if name == "linux" {
				return 64
			}
			return 0
		},
	}
	p := newPool(t, cfg)
	p.add("m", 8, 64)
	p.state["m"].Room.DiskGiB = 100
	p.step(0)

	// Simulate a pre-fix running VM loaded from DB with raw DiskGiB=10 on a 64 GiB image.
	preFix := &store.Instance{
		ID: "ins_prefix", AgentID: "m", Purpose: api.PurposeGitHub, Size: "tiny",
		Platform: cfg.Sizes["tiny"].Platform(), Resources: api.Resources{CPU: 2, MemoryMiB: 4 << 10, DiskGiB: 10},
		Image: "linux", State: api.InstanceRunning, CreatedAt: p.clock, PlacedAt: p.clock, StartedAt: p.clock,
	}
	if err := p.db.PutInstance(t.Context(), preFix); err != nil {
		t.Fatal(err)
	}
	p.addLive(preFix)
	p.vms["m"][preFix.ID] = api.InstanceStatus{ID: preFix.ID, Phase: api.PhaseRunning}

	// Accounting and scheduling both treat it as reserving 64 GiB.
	if got := p.Machines()[0].Used.DiskGiB; got != 64 {
		t.Fatalf("Used.DiskGiB for pre-fix running VM = %d, want 64", got)
	}
	if next := p.launch("tiny", "b"); p.on(next) != "" {
		t.Fatalf("second VM placed alongside pre-fix 64 GiB VM on 100 GiB disk: %s", p.on(next))
	}

	// Pre-fix warm VM with raw DiskGiB=10 is retired on restart and replaced at 64 GiB.
	p.end(preFix.ID)
	p.step(time.Second)
	staleWarm := &store.Instance{
		ID: "ins_prefix_warm", AgentID: "m", Purpose: api.PurposeWarm, Size: "tiny",
		Platform: cfg.Sizes["tiny"].Platform(), Resources: api.Resources{CPU: 2, MemoryMiB: 4 << 10, DiskGiB: 10},
		Image: "linux", State: api.InstanceReady, CreatedAt: p.clock, ReadyAt: p.clock,
	}
	if err := p.db.PutInstance(t.Context(), staleWarm); err != nil {
		t.Fatal(err)
	}
	p.vms["m"][staleWarm.ID] = api.InstanceStatus{ID: staleWarm.ID, Phase: api.PhaseReady}
	cfg.Warm = map[string]config.Warm{"tiny": {Count: 1}}
	p.restart(cfg)
	if w, ok := p.Instance(staleWarm.ID); !ok || w.State != api.InstanceEnding {
		t.Fatalf("pre-fix warm VM after restart = %+v (ok=%v), want ending", w, ok)
	}
	// MakeRoom releases the full 64 GiB of the ending warm VM so a waiting job can hold m.
	if err := p.place(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.step(time.Second)
	if w := p.warmOnes(); len(w) != 1 || w[0].ID == staleWarm.ID || w[0].Resources.DiskGiB != 64 {
		t.Fatalf("replacement warm VM = %+v, want DiskGiB=64", w)
	}
}
