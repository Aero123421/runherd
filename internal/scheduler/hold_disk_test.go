package scheduler

import (
	"testing"

	"github.com/Aero123421/runherd/internal/api"
)

func TestHoldAccountsForMaxVMsAndGuestMax(t *testing.T) {
	t.Run("prefers machine with free VM slot over one at MaxVMs", func(t *testing.T) {
		slotFull := machine("a", 16, 64, func(m *Machine) {
			m.CPURatio = 1
			m.MaxVMs = 2
			m.Used = api.Resources{CPU: 4, MemoryMiB: 8 * 1024}
			m.Count = map[api.OS]int{api.Linux: 2}
		})
		cpuShort := machine("b", 16, 64, func(m *Machine) {
			m.CPURatio = 1
			m.MaxVMs = 0
			m.Used = api.Resources{CPU: 10, MemoryMiB: 8 * 1024}
			m.Count = map[api.OS]int{api.Linux: 1}
		})
		// a lacks 1 VM slot (1.0); b lacks 2/8 CPUs (0.25).
		if got := Hold(now, []*Machine{slotFull, cpuShort}, vm(8, 16)); got != cpuShort {
			t.Fatalf("Hold = %v, want b", got)
		}
	})

	t.Run("prefers machine with free OS slot over one at Guest.Max", func(t *testing.T) {
		osFull := machine("a", 16, 64, func(m *Machine) {
			m.CPURatio = 1
			m.Guests = []Guest{{Platform: linux, Max: 1}}
			m.Used = api.Resources{CPU: 2, MemoryMiB: 4 * 1024}
			m.Count = map[api.OS]int{api.Linux: 1}
		})
		cpuShort := machine("b", 16, 64, func(m *Machine) {
			m.CPURatio = 1
			m.Guests = []Guest{{Platform: linux, Max: 3}}
			m.Used = api.Resources{CPU: 10, MemoryMiB: 4 * 1024}
			m.Count = map[api.OS]int{api.Linux: 1}
		})
		// a lacks 1 Linux slot (1.0); b lacks 2/8 CPUs (0.25).
		if got := Hold(now, []*Machine{osFull, cpuShort}, vm(8, 16)); got != cpuShort {
			t.Fatalf("Hold = %v, want b", got)
		}
	})

	t.Run("prefers machine fewer VMs over MaxVMs", func(t *testing.T) {
		overTwo := machine("a", 16, 64, func(m *Machine) {
			m.CPURatio = 1
			m.MaxVMs = 2
			m.Count = map[api.OS]int{api.Linux: 3}
		})
		overOne := machine("b", 16, 64, func(m *Machine) {
			m.CPURatio = 1
			m.MaxVMs = 2
			m.Count = map[api.OS]int{api.Linux: 2}
		})
		if got := Hold(now, []*Machine{overTwo, overOne}, vm(8, 16)); got != overOne {
			t.Fatalf("Hold = %v, want b", got)
		}
	})

	t.Run("Guest.Max for another OS does not penalize requested OS", func(t *testing.T) {
		otherOSFull := machine("a", 16, 64, func(m *Machine) {
			m.CPURatio = 1
			m.Guests = []Guest{{Platform: linux, Max: 2}, {Platform: mac, Max: 1}}
			m.Used = api.Resources{CPU: 10, MemoryMiB: 4 * 1024}
			m.Count = map[api.OS]int{api.MacOS: 1, api.Linux: 1}
		})
		moreShort := machine("b", 16, 64, func(m *Machine) {
			m.CPURatio = 1
			m.Guests = []Guest{{Platform: linux, Max: 2}}
			m.Used = api.Resources{CPU: 12, MemoryMiB: 4 * 1024}
			m.Count = map[api.OS]int{api.Linux: 1}
		})
		if got := Hold(now, []*Machine{otherOSFull, moreShort}, vm(8, 16)); got != otherOSFull {
			t.Fatalf("Hold = %v, want a", got)
		}
	})
}

func TestDiskShortageIsNotNever(t *testing.T) {
	lowDisk := machine("low-disk", 8, 64, func(m *Machine) {
		m.Room.DiskGiB = 10
	})
	req := vm(4, 8) // needs 64 GiB disk

	picked, verdicts := Pick(now, []*Machine{lowDisk}, req)
	if picked != nil {
		t.Fatalf("Pick unexpectedly placed on low-disk machine: %+v", picked)
	}
	if len(verdicts) != 1 || verdicts[0].Never {
		t.Fatalf("verdicts = %+v, want single verdict with Never=false", verdicts)
	}
	if bad, why := Impossible(now, []*Machine{lowDisk}, req); bad {
		t.Fatalf("Impossible = true (%v), want false for temporary disk shortage", why)
	}
	if lowDisk.Could(now, req) {
		t.Fatalf("Could should remain false while free disk is below request")
	}

	// CPU and memory remain permanent failures.
	if bad, why := Impossible(now, []*Machine{machine("cpu", 2, 64)}, req); !bad || !why[0].Never {
		t.Fatalf("CPU shortage: bad=%v why=%+v, want Never=true", bad, why)
	}
	if bad, why := Impossible(now, []*Machine{machine("mem", 8, 4)}, req); !bad || !why[0].Never {
		t.Fatalf("memory shortage: bad=%v why=%+v, want Never=true", bad, why)
	}
}

func TestHoldAndVerdictUseImageDiskGiB(t *testing.T) {
	// retired64 holds a 64 GiB image digest: Room=100, Used=40 -> lacks 4/64 = 0.0625.
	// active16 holds a 16 GiB active digest: Room=100, Used=86 -> lacks 2/16 = 0.125.
	// Subtracting extra (48) from Room.DiskGiB would wrongly report retired64 lacking
	// 4/16 = 0.25 and pick active16.
	retired64 := machine("retired64", 16, 64, func(m *Machine) {
		m.Room.DiskGiB = 100
		m.Used = api.Resources{CPU: 2, MemoryMiB: 4 * 1024, DiskGiB: 40}
		m.Images = []string{"linux"}
		m.ImageDiskGiB = map[string]int64{"linux": 64}
	})
	active16 := machine("active16", 16, 64, func(m *Machine) {
		m.Room.DiskGiB = 100
		m.Used = api.Resources{CPU: 2, MemoryMiB: 4 * 1024, DiskGiB: 86}
		m.Images = []string{"linux"}
		m.ImageDiskGiB = map[string]int64{"linux": 16}
	})
	req := Request{
		Platform:  linux,
		Resources: api.Resources{CPU: 2, MemoryMiB: 4 * 1024, DiskGiB: 16},
		Image:     "linux",
	}
	if got := Hold(now, []*Machine{active16, retired64}, req); got != retired64 {
		t.Fatalf("Hold = %v, want retired64 (lacks 4/64 < 2/16)", got)
	}

	// Verdict reports actual Room.DiskGiB and effective ImageDiskGiB need (including 0 GiB room).
	for _, room := range []int64{40, 0} {
		m := machine("low", 8, 64, func(m *Machine) {
			m.Room.DiskGiB = room
			m.Images = []string{"linux"}
			m.ImageDiskGiB = map[string]int64{"linux": 64}
		})
		picked, verdicts := Pick(now, []*Machine{m}, req)
		if picked != nil || len(verdicts) != 1 || verdicts[0].Never {
			t.Fatalf("room=%d: Pick = (%+v, %+v), want single temporary verdict", room, picked, verdicts)
		}
		want := "has 40 GiB of disk for jobs, 64 needed"
		if room == 0 {
			want = "has 0 GiB of disk for jobs, 64 needed"
		}
		if verdicts[0].Reason != want {
			t.Fatalf("room=%d: Reason = %q, want %q", room, verdicts[0].Reason, want)
		}
	}
}
