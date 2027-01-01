package scheduler

import (
	"testing"

	"github.com/Aero123421/runherd/internal/api"
)

func vmReserve(cpu, reserveMilli int, memGiB int64) Request {
	return Request{
		Platform:  linux,
		Resources: api.Resources{CPU: cpu, CPUReserveMilli: reserveMilli, MemoryMiB: memGiB * 1024, DiskGiB: 64},
		Image:     "linux-x64",
	}
}

func TestEightCoreMixedLoads(t *testing.T) {
	buildReq := vmReserve(4, 4000, 8)
	testReq := vmReserve(4, 1000, 4)

	// Build only: max 2 on an 8-core machine.
	m := machine("m", 8, 64)
	for i := range 2 {
		if !m.Fits(now, buildReq) {
			t.Fatalf("build %d should fit", i+1)
		}
		m.Reserve(buildReq)
	}
	if m.Fits(now, buildReq) {
		t.Fatal("3rd build should not fit on 8 cores")
	}
	if m.ReservedMilli() != 8000 || m.Used.CPU != 8 {
		t.Fatalf("after 2 builds: reserved=%d vcpu=%d", m.ReservedMilli(), m.Used.CPU)
	}

	// Test only: max 8 on an 8-core machine (32 vCPUs total).
	m = machine("m", 8, 64)
	for i := range 8 {
		if !m.Fits(now, testReq) {
			t.Fatalf("test %d should fit", i+1)
		}
		m.Reserve(testReq)
	}
	if m.Fits(now, testReq) {
		t.Fatal("9th test should not fit on 8 cores")
	}
	if m.ReservedMilli() != 8000 || m.Used.CPU != 32 {
		t.Fatalf("after 8 tests: reserved=%d vcpu=%d", m.ReservedMilli(), m.Used.CPU)
	}

	// Mixed: 1 build (4.0) + 4 tests (4.0) = 8.0 cores (20 vCPUs).
	m = machine("m", 8, 64)
	m.Reserve(buildReq)
	for i := range 4 {
		if !m.Fits(now, testReq) {
			t.Fatalf("test %d beside build should fit", i+1)
		}
		m.Reserve(testReq)
	}
	if m.Fits(now, testReq) {
		t.Fatal("5th test beside build should not fit")
	}
	if m.ReservedMilli() != 8000 || m.Used.CPU != 20 {
		t.Fatalf("after 1 build + 4 tests: reserved=%d vcpu=%d", m.ReservedMilli(), m.Used.CPU)
	}

	// Release symmetry with mixed explicit + legacy VMs.
	legacyReq := vm(4, 4) // 2000m on CPURatio: 2
	m = machine("m", 8, 64)
	m.Reserve(buildReq)  // 4000m
	m.Reserve(legacyReq) // +2000m = 6000m
	m.Reserve(testReq)   // +1000m = 7000m
	if !m.Fits(now, testReq) {
		t.Fatal("2nd test (total 8000m) should fit")
	}
	m.Release(legacyReq) // 5000m
	if m.ReservedMilli() != 5000 || m.UsedImplicitCPU != 0 || m.UsedExplicitReserveMilli != 5000 {
		t.Fatalf("after release legacy: reserved=%d imp=%d exp=%d", m.ReservedMilli(), m.UsedImplicitCPU, m.UsedExplicitReserveMilli)
	}
	m.Release(buildReq)
	m.Release(testReq)
	if m.ReservedMilli() != 0 || m.Used.CPU != 0 || m.UsedExplicitReserveMilli != 0 || m.UsedImplicitCPU != 0 {
		t.Fatalf("after release all: reserved=%d used=%+v exp=%d imp=%d", m.ReservedMilli(), m.Used, m.UsedExplicitReserveMilli, m.UsedImplicitCPU)
	}
}

func TestFractionalRatiosExactLegacyAndMixed(t *testing.T) {
	tests := []struct {
		name     string
		roomCPU  int
		ratio    float64
		vmCPU    int
		wantFits int
	}{
		{"8c ratio 1.5 with 4vcpu", 8, 1.5, 4, 3},
		{"4c ratio 1.5 with 1vcpu", 4, 1.5, 1, 6},
		{"8c ratio 3 with 4vcpu", 8, 3, 4, 6},
		{"7c ratio 1.3 with 1vcpu", 7, 1.3, 1, 9},
		{"8c ratio 1.25 with 2vcpu", 8, 1.25, 2, 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := machine("m", tt.roomCPU, 64, func(m *Machine) { m.CPURatio = tt.ratio })
			req := vm(tt.vmCPU, 1)
			fit := 0
			for m.Fits(now, req) {
				m.Reserve(req)
				fit++
				if fit > 100 {
					t.Fatal("infinite loop")
				}
			}
			if fit != tt.wantFits {
				t.Errorf("fit %d legacy VMs, want %d (room=%d ratio=%v vm=%d)", fit, tt.wantFits, tt.roomCPU, tt.ratio, tt.vmCPU)
			}
		})
	}

	// Mixed on fractional ratio 3: 3 legacy 4-vCPU VMs = 12 vCPU = 4000m (NOT 3*1334=4002m),
	// so one 4000m build VM still fits cleanly.
	m := machine("m", 8, 64, func(m *Machine) { m.CPURatio = 3 })
	for range 3 {
		m.Reserve(vm(4, 1))
	}
	buildReq := vmReserve(4, 4000, 8)
	if !m.Fits(now, buildReq) {
		t.Fatalf("build should fit beside 12 legacy vCPUs at ratio 3 (reserved=%d)", m.ReservedMilli())
	}
	m.Reserve(buildReq)
	if m.ReservedMilli() != 8000 {
		t.Fatalf("reserved = %d, want 8000", m.ReservedMilli())
	}
	if m.Fits(now, vmReserve(1, 250, 1)) {
		t.Fatal("no more CPU reserve should remain")
	}

	// Pure legacy Pick preserves exact v0.1 selection including cache affinity tie-break.
	a := machine("a", 8, 64, func(m *Machine) { m.CPURatio = 2; m.Reserve(vm(1, 1)) })
	b := machine("b", 8, 64, func(m *Machine) { m.CPURatio = 2 })
	if got, _ := Pick(now, []*Machine{a, b}, vm(1, 1), "a"); got != b {
		t.Errorf("legacy Pick favored %s over %s (expected exact legacy quarter-load behavior)", got.ID, b.ID)
	}
}

func TestPickAndHoldUseReservedCores(t *testing.T) {
	// 4 test VMs (16 vCPU, 4000m) and 1 build VM (4 vCPU, 4000m) are equal real-core load.
	testsHost := machine("tests", 8, 64)
	for range 4 {
		testsHost.Reserve(vmReserve(4, 1000, 2))
	}
	buildHost := machine("build", 8, 64)
	buildHost.Reserve(vmReserve(4, 4000, 8))

	req := vmReserve(4, 1000, 2)
	if got, _ := Pick(now, []*Machine{testsHost, buildHost}, req, "tests"); got != testsHost {
		t.Errorf("expected cache-preferred testsHost on equal reserved load, got %v", got)
	}
	if got, _ := Pick(now, []*Machine{testsHost, buildHost}, req, "build"); got != buildHost {
		t.Errorf("expected cache-preferred buildHost on equal reserved load, got %v", got)
	}

	// Hold picks the machine with smaller reserved-core deficit, not smaller vCPU count.
	manyTests := machine("manyTests", 8, 64)
	for range 5 { // 20 vCPU, 5000m reserved (lacks 1000m for 4000m build)
		manyTests.Reserve(vmReserve(4, 1000, 2))
	}
	twoBuilds := machine("twoBuilds", 8, 64)
	twoBuilds.Reserve(vmReserve(4, 4000, 8))
	twoBuilds.Reserve(vmReserve(2, 2000, 4)) // 6 vCPU, 6000m reserved (lacks 2000m for 4000m build)

	if got := Hold(now, []*Machine{manyTests, twoBuilds}, vmReserve(4, 4000, 8)); got != manyTests {
		t.Errorf("Hold = %v, want manyTests (5000m reserved < 6000m reserved)", got)
	}
}

func TestMaxVCPUsAndLimitsCPUGuard(t *testing.T) {
	testReq := vmReserve(4, 1000, 4)

	// New agent with limits.cpu: 4 (MaxVCPUs: 4, CPURatio: 1).
	limited := machine("limited", 4, 64, func(m *Machine) { m.CPURatio = 1; m.MaxVCPUs = 4 })
	if !limited.Fits(now, testReq) {
		t.Fatal("first 4-vCPU test VM should fit")
	}
	limited.Reserve(testReq)
	if limited.Fits(now, testReq) {
		t.Fatal("second 4-vCPU test VM must not bypass limits.cpu via cpu_reserve")
	}

	// Older agent without MaxVCPUs field (MaxVCPUs: 0, CPURatio: 1).
	legacyLimited := machine("old", 4, 64, func(m *Machine) { m.CPURatio = 1 })
	legacyLimited.Reserve(testReq)
	if legacyLimited.Fits(now, testReq) {
		t.Fatal("legacy agent with CPURatio=1 must not be bypassed by cpu_reserve")
	}

	// limits.cpu: 4 with explicit cpu_ratio: 2 caps total vCPUs at 8.
	explicitRatio := machine("explicit", 4, 64, func(m *Machine) { m.CPURatio = 2; m.MaxVCPUs = 8 })
	explicitRatio.Reserve(testReq)
	if !explicitRatio.Fits(now, testReq) {
		t.Fatal("second test VM (8 vCPUs == MaxVCPUs) should fit")
	}
	explicitRatio.Reserve(testReq)
	if explicitRatio.Fits(now, testReq) {
		t.Fatal("third test VM (12 vCPUs > MaxVCPUs 8) must be rejected")
	}

	// Image build reserves 1.0x real cores even on CPURatio: 2.
	m := machine("builder", 8, 64)
	m.ReserveBuild(api.Resources{CPU: 4, MemoryMiB: 4 << 10, DiskGiB: 64})
	if m.ReservedMilli() != 4000 {
		t.Fatalf("build ReservedMilli = %d, want 4000", m.ReservedMilli())
	}
}
