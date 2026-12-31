package server

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
)

func TestRecoveryIncompleteInventory(t *testing.T) {
	newState := func(logs *syncBuffer) *recoveryState {
		return &recoveryState{
			database: "sqlite",
			log:      slog.New(slog.NewTextHandler(logs, nil)),
			known: map[string]*recoveryKnown{
				"agt-k": {
					id: "agt-k", name: "k", certSerial: "1",
					expected: map[string]recoveryVM{"ins-live-1": {}},
					ending:   map[string]struct{}{},
				},
			},
			dbVMOwner: map[string]string{"ins-live-1": "agt-k"},
			observed:  map[string]*recoveryObserved{},
			unknown:   map[string]*recoveryObserved{},
		}
	}

	for _, tc := range []struct {
		name string
		req  api.SyncRequest
	}{
		{
			name: "explicit inventory_incomplete",
			req: api.SyncRequest{
				Session: "probe", Seq: 1,
				Facts:               api.Facts{Hostname: "host-k"},
				State:               api.AgentState{Accepting: false, Reason: "hypervisor booting\x1b[31m\u202e"},
				Instances:           []api.InstanceStatus{},
				InventoryIncomplete: true,
			},
		},
		{
			name: "old agent probe failure shape",
			req: api.SyncRequest{
				Session: "probe", Seq: 1,
				Facts:     api.Facts{Hostname: "host-k"},
				State:     api.AgentState{Accepting: false, Reason: "it cannot run VMs: temporary probe error"},
				Instances: []api.InstanceStatus{},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs syncBuffer
			rs := newState(&logs)
			rs.observeSync("agt-k", rs.known["agt-k"], "current", "1", tc.req)
			out := logs.String()
			if !strings.Contains(out, "inventory_incomplete=true") || !strings.Contains(out, "expected_vms=1") {
				t.Fatalf("expected incomplete inventory warning with expected_vms=1, got:\n%s", out)
			}
			if strings.Contains(out, "missing_vms=1") {
				t.Fatalf("incomplete report falsely reported missing expected VM:\n%s", out)
			}
			if strings.Contains(out, "\x1b") || strings.Contains(out, "\u202e") {
				t.Fatalf("reason was not sanitized:\n%s", out)
			}

			// When a complete empty inventory arrives later, real missing_vms=1 is logged.
			logs.mu.Lock()
			logs.b.Reset()
			logs.mu.Unlock()
			rs.observeSync("agt-k", rs.known["agt-k"], "current", "1", api.SyncRequest{
				Session: "new", Seq: 1,
				Facts:     api.Facts{Hostname: "host-k", Backends: []api.BackendFacts{{Name: "qemu"}}},
				State:     api.AgentState{Accepting: true},
				Instances: []api.InstanceStatus{},
			})
			after := logs.String()
			if !strings.Contains(after, "missing_vms=1") || !strings.Contains(after, "ins-live-1") {
				t.Fatalf("expected complete empty report to log missing_vms=1, got:\n%s", after)
			}
		})
	}

	t.Run("unknown agent incomplete inventory", func(t *testing.T) {
		var logs syncBuffer
		rs := newState(&logs)
		rs.observeSync("agt-unk", nil, "unknown_agent", "1", api.SyncRequest{
			Session: "probe", Seq: 1,
			Facts:               api.Facts{Hostname: "host-u"},
			State:               api.AgentState{Accepting: false, Reason: "it cannot run VMs: KVM off"},
			InventoryIncomplete: true,
		})
		out := logs.String()
		if !strings.Contains(out, "inventory_incomplete=true") || !strings.Contains(out, "without granting access") {
			t.Fatalf("expected unknown agent incomplete inventory warning, got:\n%s", out)
		}
	})
}
