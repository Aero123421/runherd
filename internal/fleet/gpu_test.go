package fleet

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

func TestGPUSchedulingAndLegacyGuards(t *testing.T) {
	cfg := Config{
		Sizes: map[string]config.Size{
			"cpu": {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
			"gpu": {
				OS: api.Linux, Arch: api.X64, CPU: 4, Memory: 8 * config.GiB, Disk: 10 * config.GiB, Image: "linux",
				GPU: config.GPUSize{Class: "rtx-4090", Count: 1},
			},
		},
	}
	p := newPool(t, cfg)
	// Legacy/CPU-only machine (no State.GPUs).
	p.add("legacy", 16, 64)
	p.step(0)

	if p.Offered("gpu", nil) {
		t.Fatal("gpu size must not be offered with only legacy/CPU-only agents")
	}
	verdicts, never := p.Blocked("gpu", nil)
	if !never || len(verdicts) != 1 || verdicts[0].Reason != "has 0 rtx-4090 GPUs, 1 needed" {
		t.Fatalf("Blocked(gpu) with legacy agent: never=%v verdicts=%+v", never, verdicts)
	}
	// Launching a GPU job must NEVER silently run on the legacy CPU machine.
	ins, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "gpu", TargetID: "t", ScaleSetID: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if ins.AgentID != "" || ins.State != api.InstancePending {
		t.Fatalf("GPU job placed on CPU-only host: %+v", ins)
	}

	// Add a GPU-capable agent.
	p.add("gpu-host", 16, 64)
	p.state["gpu-host"].GPUs = map[string]int{"rtx-4090": 1}
	p.step(0)

	if !p.Offered("gpu", nil) {
		t.Fatal("gpu size must be offered once a matching GPU agent is enrolled")
	}
	got, ok := p.Instance(ins.ID)
	if !ok || got.AgentID != "gpu-host" || got.GPU != (api.GPURequest{Class: "rtx-4090", Count: 1}) {
		t.Fatalf("GPU instance = %+v ok=%v, want placed on gpu-host", got, ok)
	}
	// SyncResponse must carry the GPU request to the agent.
	resp, _, err := p.desired("gpu-host")
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Instances) != 1 || resp.Instances[0].GPU != (api.GPURequest{Class: "rtx-4090", Count: 1}) {
		t.Fatalf("Desired instances = %+v", resp.Instances)
	}

	// A second GPU job must wait while the first GPU VM occupies the host's single GPU.
	ins2, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "gpu", TargetID: "t", ScaleSetID: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if ins2.AgentID != "" || ins2.State != api.InstancePending {
		t.Fatalf("second GPU job ran concurrently: %+v", ins2)
	}
	verdicts, never = p.Blocked("gpu", nil)
	if never {
		t.Fatalf("busy GPU host should not be impossible: verdicts=%+v", verdicts)
	}
	sawBusy := false
	for _, v := range verdicts {
		if v.Machine == "gpu-host" && v.Reason == "already uses a GPU" {
			sawBusy = true
		}
	}
	if !sawBusy {
		t.Fatalf("expected busy GPU verdict, got %+v", verdicts)
	}

	// Non-GPU InstanceSpec JSON must omit "gpu" so Revision hashes stay stable.
	raw, err := json.Marshal(api.InstanceSpec{ID: "ins-1", Size: "cpu"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"gpu"`) {
		t.Fatalf("non-GPU InstanceSpec serialized gpu field: %s", raw)
	}
}

func TestGPUWarmRefusedAndStale(t *testing.T) {
	cfg := Config{
		Sizes: map[string]config.Size{
			"gpu": {
				OS: api.Linux, Arch: api.X64, CPU: 4, Memory: 8 * config.GiB, Disk: 10 * config.GiB, Image: "linux",
				GPU: config.GPUSize{Class: "rtx-4090", Count: 1},
			},
		},
		Warm: map[string]config.Warm{"gpu": {Count: 1}},
	}
	p := newPool(t, cfg)
	p.add("gpu-host", 16, 64)
	p.state["gpu-host"].GPUs = map[string]int{"rtx-4090": 1}
	p.step(0)

	if err := p.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := p.Instances(nil); len(got) != 0 {
		t.Fatalf("keepWarm created warm VM for GPU size: %+v", got)
	}

	// A CPU-only warm VM must be retired by staleWarm if its size becomes GPU.
	warmCfg := Config{
		Sizes: map[string]config.Size{
			"gpu": {OS: api.Linux, Arch: api.X64, CPU: 4, Memory: 8 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		},
		Warm: map[string]config.Warm{"gpu": {Count: 1}},
	}
	p2 := newPool(t, warmCfg)
	p2.add("gpu-host", 16, 64)
	p2.state["gpu-host"].GPUs = map[string]int{"rtx-4090": 1}
	p2.step(0)
	if err := p2.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	vms := p2.Instances(nil)
	if len(vms) != 1 {
		t.Fatalf("expected 1 warm VM, got %d", len(vms))
	}
	// Simulate config change turning the size into a GPU size.
	p2.cfg.Sizes["gpu"] = cfg.Sizes["gpu"]
	if reason, stale := p2.staleWarm(&vms[0]); !stale || !strings.Contains(reason, "GPU") {
		t.Fatalf("expected staleWarm to retire warm VM, got stale=%v reason=%q", stale, reason)
	}
	// Launching a GPU job must not claim the CPU warm VM.
	job, err := p2.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "gpu", TargetID: "t", ScaleSetID: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if job.ID == vms[0].ID {
		t.Fatal("GPU job claimed a CPU-only warm VM")
	}
}

func TestGPUStateChangeTouchesFleetMachines(t *testing.T) {
	p := newPool(t, Config{})
	p.add("gpu-host", 16, 64)
	qemu := []api.BackendFacts{{Name: "qemu", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}}
	baseState := api.AgentState{
		Accepting: true,
		Room:      api.Resources{CPU: 16, MemoryMiB: 64 << 10, DiskGiB: 200},
		GPUs:      map[string]int{"rtx-4090": 1},
	}
	if _, err := p.Sync(t.Context(), "gpu-host", api.SyncRequest{
		Generation: 1, Session: "s1", Seq: 1,
		Facts: api.Facts{Backends: qemu}, State: baseState,
	}); err != nil {
		t.Fatal(err)
	}
	fired := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}

	// Steady-state poll with identical GPUs must not fire.
	ch := p.Changed(Machines)
	same := baseState
	same.GPUs = map[string]int{"rtx-4090": 1}
	if _, err := p.Sync(t.Context(), "gpu-host", api.SyncRequest{
		Generation: 1, Session: "s1", Seq: 2,
		Facts: api.Facts{Backends: qemu}, State: same,
	}); err != nil {
		t.Fatal(err)
	}
	if fired(ch) {
		t.Fatal("steady-state GPU poll fired Changed(Machines)")
	}

	// Quarantine (GPUs -> nil) while Accepting stays true must fire.
	quarantined := baseState
	quarantined.GPUs = nil
	if _, err := p.Sync(t.Context(), "gpu-host", api.SyncRequest{
		Generation: 1, Session: "s1", Seq: 3,
		Facts: api.Facts{Backends: qemu}, State: quarantined,
	}); err != nil {
		t.Fatal(err)
	}
	if !fired(ch) {
		t.Fatal("State.GPUs change from {rtx-4090:1} to nil did not fire Changed(Machines)")
	}

	// Adding/restoring GPUs while Accepting stays true must fire.
	ch = p.Changed(Machines)
	if _, err := p.Sync(t.Context(), "gpu-host", api.SyncRequest{
		Generation: 1, Session: "s1", Seq: 4,
		Facts: api.Facts{Backends: qemu}, State: baseState,
	}); err != nil {
		t.Fatal(err)
	}
	if !fired(ch) {
		t.Fatal("State.GPUs change from nil to {rtx-4090:1} did not fire Changed(Machines)")
	}
}
