package server

import (
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

func TestAdminAbleGPU(t *testing.T) {
	linux := api.Platform{OS: api.Linux, Arch: api.X64}
	size := config.Size{
		OS: api.Linux, Arch: api.X64, CPU: 4, Memory: 8 * config.GiB, Disk: 64 * config.GiB,
		GPU: config.GPUSize{Class: "rtx-4090", Count: 1},
	}
	baseMachine := api.Machine{
		Facts: api.Facts{Backends: []api.BackendFacts{{Name: "qemu", Guests: []api.Platform{linux}}}},
		State: api.AgentState{
			Accepting: true,
			Room:      api.Resources{CPU: 16, MemoryMiB: 64 << 10, DiskGiB: 500},
			CPURatio:  1,
		},
	}
	if adminAble(baseMachine, size) {
		t.Fatal("legacy machine without GPUs must not satisfy GPU size")
	}
	otherGPU := baseMachine
	otherGPU.State.GPUs = map[string]int{"a100": 1}
	if adminAble(otherGPU, size) {
		t.Fatal("mismatched GPU class must not satisfy GPU size")
	}
	matchGPU := baseMachine
	matchGPU.State.GPUs = map[string]int{"rtx-4090": 1}
	if !adminAble(matchGPU, size) {
		t.Fatal("matching GPU machine should satisfy GPU size")
	}
}
