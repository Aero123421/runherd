package fleet

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

func TestIncompleteInventoryPreservesAssignments(t *testing.T) {
	for _, kind := range []string{"normal", "probe_failed_old_shape", "probe_failed_explicit", "delayed_old_session", "delayed_old_session_higher_seq"} {
		t.Run(kind, func(t *testing.T) {
			p := newPool(t, Config{})
			p.add("m", 8, 16)
			p.rawSync("m", "old", 1, "")
			id := p.launch("small", "ss")
			p.rawSync("m", "old", 2, "", api.InstanceStatus{ID: id, Phase: api.PhaseReady})
			p.assign(id)
			if err := p.Started(t.Context(), id, "job-1"); err != nil {
				t.Fatal(err)
			}
			running := api.InstanceStatus{ID: id, Phase: api.PhaseRunning, Job: &api.JobReport{StartedAt: p.now()}}
			p.rawSync("m", "old", 3, "", running)
			prior, ok := p.Instance(id)
			if !ok || prior.State != api.InstanceRunning {
				t.Fatal("no running job")
			}
			switch kind {
			case "probe_failed_old_shape":
				state := *p.state["m"]
				state.Accepting = false
				state.Reason = "it cannot run VMs: temporary probe error"
				if _, err := p.Sync(t.Context(), "m", api.SyncRequest{
					Session: "probe", Seq: 1, Facts: api.Facts{Hostname: "m"}, State: state, Instances: []api.InstanceStatus{},
				}); err != nil {
					t.Fatal(err)
				}
			case "probe_failed_explicit":
				state := *p.state["m"]
				state.Accepting = false
				state.Reason = "hypervisor starting"
				if _, err := p.Sync(t.Context(), "m", api.SyncRequest{
					Session: "probe", Seq: 1, Facts: api.Facts{Hostname: "m"}, State: state,
					Instances: []api.InstanceStatus{}, InventoryIncomplete: true,
				}); err != nil {
					t.Fatal(err)
				}
			case "delayed_old_session":
				p.rawSync("m", "new", 1, "", running)
				if _, err := p.Sync(t.Context(), "m", api.SyncRequest{
					Session: "old", Seq: 1,
					Facts: api.Facts{Backends: []api.BackendFacts{{Name: "x"}}},
					State: *p.state["m"], Instances: []api.InstanceStatus{},
				}); !errors.Is(err, ErrStale) {
					t.Fatalf("expected ErrStale for delayed old session, got %v", err)
				}
			case "delayed_old_session_higher_seq":
				p.rawSync("m", "new", 1, "", running)
				if _, err := p.Sync(t.Context(), "m", api.SyncRequest{
					Session: "old", Seq: 99,
					Facts: api.Facts{Backends: []api.BackendFacts{{Name: "x"}}},
					State: *p.state["m"], Instances: []api.InstanceStatus{},
				}); !errors.Is(err, ErrStale) {
					t.Fatalf("expected ErrStale for superseded session with higher seq, got %v", err)
				}
			}
			next := p.rawSync("m", "new", 2, "", running)
			cur, ok := p.Instance(id)
			if !ok || cur.State != api.InstanceRunning || len(next.Instances) != 1 || next.Instances[0].ID != id {
				t.Fatalf("running instance missing from desired state: before=%s after=%s ok=%v silent=%v desired=%d reason=%q",
					prior.State, cur.State, ok, cur.Silent, len(next.Instances), cur.Reason)
			}
		})
	}
}

func TestIncompleteInventoryKeepsTrueEmptyLoss(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 16)
	p.rawSync("m", "ses-1", 1, "")
	id := p.launch("small", "ss")
	p.rawSync("m", "ses-1", 2, "", api.InstanceStatus{ID: id, Phase: api.PhaseReady})
	p.assign(id)
	if err := p.Started(t.Context(), id, "job-1"); err != nil {
		t.Fatal(err)
	}
	running := api.InstanceStatus{ID: id, Phase: api.PhaseRunning, Job: &api.JobReport{StartedAt: p.now()}}
	p.rawSync("m", "ses-1", 3, "", running)

	// Incomplete report does not delete the running VM.
	state := *p.state["m"]
	state.Accepting = false
	state.Reason = "it cannot run VMs: temporary probe error"
	if _, err := p.Sync(t.Context(), "m", api.SyncRequest{
		Session: "ses-2", Seq: 1, Facts: api.Facts{Hostname: "m"}, State: state,
		Instances: []api.InstanceStatus{}, InventoryIncomplete: true,
	}); err != nil {
		t.Fatal(err)
	}
	if cur, ok := p.Instance(id); !ok || cur.State != api.InstanceRunning {
		t.Fatalf("incomplete report disturbed running VM: %+v (ok=%v)", cur, ok)
	}

	// Subsequent complete empty report with working backend marks it lost.
	resp := p.rawSync("m", "ses-3", 1, "")
	if len(resp.Instances) != 0 {
		t.Fatalf("expected lost VM removed from desired state, got %+v", resp.Instances)
	}
	if cur, ok := p.Instance(id); !ok || cur.State != api.InstanceEnding {
		t.Fatalf("true empty loss state = %+v (ok=%v), want ending", cur, ok)
	}
}

func TestSupersededSessionsBounded(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 16)
	for i := range maxOldSessions + 20 {
		p.rawSync("m", fmt.Sprintf("ses-%d", i), 1, "")
	}
	a := p.agents["m"]
	if len(a.oldSessions) != maxOldSessions || len(a.oldOrder) != maxOldSessions {
		t.Fatalf("old session tracking grew beyond bound: map=%d order=%d want=%d",
			len(a.oldSessions), len(a.oldOrder), maxOldSessions)
	}
	if _, emptyRecorded := a.oldSessions[""]; emptyRecorded {
		t.Fatal("empty initial session must not be recorded as superseded")
	}

	// Most recently superseded session is rejected even with higher seq.
	recent := fmt.Sprintf("ses-%d", maxOldSessions+18)
	if _, err := p.Sync(t.Context(), "m", api.SyncRequest{
		Session: recent, Seq: 50,
		Facts: api.Facts{Backends: []api.BackendFacts{{Name: "x"}}},
		State: *p.state["m"],
	}); !errors.Is(err, ErrStale) {
		t.Fatalf("expected ErrStale for recently superseded session %q, got %v", recent, err)
	}

	// Evicted oldest session is no longer retained.
	if _, stillTracked := a.oldSessions["ses-0"]; stillTracked {
		t.Fatal("expected oldest session ses-0 to be evicted")
	}
}

func TestPreFirstSyncOnlineAndWarmRetention(t *testing.T) {
	p := newPool(t, Config{Warm: map[string]config.Warm{"small": {Count: 1}}})
	p.add("m", 8, 16)
	p.rawSync("m", "ses-1", 1, "")
	if err := p.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	warmID := p.warmOnes()[0].ID
	p.rawSync("m", "ses-1", 2, "", api.InstanceStatus{ID: warmID, Phase: api.PhaseReady})

	// Persist stale Accepting=false before server restart.
	p.state["m"].Accepting = false
	p.state["m"].Reason = "busy before restart"
	p.clock = p.clock.Add(lastSeenEvery + time.Second)
	p.rawSync("m", "ses-1", 3, "", api.InstanceStatus{ID: warmID, Phase: api.PhaseReady})

	cfg := Config{Sizes: p.cfg.Sizes, Warm: p.cfg.Warm}
	p.restart(cfg)

	// Before first sync in the new server process: Online must be false and Tick
	// must not retire the healthy warm VM based on stale DB Accepting=false.
	if ms := p.Machines(); len(ms) != 1 || ms[0].Online {
		t.Fatalf("restored unsynced machine Online = %+v, want false", ms)
	}
	if err := p.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if w, ok := p.Instance(warmID); !ok || w.State != api.InstanceReady {
		t.Fatalf("warm VM retired before first sync: %+v (ok=%v)", w, ok)
	}

	// An incomplete probe-failure report makes Online=true so operators see the
	// reason, but must not retire the warm VM or delete it.
	if _, err := p.Sync(t.Context(), "m", api.SyncRequest{
		Session: "probe", Seq: 1,
		Facts:               api.Facts{Hostname: "m"},
		State:               api.AgentState{Accepting: false, Reason: "it cannot run VMs: temporary probe error"},
		Instances:           []api.InstanceStatus{},
		InventoryIncomplete: true,
	}); err != nil {
		t.Fatal(err)
	}
	if ms := p.Machines(); len(ms) != 1 || !ms[0].Online || ms[0].State.Reason != "it cannot run VMs: temporary probe error" {
		t.Fatalf("after incomplete report, Machines = %+v, want Online=true with probe reason", ms)
	}
	if err := p.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if w, ok := p.Instance(warmID); !ok || w.State != api.InstanceReady {
		t.Fatalf("warm VM retired during incomplete probe report: %+v (ok=%v)", w, ok)
	}

	// Once a complete report confirms Accepting=false, Tick ends the warm VM.
	p.rawSync("m", "ses-2", 1, "", api.InstanceStatus{ID: warmID, Phase: api.PhaseReady})
	if err := p.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if w, ok := p.Instance(warmID); !ok || w.State != api.InstanceEnding {
		t.Fatalf("warm VM after complete Accepting=false sync = %+v (ok=%v), want ending", w, ok)
	}
}

func TestInventoryGenerationAcrossTakeover(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 16)
	send := func(gen uint64, session string, seq uint64, incomplete bool, want error) {
		t.Helper()
		_, err := p.Sync(t.Context(), "m", api.SyncRequest{Session: session, Generation: gen, Seq: seq, State: *p.state["m"], InventoryIncomplete: incomplete})
		if !errors.Is(err, want) {
			t.Fatalf("generation %d session %q seq %d incomplete %v: %v, want %v", gen, session, seq, incomplete, err, want)
		}
	}
	send(1, "first", 20, false, nil)
	send(2, "second", 2, false, nil)
	// A probe overtaken by adoption, even when first seen after a takeover.
	for range 2 {
		send(2, "second", 1, true, ErrStale)
		send(1, "unseen", 90, false, ErrStale)
		send(0, "legacy", 90, false, ErrStale)
		send(2, "other", 100, false, ErrStale)
		p.restart(p.cfg)
	}
	send(2, "second", 3, false, nil)
	send(3, "next", 1, true, nil)
	if p.Machines()[0].State.Accepting {
		t.Fatal("an incomplete inventory accepted work")
	}
	send(3, "next", 2, false, nil)
	p.restart(p.cfg)
	send(3, "next", 1, true, ErrStale)
	send(3, "next", 3, false, nil)
}

func TestDelayedLegacyProbeDoesNotFenceLiveAgent(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 16)
	p.rawSync("m", "live", 1, "")
	_, err := p.Sync(t.Context(), "m", api.SyncRequest{Session: "probe", Seq: 1, InventoryIncomplete: true})
	if err != nil {
		t.Fatal(err)
	}
	p.rawSync("m", "live", 2, "")
}

func TestProbeDoesNotStartBootTimeout(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 16)
	p.rawSync("m", "live", 1, "")
	vm := p.launch("small", "set")
	p.restart(p.cfg)
	p.clock = p.clock.Add(p.cfg.Jobs.BootTimeout.D() + time.Minute)
	_, err := p.Sync(t.Context(), "m", api.SyncRequest{Session: "restarting", Generation: 1, Seq: 1, InventoryIncomplete: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if i, ok := p.Instance(vm); !ok || i.State != api.InstanceBooting {
		t.Fatalf("booting VM lost after probe: %+v", i)
	}
}
