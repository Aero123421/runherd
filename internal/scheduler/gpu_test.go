package scheduler

import (
	"testing"

	"github.com/Aero123421/runherd/internal/api"
)

func gpuReq(class string, count int) Request {
	r := vm(4, 8)
	r.GPU = api.GPURequest{Class: class, Count: count}
	return r
}

func TestGPUMatchingAndAccounting(t *testing.T) {
	legacy := machine("legacy", 16, 64)
	rtx := machine("rtx", 16, 64, func(m *Machine) { m.GPUs = map[string]int{"rtx-4090": 1} })
	a100 := machine("a100", 16, 64, func(m *Machine) { m.GPUs = map[string]int{"a100": 1} })

	// Legacy machine without GPUs must never satisfy a GPU request.
	if bad, verdicts := Impossible(now, []*Machine{legacy}, gpuReq("", 1)); !bad || len(verdicts) != 1 || verdicts[0].Reason != "has 0 GPUs, 1 needed" {
		t.Fatalf("legacy machine: bad=%v verdicts=%+v", bad, verdicts)
	}
	// Wrong class is Never.
	if bad, verdicts := Impossible(now, []*Machine{rtx}, gpuReq("a100", 1)); !bad || verdicts[0].Reason != "has 0 a100 GPUs, 1 needed" {
		t.Fatalf("wrong class: bad=%v verdicts=%+v", bad, verdicts)
	}
	// Count > 1 is rejected conservatively.
	if bad, verdicts := Impossible(now, []*Machine{rtx}, gpuReq("rtx-4090", 2)); !bad || !verdicts[0].Never {
		t.Fatalf("count>1: bad=%v verdicts=%+v", bad, verdicts)
	}

	// Exact class pick.
	if got, _ := Pick(now, []*Machine{legacy, rtx, a100}, gpuReq("rtx-4090", 1)); got != rtx {
		t.Fatalf("exact class Pick = %v, want rtx", got)
	}
	// Wildcard class matches any GPU machine, never legacy.
	if got, _ := Pick(now, []*Machine{legacy, rtx}, gpuReq("", 1)); got != rtx {
		t.Fatalf("wildcard Pick = %v, want rtx", got)
	}

	// Reserve one GPU VM -> second GPU request waits (Never=false), even if CPU/mem free.
	clone := rtx.Clone()
	clone.Reserve(gpuReq("rtx-4090", 1))
	if bad, _ := Impossible(now, []*Machine{clone}, gpuReq("rtx-4090", 1)); bad {
		t.Fatal("busy GPU machine must not be reported Impossible")
	}
	if got, verdicts := Pick(now, []*Machine{clone}, gpuReq("rtx-4090", 1)); got != nil || len(verdicts) != 1 || verdicts[0].Reason != "already uses a GPU" || verdicts[0].Never {
		t.Fatalf("busy GPU Pick = %v verdicts=%+v", got, verdicts)
	}
	if !clone.Could(now, gpuReq("rtx-4090", 1)) {
		t.Fatal("Could must ignore current GPU usage")
	}
	// Original machine was not mutated by Clone().Reserve().
	if rtx.totalUsedGPUs() != 0 {
		t.Fatal("Clone did not isolate UsedGPUs")
	}
	// Release frees the GPU slot again.
	clone.Release(gpuReq("rtx-4090", 1))
	if got, _ := Pick(now, []*Machine{clone}, gpuReq("rtx-4090", 1)); got != clone {
		t.Fatalf("after Release Pick = %v, want clone", got)
	}

	// Unclassed reserve also blocks classed requests so double-booking is impossible.
	clone.Reserve(gpuReq("", 1))
	if got, verdicts := Pick(now, []*Machine{clone}, gpuReq("rtx-4090", 1)); got != nil || verdicts[0].Reason != "already uses a GPU" {
		t.Fatalf("unclassed reserve did not block classed request: got=%v verdicts=%+v", got, verdicts)
	}
	clone.Release(gpuReq("", 1))
	if clone.totalUsedGPUs() != 0 {
		t.Fatalf("expected 0 used GPUs after release, got %d", clone.totalUsedGPUs())
	}
}

func TestPickPreservesFreeGPUHost(t *testing.T) {
	// CPU-only machine is busier than idle GPU machine, yet still fits.
	cpuOnly := machine("cpu", 16, 64, func(m *Machine) { m.Used.CPU = 8 })
	gpuHost := machine("gpu", 16, 64, func(m *Machine) { m.GPUs = map[string]int{"rtx-4090": 1} })

	// Non-GPU job prefers CPU-only host to avoid tying up the idle GPU host.
	if got, _ := Pick(now, []*Machine{gpuHost, cpuOnly}, vm(4, 8)); got != cpuOnly {
		t.Fatalf("non-GPU Pick = %v, want cpuOnly", got)
	}
	// Falls back to GPU host when no CPU-only host fits.
	cpuFull := machine("cpu-full", 16, 64, func(m *Machine) { m.Used.CPU = 32 })
	if got, _ := Pick(now, []*Machine{gpuHost, cpuFull}, vm(4, 8)); got != gpuHost {
		t.Fatalf("fallback non-GPU Pick = %v, want gpuHost", got)
	}
	// Once the GPU is already in use, CPU jobs no longer avoid the GPU host.
	gpuBusy := machine("gpu-busy", 16, 64, func(m *Machine) {
		m.GPUs = map[string]int{"rtx-4090": 1}
		m.UsedGPUs = map[string]int{"rtx-4090": 1}
	})
	if got, _ := Pick(now, []*Machine{gpuBusy, cpuOnly}, vm(4, 8)); got != gpuBusy {
		t.Fatalf("busy GPU host should not be avoided: got %v, want gpuBusy", got)
	}
}

func TestHoldAccountsForGPU(t *testing.T) {
	a := machine("a", 16, 64, func(m *Machine) {
		m.GPUs = map[string]int{"rtx-4090": 1}
		m.UsedGPUs = map[string]int{"rtx-4090": 1}
	})
	b := machine("b", 16, 64, func(m *Machine) {
		m.GPUs = map[string]int{"rtx-4090": 1}
	})
	b.Used.CPU = 30 // needs 2 more CPUs (miss=0.5), GPU free vs a missing whole GPU (miss=1.0)
	if got := Hold(now, []*Machine{a, b}, gpuReq("rtx-4090", 1)); got != b {
		t.Fatalf("Hold = %v, want b", got)
	}
}
