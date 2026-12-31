package api

import "testing"

func TestSyncRequestIncompleteInventory(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  SyncRequest
		want bool
	}{
		{
			name: "explicit flag empty instances",
			req:  SyncRequest{InventoryIncomplete: true},
			want: true,
		},
		{
			name: "explicit flag with backends and instances",
			req: SyncRequest{
				InventoryIncomplete: true,
				Revision:            "rev-1",
				Facts:               Facts{Backends: []BackendFacts{{Name: "qemu"}}},
				State:               AgentState{Accepting: true},
				Instances:           []InstanceStatus{{ID: "ins-1", Phase: PhaseRunning}},
			},
			want: true,
		},
		{
			name: "old agent pre-adoption probe failure shape",
			req: SyncRequest{
				Session:   "probe",
				Seq:       1,
				Facts:     Facts{Hostname: "m"},
				State:     AgentState{Accepting: false, Reason: "it cannot run VMs: temporary probe error"},
				Instances: []InstanceStatus{},
			},
			want: true,
		},
		{
			name: "old agent probe timeout shape",
			req: SyncRequest{
				Session: "probe",
				Seq:     1,
				Facts:   Facts{Hostname: "m"},
				State:   AgentState{Accepting: false, Reason: "it cannot run VMs: its hypervisor does not answer"},
			},
			want: true,
		},
		{
			name: "true empty loss with working backend",
			req: SyncRequest{
				Session:   "new",
				Seq:       1,
				Facts:     Facts{Backends: []BackendFacts{{Name: "qemu"}}},
				State:     AgentState{Accepting: true},
				Instances: []InstanceStatus{},
			},
			want: false,
		},
		{
			name: "true empty loss non-accepting with working backend",
			req: SyncRequest{
				Session:   "new",
				Seq:       1,
				Facts:     Facts{Backends: []BackendFacts{{Name: "qemu"}}},
				State:     AgentState{Accepting: false, Reason: "it cannot run VMs: temporary probe error"},
				Instances: []InstanceStatus{},
			},
			want: false,
		},
		{
			name: "true empty loss with non-empty revision",
			req: SyncRequest{
				Session:   "new",
				Seq:       2,
				Revision:  "rev-1",
				State:     AgentState{Accepting: false, Reason: "it cannot run VMs: temporary probe error"},
				Instances: []InstanceStatus{},
			},
			want: false,
		},
		{
			name: "true empty loss non-probe reason",
			req: SyncRequest{
				Session:   "new",
				Seq:       1,
				State:     AgentState{Accepting: false, Reason: "its disk is almost full, 10GiB are left"},
				Instances: []InstanceStatus{},
			},
			want: false,
		},
		{
			name: "true empty loss accepting without backends",
			req: SyncRequest{
				Session:   "new",
				Seq:       1,
				State:     AgentState{Accepting: true, Reason: "it cannot run VMs: stale"},
				Instances: []InstanceStatus{},
			},
			want: false,
		},
		{
			name: "non-empty instances without explicit flag",
			req: SyncRequest{
				Session:   "new",
				Seq:       1,
				State:     AgentState{Accepting: false, Reason: "it cannot run VMs: temporary probe error"},
				Instances: []InstanceStatus{{ID: "ins-1", Phase: PhaseRunning}},
			},
			want: false,
		},
		{
			name: "zero request",
			req:  SyncRequest{Session: "s", Seq: 1},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.req.IncompleteInventory(); got != tc.want {
				t.Errorf("IncompleteInventory() = %v, want %v", got, tc.want)
			}
		})
	}
}
