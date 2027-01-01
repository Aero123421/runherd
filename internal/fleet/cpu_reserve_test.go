package fleet

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/store"
)

func TestCPUReserveMixedAndWireContract(t *testing.T) {
	sizes := map[string]config.Size{
		"build":  {OS: api.Linux, Arch: api.X64, CPU: 4, CPUReserve: 4, Memory: 8 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		"test":   {OS: api.Linux, Arch: api.X64, CPU: 4, CPUReserve: 1, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		"legacy": {OS: api.Linux, Arch: api.X64, CPU: 4, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
	}
	p := newPool(t, Config{Sizes: sizes})
	p.add("m", 8, 64)
	p.state["m"].CPURatio = 2
	p.step(0)

	syncResp := func() api.SyncResponse {
		t.Helper()
		p.seq++
		req := api.SyncRequest{
			Facts: api.Facts{Backends: []api.BackendFacts{{Name: "x", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}}},
			State: *p.state["m"], WaitSeconds: 0, Session: "s", Seq: p.seq,
		}
		for _, st := range p.vms["m"] {
			req.Instances = append(req.Instances, st)
		}
		resp, err := p.Sync(t.Context(), "m", req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Wire contract: legacy keeps CPUReserveMilli == 0 and omits it on JSON wire.
	legacyID := p.launch("legacy", "x")
	p.step(time.Second)
	resp := syncResp()
	if len(resp.Instances) != 1 || resp.Instances[0].Resources.CPUReserveMilli != 0 {
		t.Fatalf("legacy spec = %+v, want CPUReserveMilli=0", resp.Instances)
	}
	raw, err := json.Marshal(resp.Instances[0].Resources)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "cpu_reserve_milli") {
		t.Fatalf("legacy wire JSON must omit cpu_reserve_milli, got %s", raw)
	}
	p.end(legacyID)
	p.step(time.Second)

	// 8-core mixed: 1 build (4.0) + 4 tests (4.0) = 8.0 cores (20 vCPUs).
	bID := p.launch("build", "x")
	var tIDs []string
	for range 5 {
		tIDs = append(tIDs, p.launch("test", "x"))
	}
	p.step(time.Second)
	if p.on(bID) != "m" {
		t.Fatalf("build VM should be placed on m, got %q", p.on(bID))
	}
	placed := 0
	for _, id := range tIDs {
		if p.on(id) == "m" {
			placed++
		}
	}
	if placed != 4 {
		t.Fatalf("placed %d tests beside build, want 4", placed)
	}
	used := p.Machines()[0].Used
	if used.CPU != 20 || used.CPUReserveMilli != 8000 {
		t.Fatalf("Used = %+v, want CPU=20 CPUReserveMilli=8000", used)
	}

	// Explicit reserve is transmitted on wire.
	resp = syncResp()
	foundBuild, foundTest := false, false
	for _, sp := range resp.Instances {
		if sp.Size == "build" && sp.Resources.CPUReserveMilli == 4000 {
			foundBuild = true
		}
		if sp.Size == "test" && sp.Resources.CPUReserveMilli == 1000 {
			foundTest = true
		}
	}
	if !foundBuild || !foundTest {
		t.Fatalf("sync specs missing expected cpu_reserve_milli: %+v", resp.Instances)
	}
}

func TestBuildVMAccountingOnSharedRatio(t *testing.T) {
	sizes := map[string]config.Size{
		"build": {OS: api.Linux, Arch: api.X64, CPU: 4, CPUReserve: 4, Memory: 8 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
	}
	p := newPool(t, Config{Sizes: sizes})
	p.add("m", 8, 64)
	p.state["m"].CPURatio = 2
	p.state["m"].Building = api.Resources{CPU: 4, MemoryMiB: 4 << 10, DiskGiB: 64}
	p.step(0)

	// Image build reserves 4000m (1.0x), so only one 4000m job build fits alongside it.
	b1, b2 := p.launch("build", "x"), p.launch("build", "y")
	p.step(time.Second)
	if p.on(b1) != "m" || p.on(b2) != "" {
		t.Fatalf("b1=%q b2=%q, want b1 on m and b2 pending", p.on(b1), p.on(b2))
	}
	used := p.Machines()[0].Used
	if used.CPU != 8 || used.CPUReserveMilli != 8000 {
		t.Fatalf("Used = %+v, want CPU=8 CPUReserveMilli=8000", used)
	}
}

func TestSizeMachinesANDMergeAndWarmInvalidation(t *testing.T) {
	sizes := map[string]config.Size{
		"build": {OS: api.Linux, Arch: api.X64, CPU: 4, CPUReserve: 4, Memory: 8 * config.GiB, Disk: 10 * config.GiB, Image: "linux", Machines: map[string]string{"tier": "build"}},
	}
	cfg := Config{Sizes: sizes, Warm: map[string]config.Warm{"build": {Count: 1, Machines: map[string]string{"team": "core"}}}}
	p := newPool(t, cfg)
	p.add("both", 8, 64)
	setLabels(t, p, "both", map[string]string{"tier": "build", "team": "core"})
	p.add("onlyTier", 8, 64)
	setLabels(t, p, "onlyTier", map[string]string{"tier": "build"})
	p.step(0)
	p.step(time.Second)

	// Conflicting labels are rejected.
	if p.Offered("build", map[string]string{"tier": "test"}) {
		t.Fatal("Offered should be false on conflicting label")
	}
	if verdicts, never := p.Blocked("build", map[string]string{"tier": "test"}); !never || len(verdicts) == 0 {
		t.Fatalf("Blocked conflict = %v, %v", verdicts, never)
	}
	if _, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "build", Machines: map[string]string{"tier": "test"}}); err == nil {
		t.Fatal("Launch should fail on conflicting label")
	}

	// Warm VM is placed on machine matching BOTH size.Machines and warm.Machines.
	warm := p.warmOnes()
	if len(warm) != 1 || warm[0].AgentID != "both" || !maps.Equal(warm[0].Machines, map[string]string{"tier": "build", "team": "core"}) {
		t.Fatalf("warm = %+v, want 1 on both with merged labels", warm)
	}
	oldWarmID := warm[0].ID

	// Changing cpu_reserve retires idle warm VM.
	cfg.Sizes = map[string]config.Size{
		"build": {OS: api.Linux, Arch: api.X64, CPU: 4, CPUReserve: 2, Memory: 8 * config.GiB, Disk: 10 * config.GiB, Image: "linux", Machines: map[string]string{"tier": "build"}},
	}
	p.restart(cfg)
	if i, ok := p.Instance(oldWarmID); !ok || i.State != api.InstanceEnding || i.Reason != "its size changed" {
		t.Fatalf("warm after cpu_reserve change = %+v (ok=%v), want ending (its size changed)", i, ok)
	}

	// Start fresh warm VM, then change size.Machines -> retires idle warm VM.
	p.step(time.Second)
	warm = p.warmOnes()
	if len(warm) != 1 || warm[0].ID == oldWarmID {
		t.Fatalf("expected replacement warm VM, got %+v", warm)
	}
	secondWarmID := warm[0].ID
	cfg.Sizes = map[string]config.Size{
		"build": {OS: api.Linux, Arch: api.X64, CPU: 4, CPUReserve: 2, Memory: 8 * config.GiB, Disk: 10 * config.GiB, Image: "linux", Machines: map[string]string{"tier": "other"}},
	}
	p.restart(cfg)
	if i, ok := p.Instance(secondWarmID); !ok || i.State != api.InstanceEnding || i.Reason != "its machine labels changed" {
		t.Fatalf("warm after size.Machines change = %+v (ok=%v), want ending (its machine labels changed)", i, ok)
	}
}

func TestRestartPreservesLegacyAndExplicitAccounting(t *testing.T) {
	sizes := map[string]config.Size{
		"job": {OS: api.Linux, Arch: api.X64, CPU: 4, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
	}
	cfg := Config{Sizes: sizes}
	p := newPool(t, cfg)
	p.add("m", 8, 64)
	p.state["m"].CPURatio = 2
	p.step(0)
	legacyID := p.launch("job", "x")
	p.step(time.Second)

	// Upgrade config so future "job" VMs reserve 1.0 core; running legacy VM stays legacy (2000m).
	cfg.Sizes = map[string]config.Size{
		"job": {OS: api.Linux, Arch: api.X64, CPU: 4, CPUReserve: 1, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
	}
	p.restart(cfg)
	if err := p.Update(t.Context(), legacyID, func(i *store.Instance) {
		if i.Resources.CPUReserveMilli != 0 {
			t.Errorf("legacy VM mutated to CPUReserveMilli=%d", i.Resources.CPUReserveMilli)
		}
	}); err != nil {
		t.Fatal(err)
	}
	p.step(0)
	newID := p.launch("job", "y")
	p.step(time.Second)
	if p.on(newID) != "m" {
		t.Fatalf("new explicit VM should fit beside legacy VM")
	}
	// legacy (4 vCPU @ ratio 2 = 2000m) + explicit (1000m) = 3000m.
	if used := p.Machines()[0].Used; used.CPU != 8 || used.CPUReserveMilli != 3000 {
		t.Fatalf("Used = %+v, want CPU=8 CPUReserveMilli=3000", used)
	}

	// Change config again to 4.0 cores; placed explicit VM keeps its 1000m reservation.
	cfg.Sizes = map[string]config.Size{
		"job": {OS: api.Linux, Arch: api.X64, CPU: 4, CPUReserve: 4, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
	}
	p.restart(cfg)
	p.step(0)
	if used := p.Machines()[0].Used; used.CPU != 8 || used.CPUReserveMilli != 3000 {
		t.Fatalf("Used after second restart = %+v, want CPU=8 CPUReserveMilli=3000", used)
	}
}
