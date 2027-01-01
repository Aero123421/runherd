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

func TestRecoveryIncompleteToCompleteAfterCompleteRoutineLimit(t *testing.T) {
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

	completeReq := func(host string, vmIDs ...string) api.SyncRequest {
		insts := make([]api.InstanceStatus, 0, len(vmIDs))
		for _, id := range vmIDs {
			insts = append(insts, api.InstanceStatus{ID: id, Phase: api.PhaseReady})
		}
		return api.SyncRequest{
			Facts:     api.Facts{Hostname: host, Backends: []api.BackendFacts{{Name: "qemu"}}},
			State:     api.AgentState{Accepting: true},
			Instances: insts,
		}
	}

	t.Run("unknown agent returns to a complete inventory", func(t *testing.T) {
		var logs syncBuffer
		rs := newState(&logs)
		report := func(req api.SyncRequest) { rs.observeSync("agt-u", nil, "unknown", "2", req) }
		for i := range recoveryMaxLogUpdates + 2 {
			report(completeReq(fmt.Sprintf("host-%d", i)))
		}
		report(api.SyncRequest{InventoryIncomplete: true})
		report(completeReq("host-final"))
		report(completeReq("host-final"))
		if got := strings.Count(logs.String(), "inventory_transition=incomplete_to_complete"); got != 1 {
			t.Fatalf("got %d completion transitions, want 1", got)
		}
	})

	for _, count := range []int{14, 15, 16, 17} {
		t.Run(fmt.Sprintf("complete_updates_%d_then_incomplete_then_complete", count), func(t *testing.T) {
			var logs syncBuffer
			rs := newState(&logs, "ins-missing", "ins-live")
			known := rs.known["agt-k"]

			for i := range count {
				rs.observeSync("agt-k", known, "current", "1", completeReq(fmt.Sprintf("host-%d", i), "ins-missing", "ins-live"))
			}

			// First incomplete report after complete reports.
			rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{
				Facts:               api.Facts{Hostname: "host-probe"},
				State:               api.AgentState{Reason: "probing"},
				InventoryIncomplete: true,
			})
			// Repeat identical incomplete report.
			rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{
				Facts:               api.Facts{Hostname: "host-probe"},
				State:               api.AgentState{Reason: "probing"},
				InventoryIncomplete: true,
			})

			logs.mu.Lock()
			logs.b.Reset()
			logs.mu.Unlock()

			// Return to complete inventory with ins-missing newly confirmed missing.
			rs.observeSync("agt-k", known, "current", "1", completeReq("host-back", "ins-live"))
			out := logs.String()
			if !strings.Contains(out, "missing_vms=1") || !strings.Contains(out, "ins-missing") || !strings.Contains(out, "inventory_transition=incomplete_to_complete") {
				t.Fatalf("count=%d: incomplete->complete transition missing expected diagnostics:\n%s", count, out)
			}

			obs := rs.observed["agt-k"]
			wantCrit := 1
			if count == 14 {
				wantCrit = 0
			}
			if obs.criticalUpdates != wantCrit {
				t.Fatalf("count=%d: criticalUpdates=%d, want %d", count, obs.criticalUpdates, wantCrit)
			}

			// Repeated identical complete report produces no extra log.
			logs.mu.Lock()
			logs.b.Reset()
			logs.mu.Unlock()
			rs.observeSync("agt-k", known, "current", "1", completeReq("host-back", "ins-live"))
			if logs.String() != "" {
				t.Fatalf("count=%d: repeated complete report should be silent:\n%s", count, logs.String())
			}

			// Subsequent flap incomplete -> complete after limit stays suppressed.
			if count >= 15 {
				rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{
					Facts:               api.Facts{Hostname: "host-flap"},
					InventoryIncomplete: true,
				})
				rs.observeSync("agt-k", known, "current", "1", completeReq("host-flap-back", "ins-live"))
				flap := logs.String()
				if strings.Contains(flap, "missing_vms") || strings.Contains(flap, "inventory_transition") {
					t.Fatalf("count=%d: post-limit flap transition should stay suppressed:\n%s", count, flap)
				}
				// For count==15 the routine suppression warning has not fired yet until this flap;
				// for count>=16 it already fired earlier so no new log should appear at all.
				if count == 15 {
					if strings.Count(flap, "suppressing routine updates") != 1 {
						t.Fatalf("count=%d: expected single routine suppression warning:\n%s", count, flap)
					}
				} else if flap != "" {
					t.Fatalf("count=%d: post-limit flap should stay silent:\n%s", count, flap)
				}
			}
		})
	}

	t.Run("old agent probe failure shape transitions cleanly after routine limit", func(t *testing.T) {
		var logs syncBuffer
		rs := newState(&logs, "ins-missing")
		known := rs.known["agt-k"]

		for i := range recoveryMaxLogUpdates {
			rs.observeSync("agt-k", known, "current", "1", completeReq(fmt.Sprintf("host-%d", i), "ins-missing"))
		}
		rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{
			Facts: api.Facts{Hostname: "host-probe"},
			State: api.AgentState{Accepting: false, Reason: "it cannot run VMs: temporary error"},
		})
		if got := strings.Count(logs.String(), "suppressing routine updates"); got != 1 {
			t.Fatalf("expected 1 routine suppression warning, got %d:\n%s", got, logs.String())
		}
		logs.mu.Lock()
		logs.b.Reset()
		logs.mu.Unlock()

		rs.observeSync("agt-k", known, "current", "1", completeReq("host-back"))
		out := logs.String()
		if !strings.Contains(out, "missing_vms=1") || !strings.Contains(out, "ins-missing") || !strings.Contains(out, "inventory_transition=incomplete_to_complete") {
			t.Fatalf("old-agent probe transition suppressed:\n%s", out)
		}
	})

	t.Run("advanced VM and incomplete->complete share bounded critical budget", func(t *testing.T) {
		var ids []string
		for i := range recoveryMaxCriticalUpdates + 2 {
			ids = append(ids, fmt.Sprintf("ins-%02d", i))
		}
		var logs syncBuffer
		rs := newState(&logs, ids...)
		known := rs.known["agt-k"]

		for i := range recoveryMaxLogUpdates {
			rs.observeSync("agt-k", known, "current", "1", completeReq(fmt.Sprintf("host-%d", i), ids...))
		}
		// Exhaust critical budget with new advanced VMs.
		var insts []api.InstanceStatus
		for i := range recoveryMaxCriticalUpdates {
			insts = append(insts, api.InstanceStatus{ID: ids[i], Phase: api.PhaseRunning})
			rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{
				Facts:     api.Facts{Hostname: "host-adv", Backends: []api.BackendFacts{{Name: "qemu"}}},
				State:     api.AgentState{Accepting: true},
				Instances: insts,
			})
		}
		logs.mu.Lock()
		logs.b.Reset()
		logs.mu.Unlock()

		rs.observeSync("agt-k", known, "current", "1", api.SyncRequest{
			Facts:               api.Facts{Hostname: "host-probe"},
			InventoryIncomplete: true,
		})
		rs.observeSync("agt-k", known, "current", "1", completeReq("host-back", ids[0]))
		if got := strings.Count(logs.String(), "suppressing further updates"); got != 1 {
			t.Fatalf("expected single critical limit warning, got %d:\n%s", got, logs.String())
		}
	})

	t.Run("restart logs missing VMs again without mutating DB", func(t *testing.T) {
		ctx := t.Context()
		db := storetest.Open(t)
		if err := db.PutAgent(ctx, &store.Agent{ID: "agt-k", Name: "k", CertSerial: "1"}); err != nil {
			t.Fatal(err)
		}
		if err := db.PutInstance(ctx, &store.Instance{ID: "ins-missing", AgentID: "agt-k", Purpose: api.PurposeGitHub, State: api.InstanceReady}); err != nil {
			t.Fatal(err)
		}

		var logs syncBuffer
		rs1, err := newRecoveryState(ctx, db, slog.New(slog.NewTextHandler(&logs, nil)))
		if err != nil {
			t.Fatal(err)
		}
		for i := range recoveryMaxLogUpdates {
			rs1.observeSync("agt-k", rs1.known["agt-k"], "current", "1", completeReq(fmt.Sprintf("host-%d", i), "ins-missing"))
		}
		rs1.observeSync("agt-k", rs1.known["agt-k"], "current", "1", api.SyncRequest{
			Facts:               api.Facts{Hostname: "host-probe"},
			InventoryIncomplete: true,
		})
		rs1.observeSync("agt-k", rs1.known["agt-k"], "current", "1", completeReq("host-back"))
		if !strings.Contains(logs.String(), "inventory_transition=incomplete_to_complete") || !strings.Contains(logs.String(), "ins-missing") {
			t.Fatalf("expected transition log before restart:\n%s", logs.String())
		}

		logs.mu.Lock()
		logs.b.Reset()
		logs.mu.Unlock()
		rs2, err := newRecoveryState(ctx, db, slog.New(slog.NewTextHandler(&logs, nil)))
		if err != nil {
			t.Fatal(err)
		}
		rs2.observeSync("agt-k", rs2.known["agt-k"], "current", "1", completeReq("host-back"))
		if !strings.Contains(logs.String(), "missing_vms=1") || !strings.Contains(logs.String(), "ins-missing") {
			t.Fatalf("expected fresh observer after restart to log missing VM:\n%s", logs.String())
		}
		inst, err := db.Instance(ctx, "ins-missing")
		if err != nil || inst.State != api.InstanceReady {
			t.Fatalf("recovery mutated DB instance: %+v, err=%v", inst, err)
		}
	})
}
