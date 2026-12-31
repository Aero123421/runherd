package server

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func TestRecoveryDetectsAssignmentReceivedBeforeHandOut(t *testing.T) {
	ctx := t.Context()
	db := storetest.Open(t)
	if err := db.PutAgent(ctx, &store.Agent{ID: "machine", Name: "worker"}); err != nil {
		t.Fatal(err)
	}
	for _, vm := range []*store.Instance{
		{ID: "warm-idle", AgentID: "machine", Purpose: api.PurposeWarm, State: api.InstanceReady},
		{ID: "warm-got-assign", AgentID: "machine", Purpose: api.PurposeWarm, State: api.InstanceReady},
		{ID: "gh-ready-assign", AgentID: "machine", Purpose: api.PurposeGitHub, State: api.InstanceReady},
		{ID: "gh-already-assigned", AgentID: "machine", Purpose: api.PurposeGitHub, State: api.InstanceAssigned},
	} {
		if err := db.PutInstance(ctx, vm); err != nil {
			t.Fatal(err)
		}
	}

	var logs syncBuffer
	rec, err := newRecoveryState(ctx, db, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	rec.observeSync("machine", rec.known["machine"], "current", "1", api.SyncRequest{
		Instances: []api.InstanceStatus{
			{ID: "warm-idle", Phase: api.PhaseReady},
			{ID: "warm-got-assign", Phase: api.PhaseReady, AssignmentReceived: true},
			{ID: "gh-ready-assign", Phase: api.PhaseReady, AssignmentReceived: true},
			{ID: "gh-already-assigned", Phase: api.PhaseReady, AssignmentReceived: true},
		},
	})
	out := logs.String()
	if !strings.Contains(out, "recovery observed known agent drift") ||
		!strings.Contains(out, "advanced_vms=2") ||
		!strings.Contains(out, "advanced_vm_ids=\"[gh-ready-assign warm-got-assign]\"") {
		t.Fatalf("expected warm-got-assign and gh-ready-assign flagged as advanced:\n%s", out)
	}
}

func TestRecoveryLogSuppressionPreservesCriticalTransitions(t *testing.T) {
	newState := func(logs *syncBuffer, expectedIDs ...string) *recoveryState {
		expected := make(map[string]recoveryVM, len(expectedIDs))
		owner := make(map[string]string, len(expectedIDs))
		for _, id := range expectedIDs {
			expected[id] = recoveryVM{}
			owner[id] = "agt-k"
		}
		return &recoveryState{
			database: "sqlite",
			log:      slog.New(slog.NewTextHandler(logs, nil)),
			known: map[string]*recoveryKnown{
				"agt-k": {
					id: "agt-k", name: "k", certSerial: "1",
					expected: expected,
					ending:   map[string]struct{}{},
				},
			},
			dbVMOwner: owner,
			observed:  map[string]*recoveryObserved{},
			unknown:   map[string]*recoveryObserved{},
		}
	}

	t.Run("incomplete to complete and new advanced_vms bypass routine limit", func(t *testing.T) {
		var logs syncBuffer
		rs := newState(&logs, "ins-missing", "ins-adv-1", "ins-adv-2")
		known := rs.known["agt-k"]

		// Exhaust routine log update budget with incomplete reports.
		for i := range recoveryMaxLogUpdates {
			rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{
				Facts:               api.Facts{Hostname: fmt.Sprintf("host-%d", i)},
				State:               api.AgentState{Reason: "probing"},
				InventoryIncomplete: true,
			})
		}
		// Another routine incomplete change is suppressed and warns once.
		for i := range 3 {
			rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{
				Facts:               api.Facts{Hostname: fmt.Sprintf("noise-%d", i)},
				State:               api.AgentState{Reason: "still probing"},
				InventoryIncomplete: true,
			})
		}
		if got := strings.Count(logs.String(), "suppressing routine updates"); got != 1 {
			t.Fatalf("expected single routine suppression warning, got %d:\n%s", got, logs.String())
		}

		// Transition incomplete -> complete must NOT be suppressed.
		logs.mu.Lock()
		logs.b.Reset()
		logs.mu.Unlock()
		rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{
			Facts:     api.Facts{Hostname: "host-ready", Backends: []api.BackendFacts{{Name: "qemu"}}},
			State:     api.AgentState{Accepting: true},
			Instances: []api.InstanceStatus{{ID: "ins-adv-1", Phase: api.PhaseReady}, {ID: "ins-adv-2", Phase: api.PhaseReady}},
		})
		out := logs.String()
		if !strings.Contains(out, "missing_vms=1") || !strings.Contains(out, "ins-missing") {
			t.Fatalf("incomplete -> complete transition was suppressed:\n%s", out)
		}

		// Flapping back incomplete -> complete must stay suppressed.
		logs.mu.Lock()
		logs.b.Reset()
		logs.mu.Unlock()
		rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{
			Facts:               api.Facts{Hostname: "host-flap"},
			InventoryIncomplete: true,
		})
		rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{
			Facts:     api.Facts{Hostname: "host-flap-complete", Backends: []api.BackendFacts{{Name: "qemu"}}},
			State:     api.AgentState{Accepting: true},
			Instances: []api.InstanceStatus{{ID: "ins-adv-1", Phase: api.PhaseReady}, {ID: "ins-adv-2", Phase: api.PhaseReady}},
		})
		if logs.String() != "" {
			t.Fatalf("expected post-limit flapping transition to stay suppressed, got:\n%s", logs.String())
		}

		// New advanced VM after routine limit must NOT be suppressed.
		rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{
			Facts:     api.Facts{Hostname: "host-adv-1", Backends: []api.BackendFacts{{Name: "qemu"}}},
			State:     api.AgentState{Accepting: true},
			Instances: []api.InstanceStatus{{ID: "ins-adv-1", Phase: api.PhaseReady, AssignmentReceived: true}, {ID: "ins-adv-2", Phase: api.PhaseReady}},
		})
		out = logs.String()
		if !strings.Contains(out, "advanced_vms=1") || !strings.Contains(out, "new_advanced_vm_ids=[ins-adv-1]") {
			t.Fatalf("new advanced_vms after limit was suppressed:\n%s", out)
		}

		// Same advanced VM with noisy hostname change must be suppressed.
		logs.mu.Lock()
		logs.b.Reset()
		logs.mu.Unlock()
		rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{
			Facts:     api.Facts{Hostname: "host-adv-1-noise", Backends: []api.BackendFacts{{Name: "qemu"}}},
			State:     api.AgentState{Accepting: true},
			Instances: []api.InstanceStatus{{ID: "ins-adv-1", Phase: api.PhaseReady, AssignmentReceived: true}, {ID: "ins-adv-2", Phase: api.PhaseReady}},
		})
		if logs.String() != "" {
			t.Fatalf("repeated advanced VM should be suppressed, got:\n%s", logs.String())
		}

		// Second newly advanced VM must be logged again.
		rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{
			Facts:     api.Facts{Hostname: "host-adv-2", Backends: []api.BackendFacts{{Name: "qemu"}}},
			State:     api.AgentState{Accepting: true},
			Instances: []api.InstanceStatus{{ID: "ins-adv-1", Phase: api.PhaseReady, AssignmentReceived: true}, {ID: "ins-adv-2", Phase: api.PhaseRunning}},
		})
		out = logs.String()
		if !strings.Contains(out, "advanced_vms=2") || !strings.Contains(out, "new_advanced_vm_ids=[ins-adv-2]") {
			t.Fatalf("second new advanced VM was suppressed:\n%s", out)
		}
	})

	t.Run("a new advanced VM outside the sample before the log limit", func(t *testing.T) {
		var ids []string
		var statuses []api.InstanceStatus
		for i := range recoveryMaxLoggedVMs + 2 {
			id := fmt.Sprintf("ins-%03d", i)
			ids = append(ids, id)
			statuses = append(statuses, api.InstanceStatus{ID: id, Phase: api.PhaseRunning})
		}
		tail := &statuses[len(statuses)-1]
		tail.Phase = api.PhaseReady
		var logs syncBuffer
		rs := newState(&logs, ids...)
		req := api.SyncRequest{Instances: statuses}
		rs.observeSync("agt-k", rs.known["agt-k"], "current", "1", req)
		tail.Phase = api.PhaseRunning
		rs.observeSync("agt-k", rs.known["agt-k"], "current", "1", req)
		rs.observeSync("agt-k", rs.known["agt-k"], "current", "1", req)
		if strings.Count(logs.String(), "new_advanced_vm_ids=["+tail.ID+"]") != 1 {
			t.Fatalf("expected exactly one report for %s: %s", tail.ID, logs.String())
		}
	})

	t.Run("over 64 advanced VMs still surfaces new tail ID and enforces critical cap", func(t *testing.T) {
		var ids []string
		total := recoveryMaxLoggedVMs + recoveryMaxCriticalUpdates + 5
		for i := range total {
			ids = append(ids, fmt.Sprintf("ins-%03d", i))
		}
		var logs syncBuffer
		rs := newState(&logs, ids...)
		known := rs.known["agt-k"]

		for i := range recoveryMaxLogUpdates {
			rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{
				Facts: api.Facts{Hostname: fmt.Sprintf("host-%d", i)},
			})
		}

		var statuses []api.InstanceStatus
		for i := range recoveryMaxLoggedVMs {
			statuses = append(statuses, api.InstanceStatus{ID: ids[i], Phase: api.PhaseRunning})
		}
		rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{Instances: statuses})
		logs.mu.Lock()
		logs.b.Reset()
		logs.mu.Unlock()

		// Add tail ID beyond recoveryMaxLoggedVMs; it must appear in new_advanced_vm_ids.
		statuses = append(statuses, api.InstanceStatus{ID: ids[recoveryMaxLoggedVMs], Phase: api.PhaseRunning})
		rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{Instances: statuses})
		if !strings.Contains(logs.String(), "new_advanced_vm_ids=["+ids[recoveryMaxLoggedVMs]+"]") {
			t.Fatalf("tail advanced VM missing from new_advanced_vm_ids:\n%s", logs.String())
		}

		// Exhaust remaining critical budget and verify critical-limit warning fires once.
		for i := recoveryMaxLoggedVMs + 1; i < total; i++ {
			statuses = append(statuses, api.InstanceStatus{ID: ids[i], Phase: api.PhaseRunning})
			rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{Instances: statuses})
		}
		if got := strings.Count(logs.String(), "suppressing further updates"); got != 1 {
			t.Fatalf("expected single critical suppression warning, got %d:\n%s", got, logs.String())
		}
	})
}
