package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

func TestSizeGPUCapacityWithLowDisk(t *testing.T) {
	s := startServer(t, func(c *config.Server) {
		c.Sizes = map[string]config.Size{"gpu": {
			OS: api.Linux, Arch: api.X64, CPU: 4, CPUReserve: 1, Memory: 8 * config.GiB,
			Disk: 64 * config.GiB, Image: "linux-x64", GPU: config.GPUSize{Class: "rtx-4090", Count: 1},
		}}
	})
	viewer := s.person(api.RoleViewer)
	machine := func(name string) func(int64, map[string]int) {
		facts := api.Facts{Hostname: name, Backends: []api.BackendFacts{{Name: "qemu", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}}}
		m := s.machine(name, facts)
		sync := api.SyncRequest{Facts: facts, Session: "a", State: api.AgentState{
			Mode: "dedicated", Accepting: true, CPURatio: 1,
			Room:   api.Resources{CPU: 8, MemoryMiB: 16 << 10},
			Images: []api.ImageState{{Name: "linux-x64", Phase: "ready"}},
		}}
		return func(disk int64, gpus map[string]int) {
			t.Helper()
			sync.Seq++
			sync.State.Room.DiskGiB, sync.State.GPUs = disk, gpus
			_, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", sync, nil)
			adminCheck(t, err)
		}
	}
	check := func(count int, problem string) {
		t.Helper()
		sizes := adminGet[[]api.Size](t, viewer, "sizes")
		if len(sizes) != 1 || sizes[0].Machines != count {
			t.Fatalf("sizes = %+v, want %d capable machines", sizes, count)
		}
		if got := sizes[0].Problem; !strings.Contains(got, problem) || (problem == "" && got != "") {
			t.Errorf("size problem = %q, want %q", got, problem)
		}
		if s.fleet.Offered("gpu", nil) != (count > 0) {
			t.Errorf("fleet offer disagrees with %d capable machines", count)
		}
	}
	one := machine("one")
	one(63, nil)
	check(0, "rtx-4090")
	one(63, map[string]int{"a100": 1})
	check(0, "rtx-4090")
	two := machine("two")
	two(63, map[string]int{"rtx-4090": 1})
	check(1, "disk")
	two(64, map[string]int{"rtx-4090": 1})
	check(1, "")
	one(64, map[string]int{"a100": 1})
	check(1, "")
	one(63, map[string]int{"rtx-4090": 1})
	check(2, "")
}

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
