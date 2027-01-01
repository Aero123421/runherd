package agent

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
)

func TestUsageMixedAndAdoptPreservesCPUReserve(t *testing.T) {
	dir := t.TempDir()
	// Legacy record without cpu_reserve_milli.
	legacyRec, err := json.Marshal(record{
		Spec:   api.InstanceSpec{ID: "ins-legacy", Resources: api.Resources{CPU: 4, MemoryMiB: 4 << 10, DiskGiB: 64}},
		Status: api.InstanceStatus{ID: "ins-legacy", Phase: api.PhaseRunning},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Explicit record with cpu_reserve_milli.
	explicitRec, err := json.Marshal(record{
		Spec:   api.InstanceSpec{ID: "ins-explicit", Resources: api.Resources{CPU: 4, CPUReserveMilli: 1000, MemoryMiB: 4 << 10, DiskGiB: 64}},
		Status: api.InstanceStatus{ID: "ins-explicit", Phase: api.PhaseRunning},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ins-legacy.json"), legacyRec, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ins-explicit.json"), explicitRec, 0o600); err != nil {
		t.Fatal(err)
	}
	b := &slowBackend{vms: map[string]bool{"ins-legacy": true, "ins-explicit": true}}
	a, err := New(t.Context(), Options{
		VMDir:   dir,
		Backend: b,
		State:   func() api.AgentState { return api.AgentState{CPURatio: 2} },
		Log:     slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := a.instances["ins-legacy"].Spec.Resources.CPUReserveMilli; got != 0 {
		t.Fatalf("adopted legacy CPUReserveMilli = %d, want 0", got)
	}
	if got := a.instances["ins-explicit"].Spec.Resources.CPUReserveMilli; got != 1000 {
		t.Fatalf("adopted explicit CPUReserveMilli = %d, want 1000", got)
	}
	// legacy (4 vCPU @ ratio 2 = 2000m) + explicit (1000m) = 3000m; total 8 vCPUs.
	used, n := a.Usage()
	if n != 2 || used.CPU != 8 || used.CPUReserveMilli != 3000 {
		t.Fatalf("Usage() = (%+v, %d), want (CPU=8 CPUReserveMilli=3000, 2)", used, n)
	}
}
