package fleet

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func TestUncertainCommitFailsClosed(t *testing.T) {
	p := newPool(t, Config{Warm: map[string]config.Warm{"small": {Count: 1}}})
	p.add("m", 8, 16)
	p.step(0)
	p.step(time.Second)
	ws := p.warmOnes()
	if len(ws) != 1 || ws[0].State != api.InstanceReady {
		t.Fatalf("expected one ready warm VM, got %+v", ws)
	}
	warmID := ws[0].ID

	_, waiting, err := p.desired("m")
	if err != nil {
		t.Fatal(err)
	}
	orig := errors.Join(store.ErrCommitUncertain, io.ErrUnexpectedEOF)
	if err := p.noteWriteError(orig); !errors.Is(err, store.ErrCommitUncertain) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("noteWriteError = %v, want wrapped original error", err)
	}
	select {
	case <-waiting:
	default:
		t.Fatal("uncertain write did not wake pending polls")
	}
	if _, _, err := p.desired("m"); !errors.Is(err, store.ErrCommitUncertain) {
		t.Fatalf("pending poll got %v", err)
	}
	for _, end := range []func(context.Context, string, string, func(*store.Instance) bool) error{p.EndIf, p.EndIfPaused} {
		if err := end(t.Context(), warmID, "end", nil); !errors.Is(err, store.ErrCommitUncertain) {
			t.Fatalf("conditional end after uncertain commit = %v", err)
		}
	}
	if _, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitLab, Group: "B", Size: "small"}); !errors.Is(err, store.ErrCommitUncertain) {
		t.Fatalf("Launch after uncertain commit = %v, want ErrCommitUncertain", err)
	}
	if err := p.Tick(t.Context()); !errors.Is(err, store.ErrCommitUncertain) {
		t.Fatalf("Tick after uncertain commit = %v, want ErrCommitUncertain", err)
	}
	if err := p.Pause(t.Context(), &api.Pause{By: "test", At: p.now()}); !errors.Is(err, store.ErrCommitUncertain) {
		t.Fatalf("Pause after uncertain commit = %v, want ErrCommitUncertain", err)
	}
	if err := p.Assign(t.Context(), warmID, api.Assignment{}); !errors.Is(err, store.ErrCommitUncertain) {
		t.Fatalf("Assign after uncertain commit = %v, want ErrCommitUncertain", err)
	}
	if err := p.Started(t.Context(), warmID, "job-1"); !errors.Is(err, store.ErrCommitUncertain) {
		t.Fatalf("Started after uncertain commit = %v, want ErrCommitUncertain", err)
	}
	if err := p.End(t.Context(), warmID, "end"); !errors.Is(err, store.ErrCommitUncertain) {
		t.Fatalf("End after uncertain commit = %v, want ErrCommitUncertain", err)
	}
	if err := p.GiveUp(t.Context(), warmID); !errors.Is(err, store.ErrCommitUncertain) {
		t.Fatalf("GiveUp after uncertain commit = %v, want ErrCommitUncertain", err)
	}
	if err := p.Update(t.Context(), warmID, func(*store.Instance) {}); !errors.Is(err, store.ErrCommitUncertain) {
		t.Fatalf("Update after uncertain commit = %v, want ErrCommitUncertain", err)
	}
	if err := p.Finished(t.Context(), warmID); !errors.Is(err, store.ErrCommitUncertain) {
		t.Fatalf("Finished after uncertain commit = %v, want ErrCommitUncertain", err)
	}
	if _, err := p.UpdateAgent(t.Context(), "m", func(*store.Agent) error { return nil }); !errors.Is(err, store.ErrCommitUncertain) {
		t.Fatalf("UpdateAgent after uncertain commit = %v, want ErrCommitUncertain", err)
	}
	if err := p.AddAgent(t.Context(), &store.Agent{ID: "m2", Name: "m2"}); !errors.Is(err, store.ErrCommitUncertain) {
		t.Fatalf("AddAgent after uncertain commit = %v, want ErrCommitUncertain", err)
	}
	if _, _, err := p.EnrollAgent(t.Context(), "jt", func(*store.JoinToken) error { return nil }, &store.Agent{ID: "m3", Name: "m3"}, func(*store.JoinToken, *store.Agent) (*api.AuditEvent, error) {
		return &api.AuditEvent{Actor: "test", Action: "machine.join"}, nil
	}); !errors.Is(err, store.ErrCommitUncertain) {
		t.Fatalf("EnrollAgent after uncertain commit = %v, want ErrCommitUncertain", err)
	}
	if err := p.RemoveAgent(t.Context(), "m"); !errors.Is(err, store.ErrCommitUncertain) {
		t.Fatalf("RemoveAgent after uncertain commit = %v, want ErrCommitUncertain", err)
	}
	if _, err := p.Sync(t.Context(), "m", api.SyncRequest{Generation: 1, Session: "live", Seq: 1, State: *p.state["m"]}); !errors.Is(err, store.ErrCommitUncertain) {
		t.Fatalf("Sync after uncertain commit = %v, want ErrCommitUncertain", err)
	}
	if w, ok := p.Instance(warmID); !ok || w.Purpose != api.PurposeWarm || w.State != api.InstanceReady {
		t.Fatalf("warm VM mutated while fenced: %+v ok=%v", w, ok)
	}
	if p.Paused() != nil {
		t.Fatalf("Paused mutated while fenced: %+v", p.Paused())
	}
}

func TestUncertainCommitPreservesCanceledOriginalError(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 16)
	orig := errors.Join(store.ErrCommitUncertain, context.Canceled)
	got := p.noteWriteError(orig)
	if !errors.Is(got, store.ErrCommitUncertain) || !errors.Is(got, context.Canceled) {
		t.Fatalf("noteWriteError = %v, want ErrCommitUncertain and context.Canceled", got)
	}
	// Subsequent calls fail closed without leaking the first caller's context.Canceled.
	_, next := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "A"})
	if !errors.Is(next, store.ErrCommitUncertain) {
		t.Fatalf("subsequent Launch = %v, want ErrCommitUncertain", next)
	}
	if errors.Is(next, context.Canceled) {
		t.Fatalf("subsequent Launch leaked first caller's context.Canceled: %v", next)
	}
}

func TestSyncSeqPersistedBeforeInstanceObservation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		running bool
	}{
		{"observed_ready_at_three", false},
		{"running_with_job_at_four", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPool(t, Config{})
			ctx := t.Context()
			p.add("m", 8, 16)
			req := api.SyncRequest{
				Generation: 1, Session: "live", Seq: 1,
				State: *p.state["m"],
				Facts: api.Facts{Backends: []api.BackendFacts{{Name: "x", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}}},
			}
			if _, err := p.Sync(ctx, "m", req); err != nil {
				t.Fatal(err)
			}
			late := req
			late.Seq = 2
			late.Instances = []api.InstanceStatus{}

			id := p.launch("small", "ss")
			req.Seq = 3
			req.Instances = []api.InstanceStatus{{ID: id, Phase: api.PhaseReady}}
			if _, err := p.Sync(ctx, "m", req); err != nil {
				t.Fatal(err)
			}
			wantSeq := uint64(3)
			wantState := api.InstanceReady
			if tc.running {
				p.assign(id)
				if err := p.Started(ctx, id, "job-1"); err != nil {
					t.Fatal(err)
				}
				req.Seq = 4
				req.Instances = []api.InstanceStatus{{ID: id, Phase: api.PhaseRunning, Job: &api.JobReport{StartedAt: p.now()}}}
				if _, err := p.Sync(ctx, "m", req); err != nil {
					t.Fatal(err)
				}
				wantSeq = 4
				wantState = api.InstanceRunning
			}
			agent, err := p.db.Agent(ctx, "m")
			if err != nil {
				t.Fatal(err)
			}
			if agent.SyncSeq != wantSeq {
				t.Fatalf("DB SyncSeq = %d, want %d", agent.SyncSeq, wantSeq)
			}

			// Restart within lastSeenEvery and replay the delayed empty Seq=2 report.
			p.restart(p.cfg)
			if _, err := p.Sync(ctx, "m", late); !errors.Is(err, ErrStale) {
				t.Fatalf("delayed seq=2 err = %v, want ErrStale", err)
			}
			row, err := p.db.Instance(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if row.State != wantState {
				t.Fatalf("VM state after delayed seq=2 = %s, want %s", row.State, wantState)
			}

			// A newer legitimate empty report is still accepted.
			fresh := req
			fresh.Seq = wantSeq + 1
			fresh.Instances = []api.InstanceStatus{}
			if _, err := p.Sync(ctx, "m", fresh); err != nil {
				t.Fatalf("fresh empty seq=%d rejected: %v", fresh.Seq, err)
			}
			row, err = p.db.Instance(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if row.State != api.InstanceEnding {
				t.Fatalf("VM state after fresh empty report = %s, want ending", row.State)
			}
		})
	}
}

func TestSyncSeqIdlePollSkipsDBWrite(t *testing.T) {
	p := newPool(t, Config{})
	ctx := t.Context()
	p.add("m", 8, 16)
	req := api.SyncRequest{
		Generation: 1, Session: "live", Seq: 1,
		State: *p.state["m"],
		Facts: api.Facts{Backends: []api.BackendFacts{{Name: "x", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}}},
	}
	if _, err := p.Sync(ctx, "m", req); err != nil {
		t.Fatal(err)
	}
	req.Seq = 2
	if _, err := p.Sync(ctx, "m", req); err != nil {
		t.Fatal(err)
	}
	agent, err := p.db.Agent(ctx, "m")
	if err != nil {
		t.Fatal(err)
	}
	if agent.SyncSeq != 1 {
		t.Fatalf("idle poll within lastSeenEvery wrote DB SyncSeq=%d, want 1", agent.SyncSeq)
	}
}

func TestSyncSeqPersistedBeforeMissingLoss(t *testing.T) {
	p := newPool(t, Config{})
	ctx := t.Context()
	p.add("m", 8, 16)
	req := api.SyncRequest{
		Generation: 1, Session: "live", Seq: 1,
		State: *p.state["m"],
		Facts: api.Facts{Backends: []api.BackendFacts{{Name: "x", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}}},
	}
	if _, err := p.Sync(ctx, "m", req); err != nil {
		t.Fatal(err)
	}
	id := p.launch("small", "ss")
	cur, _, err := p.desired("m")
	if err != nil {
		t.Fatal(err)
	}
	req.Seq = 3
	req.Revision = cur.Revision
	req.Instances = []api.InstanceStatus{}
	if _, err := p.Sync(ctx, "m", req); err != nil {
		t.Fatal(err)
	}
	agent, err := p.db.Agent(ctx, "m")
	if err != nil {
		t.Fatal(err)
	}
	if agent.SyncSeq != 3 {
		t.Fatalf("DB SyncSeq after missing-loss = %d, want 3", agent.SyncSeq)
	}
	if row, err := p.db.Instance(ctx, id); err != nil || row.State != api.InstanceEnding {
		t.Fatalf("VM state = %+v err=%v, want ending", row, err)
	}
}

func TestUpdateAgentReturnsIndependentCopy(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 16)
	p.step(0)
	row, err := p.UpdateAgent(t.Context(), "m", func(a *store.Agent) error {
		a.CertSerial = "2"
		a.PrevSerial = ""
		a.Labels = map[string]string{"pool": "a"}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if row == p.agents["m"].row {
		t.Fatal("UpdateAgent returned pointer aliasing live agent row")
	}
	before := row.State.Accepting
	row.Labels["pool"] = "mutated"
	if got := p.Agent("m").Labels["pool"]; got != "a" {
		t.Fatalf("mutating returned Labels mutated live agent: %q", got)
	}
	p.state["m"].Accepting = false
	out := make(chan store.Agent, 1)
	go func() { out <- *row }()
	p.sync("m")
	cp := <-out
	if cp.State.Accepting != before {
		t.Fatalf("returned agent State.Accepting changed after Sync: got %v, want %v", cp.State.Accepting, before)
	}
}

func TestDelayedLegacyProbeKeepsLiveState(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 16)
	p.rawSync("m", "live", 1, "")
	origFacts := p.agents["m"].row.Facts
	if _, err := p.Sync(t.Context(), "m", api.SyncRequest{
		Session: "probe", Seq: 1,
		Facts:               api.Facts{Hostname: "stale-probe"},
		State:               api.AgentState{Accepting: false, Reason: "stale probe"},
		InventoryIncomplete: true,
	}); err != nil {
		t.Fatal(err)
	}
	a := p.agents["m"]
	if a.incomplete {
		t.Fatal("delayed legacy probe flipped live agent incomplete=true")
	}
	if !a.row.State.Accepting || a.row.State.Reason != "" {
		t.Fatalf("delayed legacy probe overwrote live state: %+v", a.row.State)
	}
	if a.row.Facts.Hostname != origFacts.Hostname || len(a.row.Facts.Backends) != len(origFacts.Backends) {
		t.Fatalf("delayed legacy probe overwrote live facts: %+v", a.row.Facts)
	}
	p.rawSync("m", "live", 2, "")
}

func TestFollowFailureRestoresAgentState(t *testing.T) {
	t.Run("unsaved_agent_restores_all_fields", func(t *testing.T) {
		p := newPool(t, Config{})
		p.add("m", 8, 16)
		p.rawSync("m", "live", 1, "")
		id := p.launch("small", "ss")
		a := p.agents["m"]
		prevSeen, prevHeard, prevIncomplete := a.seen, a.heard, a.incomplete
		prevFacts, prevState := a.row.Facts, a.row.State

		p.clock = p.clock.Add(5 * time.Second)
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		newState := *p.state["m"]
		newState.Reason = "should roll back"
		_, err := p.Sync(canceled, "m", api.SyncRequest{
			Session: "live", Seq: 2,
			Facts:     api.Facts{Hostname: "changed", Backends: []api.BackendFacts{{Name: "x"}}},
			State:     newState,
			Instances: []api.InstanceStatus{{ID: id, Phase: api.PhaseReady}},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if a.seen != prevSeen || a.heard != prevHeard || a.incomplete != prevIncomplete {
			t.Fatalf("agent metadata not restored: seen=%v/%v heard=%v/%v incomplete=%v/%v",
				a.seen, prevSeen, a.heard, prevHeard, a.incomplete, prevIncomplete)
		}
		if a.row.Facts.Hostname != prevFacts.Hostname || a.row.State.Reason != prevState.Reason {
			t.Fatalf("agent row not restored: facts=%+v state=%+v", a.row.Facts, a.row.State)
		}
		if a.seq != 1 {
			t.Fatalf("agent seq advanced on failed follow: got %d, want 1", a.seq)
		}
	})

	t.Run("saved_checkpoint_keeps_incomplete_on_follow_error", func(t *testing.T) {
		p := newPool(t, Config{})
		p.add("m", 8, 16)
		p.rawSync("m", "live", 1, "")
		id := p.launch("small", "ss")
		// Put agent into incomplete=true with Generation=1.
		if _, err := p.Sync(t.Context(), "m", api.SyncRequest{
			Generation: 1, Session: "g", Seq: 1,
			State: *p.state["m"], InventoryIncomplete: true,
		}); err != nil {
			t.Fatal(err)
		}
		if !p.agents["m"].incomplete {
			t.Fatal("precondition: expected incomplete=true")
		}
		// An out-of-range timestamp cannot be encoded by PutInstance.
		a := p.agents["m"]
		a.heard = false
		req := api.SyncRequest{
			Generation: 1, Session: "g", Seq: 2, State: *p.state["m"],
			Instances: []api.InstanceStatus{{ID: id, Phase: api.PhaseRunning,
				Job: &api.JobReport{StartedAt: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}}},
		}
		if _, err := p.Sync(t.Context(), "m", req); err == nil {
			t.Fatal("expected instance save to fail")
		}
		if !a.incomplete || a.heard || a.free(p.now()) || a.row.SyncSeq != 2 {
			t.Fatalf("improper rollback after checkpoint: incomplete=%t heard=%t seq=%d", a.incomplete, a.heard, a.row.SyncSeq)
		}
		req.Seq++
		req.Instances[0].Job.StartedAt = p.now()
		if _, err := p.Sync(t.Context(), "m", req); err != nil || !a.free(p.now()) {
			t.Fatalf("next inventory did not recover the agent: %v", err)
		}
	})
}

func TestFloorDoesNotOverReclaimWarmVMs(t *testing.T) {
	sizes := map[string]config.Size{
		"small":  {OS: api.Linux, Arch: api.X64, CPU: 2, Memory: 4 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		"medium": {OS: api.Linux, Arch: api.X64, CPU: 4, Memory: 8 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
		"large":  {OS: api.Linux, Arch: api.X64, CPU: 4, Memory: 8 * config.GiB, Disk: 10 * config.GiB, Image: "linux"},
	}

	t.Run("different_size_gitlab_in_floor_pass", func(t *testing.T) {
		p := newPool(t, Config{
			Sizes:  sizes,
			MinVMs: 1,
			Warm:   map[string]config.Warm{"small": {Count: 2}},
		})
		p.add("m1", 4, 16)
		p.add("m2", 4, 16)
		p.step(0)
		p.step(time.Second)
		readyWarmIDs(t, p, 2)

		pausePool(t, p, "maint")
		gl1 := launchInst(t, p, Launch{Purpose: api.PurposeGitLab, Size: "large", Group: "g1"}).ID
		gh1 := launchInst(t, p, gh("b", "b1")).ID
		gl2 := launchInst(t, p, Launch{Purpose: api.PurposeGitLab, Size: "medium", Group: "g2"}).ID
		pausePool(t, p, "")
		if err := p.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}

		// gh1 must still claim the second warm VM instead of gl2 reclaiming it in pass 0.
		got, ok := p.Instance(gh1)
		if ok && got.State == api.InstancePending {
			t.Fatalf("gh1 did not claim preserved warm VM: %+v", got)
		}
		if got, _ := p.Instance(gl1); got.State != api.InstancePending {
			t.Fatalf("expected gl1 waiting for reclaimed slot, got %+v", got)
		}
		if got, _ := p.Instance(gl2); got.State != api.InstancePending {
			t.Fatalf("expected gl2 still pending, got %+v", got)
		}
		var endingWarm int
		for _, i := range p.Instances(func(i *store.Instance) bool { return i.Purpose == api.PurposeWarm && i.State == api.InstanceEnding }) {
			_ = i
			endingWarm++
		}
		if endingWarm != 1 {
			t.Fatalf("ending warm VMs = %d, want 1", endingWarm)
		}
	})

	t.Run("aged_same_size_floor_does_not_wantHold_in_floor_pass", func(t *testing.T) {
		// MinJobs=2 with one running job on scale set a2 gives a2 turn 1 and a1
		// turn 0, so young a1 runs first in pass 0 (reaching floorHeld=2) and
		// aged a2 runs second in pass 0 hitting the alike nowhere entry.
		p := newPool(t, Config{
			Sizes:   sizes,
			MinJobs: map[string]int{"a": 2},
			Warm:    map[string]config.Warm{"small": {Count: 2}},
		})
		p.add("m0", 4, 16)
		p.add("m1", 4, 16)
		p.add("m2", 4, 16)
		p.step(0)
		p.step(time.Second)

		run := launchInst(t, p, Launch{Purpose: api.PurposeGitHub, Size: "large", App: "a", ScaleSetID: "a2"}).ID
		p.step(time.Second)
		runOn := p.on(run)
		if runOn == "" {
			t.Fatal("expected running job for a2")
		}
		readyWarmIDs(t, p, 2)

		pausePool(t, p, "maint")
		// Aged a2 waits first (turn 1 because a2 already has run).
		a2Wait := launchInst(t, p, Launch{Purpose: api.PurposeGitHub, Size: "large", App: "a", ScaleSetID: "a2"}).ID
		p.clock = p.clock.Add(holdAfter + 10*time.Second)
		for _, m := range []string{"m0", "m1", "m2"} {
			p.sync(m)
		}
		// Young a1 waits second (turn 0 because a1 has no placed job).
		a1Wait := launchInst(t, p, Launch{Purpose: api.PurposeGitHub, Size: "large", App: "a", ScaleSetID: "a1"}).ID
		ghOther := launchInst(t, p, gh("b", "b1")).ID
		pausePool(t, p, "")

		if err := p.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		var endingWarm int
		for _, i := range p.Instances(func(i *store.Instance) bool { return i.Purpose == api.PurposeWarm && i.State == api.InstanceEnding }) {
			_ = i
			endingWarm++
		}
		if endingWarm != 1 {
			t.Fatalf("ending warm VMs = %d, want 1 (a1=%v a2=%v)", endingWarm, a1Wait, a2Wait)
		}
		if got, ok := p.Instance(ghOther); ok && got.State == api.InstancePending {
			t.Fatalf("ghOther did not claim preserved warm VM: %+v", got)
		}
	})
}

func TestRestoredWarmWithAnAssignmentIsNotIdle(t *testing.T) {
	p := newPool(t, Config{Warm: map[string]config.Warm{"small": {Count: 1}}})
	p.add("m", 2, 4)
	p.step(0)
	p.step(time.Second)
	id := readyWarmIDs(t, p, 1)[0]
	p.says(id, func(s *api.InstanceStatus) { s.AssignmentReceived = true })
	p.sync("m")
	p.is(id, api.InstanceAssigned)
	p.restart(p.cfg)
	p.sync("m")
	if got := p.launch("small", "other"); got == id {
		t.Fatal("reused the VM with the previous assignment")
	}
	if err := p.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.is(id, api.InstanceAssigned)
	if _, exists := p.vms["m"][id]; !exists {
		t.Fatal("lost the guest during recovery")
	}
}

func TestAssignmentReplayKeepsID(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 4, 8)
	p.step(0)
	id := p.launch("small", "repo")
	p.step(0)
	p.assign(id)
	assignmentID := func() string {
		resp, _, err := p.desired("m")
		if err != nil || len(resp.Instances) != 1 || resp.Instances[0].Assignment == nil {
			t.Fatalf("missing assignment: %v", err)
		}
		return resp.Instances[0].Assignment.ID
	}
	before := assignmentID()
	p.restart(p.cfg)
	if before == "" || before != assignmentID() {
		t.Fatal("assignment changed on restart")
	}
}

func TestLegacyProbesCannotKeepDeadSessionOnline(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 16)
	p.rawSync("m", "live", 1, "")
	req := api.SyncRequest{Session: "probe", InventoryIncomplete: true, State: api.AgentState{Reason: "backend unavailable"}}
	for d := time.Duration(0); d <= offlineAfter; d += time.Second * 10 {
		p.clock = p.clock.Add(10 * time.Second)
		req.Seq++
		if _, err := p.Sync(t.Context(), "m", req); err != nil {
			t.Fatal(err)
		}
	}
	a := p.agents["m"]
	if !a.incomplete || a.free(p.now()) || a.row.State.Reason != req.State.Reason || a.polls != 0 {
		t.Fatalf("failed new probe did not take effect: %+v", a)
	}
}

func TestRestoredRunnerCannotBeReassigned(t *testing.T) {
	for _, purpose := range []api.Purpose{api.PurposeGitHub, api.PurposeGitLab} {
		t.Run(string(purpose), func(t *testing.T) {
			p := newPool(t, Config{})
			p.add("m", 8, 16)
			p.step(0)
			i, err := p.Launch(t.Context(), Launch{Purpose: purpose, Size: "small", Group: "g", ScaleSetID: "ss"})
			if err != nil {
				t.Fatal(err)
			}
			p.step(0)
			p.restart(p.cfg)
			p.says(i.ID, func(s *api.InstanceStatus) { s.AssignmentReceived = true })
			p.sync("m")
			p.is(i.ID, api.InstanceAssigned)
			if err := p.Assign(t.Context(), i.ID, api.Assignment{}); !errors.Is(err, ErrState) {
				t.Fatalf("second assignment = %v", err)
			}
		})
	}
}

// Even a report with no VM field changes fences older empty inventories.
// A fresh leader must enforce that ordering from the database alone.
func TestPostgresHandoffKeepsLatestUnchangedInventory(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	url := storetest.PostgresURL(t)
	lead := func() (*store.Store, func()) {
		t.Helper()
		db, err := store.Open(ctx, url, "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		_, release, err := db.Lead(ctx, func() {})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		return db, release
	}
	first, release := lead()
	p := newPoolWithDB(t, Config{}, first)
	p.add("m", 8, 16)
	req := api.SyncRequest{Session: "live", Generation: 1, Seq: 1, State: *p.state["m"], Facts: api.Facts{Backends: []api.BackendFacts{{Name: "test", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}}}}
	if _, err := p.Sync(ctx, "m", req); err != nil {
		t.Fatal(err)
	}
	id := p.launch("small", "scale-set")
	req.Instances = []api.InstanceStatus{{ID: id, Phase: api.PhaseReady}}
	for _, seq := range []uint64{2, 4} {
		req.Seq = seq
		if _, err := p.Sync(ctx, "m", req); err != nil {
			t.Fatal(err)
		}
	}
	release()
	second, _ := lead()
	f, err := Open(ctx, second, p.box, p.cfg, p.log)
	if err != nil {
		t.Fatal(err)
	}
	req.Instances = nil
	req.Seq = 3
	if _, err := f.Sync(ctx, "m", req); !errors.Is(err, ErrStale) {
		t.Fatalf("accepted stale inventory: %v", err)
	}
	if i, ok := f.Instance(id); !ok || i.State != api.InstanceReady {
		t.Fatalf("lost ready VM: %+v", i)
	}
}
