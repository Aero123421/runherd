package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/store"
)

// TestDirectWarmClaimRefreshesAdaptiveDemand checks that a direct warm claim counts toward demand.
// After a burst warms 2 VMs, two concurrent jobs that directly claim both warm
// VMs via Launch refresh the adaptive demand timestamp so the pool does not
// shrink when the original burst's idle timeout expires.
func TestDirectWarmClaimRefreshesAdaptiveDemand(t *testing.T) {
	p := newPool(t, Config{
		Warm: map[string]config.Warm{
			"small": {Count: 1, Max: 3, IdleTimeout: config.Duration(10 * time.Minute)},
		},
	})
	p.add("m", 16, 64)
	p.step(0)
	p.step(time.Second)

	// Burst of 2 creates demand for level 2.
	j1 := p.launch("small", "x")
	j2 := p.launch("small", "x")
	p.step(time.Second)
	p.end(j1)
	p.end(j2)
	p.step(time.Second)
	if got := len(p.warmOnes()); got != 2 {
		t.Fatalf("after initial burst warm = %d, want 2", got)
	}

	// 9 minutes later, two concurrent Launch calls directly claim both warm VMs.
	p.clock = p.clock.Add(9 * time.Minute)
	p.sync("m")
	w1, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "x"})
	if err != nil {
		t.Fatal(err)
	}
	w2, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if w1.State != api.InstanceReady || w2.State != api.InstanceReady {
		t.Fatalf("expected direct warm claims, got states %s and %s", w1.State, w2.State)
	}
	if got := p.demand["small"]; len(got) < 2 || !got[1].Equal(p.clock) {
		t.Fatalf("demand[small] = %v, want level 2 refreshed to %v", got, p.clock)
	}
	p.end(w1.ID)
	p.end(w2.ID)
	// Advance past the original burst's 10m timeout (9m + 2m = 11m), but still
	// well within 10m of the direct warm claims.
	p.step(2 * time.Minute)
	if got := len(p.warmOnes()); got != 2 {
		t.Fatalf("after original timeout elapsed, warm = %d, want 2", got)
	}
}

func TestFollowDoesNotReviveIneligibleEndingVM(t *testing.T) {
	cases := []struct {
		name        string
		silent      bool
		runner      string
		runnerDone  bool
		status      api.InstanceStatus
		wantState   api.InstanceState
		wantSilent  bool
		wantRevived bool
	}{
		{
			name:        "silent_not_leftover_with_job_clears_silent",
			silent:      true,
			runner:      "r1",
			runnerDone:  true,
			status:      api.InstanceStatus{Phase: api.PhaseRunning, Job: &api.JobReport{StartedAt: time.Now()}},
			wantState:   api.InstanceEnding,
			wantSilent:  false,
			wantRevived: false,
		},
		{
			name:        "silent_leftover_with_job_exited_clears_silent",
			silent:      true,
			runner:      "r2",
			status:      api.InstanceStatus{Phase: api.PhaseExited, Job: &api.JobReport{StartedAt: time.Now()}},
			wantState:   api.InstanceEnding,
			wantSilent:  false,
			wantRevived: false,
		},
		{
			name:        "silent_leftover_with_job_and_result_clears_silent",
			silent:      true,
			runner:      "r3",
			status:      api.InstanceStatus{Phase: api.PhaseRunning, Job: &api.JobReport{StartedAt: time.Now()}, Result: &api.RunResult{ExitCode: 0}},
			wantState:   api.InstanceEnding,
			wantSilent:  false,
			wantRevived: false,
		},
		{
			name:        "silent_leftover_with_running_job_revives",
			silent:      true,
			runner:      "r4",
			status:      api.InstanceStatus{Phase: api.PhaseRunning, Job: &api.JobReport{StartedAt: time.Now()}},
			wantState:   api.InstanceRunning,
			wantSilent:  false,
			wantRevived: true,
		},
		{
			name:        "silent_leftover_no_job_waits",
			silent:      true,
			runner:      "r5",
			status:      api.InstanceStatus{Phase: api.PhaseReady},
			wantState:   api.InstanceEnding,
			wantSilent:  true,
			wantRevived: false,
		},
		{
			name:        "non_silent_with_job_stays_ending",
			silent:      false,
			runner:      "r6",
			status:      api.InstanceStatus{Phase: api.PhaseRunning, Job: &api.JobReport{StartedAt: time.Now()}},
			wantState:   api.InstanceEnding,
			wantSilent:  false,
			wantRevived: false,
		},
		{
			name:        "silent_leftover_no_job_exited_clears_silent",
			silent:      true,
			runner:      "r7",
			status:      api.InstanceStatus{Phase: api.PhaseExited},
			wantState:   api.InstanceEnding,
			wantSilent:  false,
			wantRevived: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			revived := 0
			p := newPool(t, Config{
				Saved: func(prev, next store.Instance) {
					if prev.State == api.InstanceEnding && next.State == api.InstanceRunning {
						revived++
					}
				},
			})
			p.add("m", 8, 16)
			p.rawSync("m", "s1", 1, "")
			id := p.launch("small", "ss")
			p.rawSync("m", "s1", 2, "", api.InstanceStatus{ID: id, Phase: api.PhaseReady})
			p.assign(id)
			if err := p.Update(t.Context(), id, func(i *store.Instance) {
				i.State = api.InstanceEnding
				i.Silent = tc.silent
				i.Runner = tc.runner
				i.RunnerDone = tc.runnerDone
				i.FinishedAt = p.clock
			}); err != nil {
				t.Fatal(err)
			}
			st := tc.status
			st.ID = id
			p.rawSync("m", "s1", 3, "", st)
			got, ok := p.Instance(id)
			if !ok {
				t.Fatal("instance disappeared")
			}
			if got.State != tc.wantState || got.Silent != tc.wantSilent {
				t.Fatalf("got state=%s silent=%v, want state=%s silent=%v", got.State, got.Silent, tc.wantState, tc.wantSilent)
			}
			wantCount := 0
			if tc.wantRevived {
				wantCount = 1
			}
			if revived != wantCount {
				t.Fatalf("revived transitions = %d, want %d", revived, wantCount)
			}
		})
	}
}

func TestStartedDoesNotReviveSilentRunnerDone(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 16)
	p.step(0)

	id := p.launch("small", "ss")
	p.step(0)
	p.assign(id)
	finishedAt := p.clock
	if err := p.Update(t.Context(), id, func(i *store.Instance) {
		i.State = api.InstanceEnding
		i.Silent = true
		i.Runner = "runner-done"
		i.RunnerDone = true
		i.Reason = "the machine stopped answering"
		i.FinishedAt = finishedAt
	}); err != nil {
		t.Fatal(err)
	}

	if err := p.Started(t.Context(), id, "job-stale"); err != nil {
		t.Fatal(err)
	}
	got, ok := p.Instance(id)
	if !ok {
		t.Fatal("instance disappeared")
	}
	if got.State != api.InstanceEnding || !got.FinishedAt.Equal(finishedAt) || !got.RunnerDone {
		t.Fatalf("Started revived RunnerDone silent VM: state=%s finishedAt=%v runnerDone=%v, want ending/%v/true",
			got.State, got.FinishedAt, got.RunnerDone, finishedAt)
	}
}

func TestUncertainErrPreservesUncertainMarker(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 16)
	orig := errors.Join(store.ErrCommitUncertain, context.Canceled)
	p.noteWriteError(orig)

	_, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "x"})
	if !errors.Is(err, store.ErrCommitUncertain) {
		t.Fatalf("Launch err = %v, want ErrCommitUncertain", err)
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("Launch err leaked context.Canceled: %v", err)
	}
	var u interface{ Uncertain() bool }
	if !errors.As(err, &u) || !u.Uncertain() {
		t.Fatalf("Launch err missing Uncertain()=true marker: %T %v", err, err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/test", nil)
	httpjson.WriteError(slog.New(slog.DiscardHandler), rec, req, err)
	var body api.Error
	if decErr := json.Unmarshal(rec.Body.Bytes(), &body); decErr != nil {
		t.Fatalf("decode error body: %v", decErr)
	}
	if body.Message != "the request outcome is unknown. Check the result before trying again" {
		t.Fatalf("httpjson message = %q, want uncertain outcome message", body.Message)
	}
}

func TestReturnedCopiesAreIndependent(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 16)
	origFacts := api.Facts{
		Hostname: "m",
		Backends: []api.BackendFacts{{
			Name:     "qemu",
			Guests:   []api.Platform{{OS: api.Linux, Arch: api.X64}},
			MaxPerOS: map[api.OS]int{api.Linux: 2},
		}},
	}
	origState := api.AgentState{
		Accepting: true,
		Room:      api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 1000},
		Images:    []api.ImageState{{Name: "linux", Phase: "ready"}},
		Tiers:     []api.TierState{{Kind: "ssd", Path: "/ssd", Capacity: 100, Used: 10, Blobs: 1}},
	}
	p.state["m"] = &origState
	if _, err := p.UpdateAgent(t.Context(), "m", func(a *store.Agent) error {
		a.Labels = map[string]string{"env": "prod"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Sync(t.Context(), "m", api.SyncRequest{
		Generation: 1, Session: "s1", Seq: 1, Facts: origFacts, State: origState,
	}); err != nil {
		t.Fatal(err)
	}

	// Mutate UpdateAgent return value.
	ua, err := p.UpdateAgent(t.Context(), "m", func(a *store.Agent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	ua.Labels["env"] = "mut"
	ua.Facts.Backends[0].Guests[0].OS = api.MacOS
	ua.Facts.Backends[0].MaxPerOS[api.Linux] = 99
	ua.State.Images[0].Phase = "broken"
	ua.State.Tiers[0].Used = 999

	// Mutate Agent return value.
	ag := p.Agent("m")
	ag.Labels["env"] = "mut2"
	ag.Facts.Backends[0].Guests[0].Arch = api.ARM64
	ag.Facts.Backends[0].MaxPerOS[api.Linux] = 77
	ag.State.Images[0].Name = "bad"
	ag.State.Tiers[0].Kind = "bad"

	// Mutate Machines return value.
	ms := p.Machines()
	ms[0].Labels["env"] = "mut3"
	ms[0].Facts.Backends[0].Name = "bad"
	ms[0].Facts.Backends[0].MaxPerOS[api.Linux] = 55
	ms[0].State.Images[0].Phase = "bad"
	ms[0].State.Tiers[0].Blobs = 55

	// Verify live agent state stayed intact.
	checkAg := p.Agent("m")
	if checkAg.Labels["env"] != "prod" ||
		checkAg.Facts.Backends[0].Name != "qemu" ||
		checkAg.Facts.Backends[0].Guests[0] != (api.Platform{OS: api.Linux, Arch: api.X64}) ||
		checkAg.Facts.Backends[0].MaxPerOS[api.Linux] != 2 ||
		checkAg.State.Images[0].Name != "linux" ||
		checkAg.State.Images[0].Phase != "ready" ||
		checkAg.State.Tiers[0].Kind != "ssd" ||
		checkAg.State.Tiers[0].Used != 10 ||
		checkAg.State.Tiers[0].Blobs != 1 {
		t.Fatalf("live agent state mutated via returned copy: %+v", checkAg)
	}

	// Verify Launch, Instance, and Instances return independent copies.
	launched, err := p.Launch(t.Context(), Launch{
		Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "x",
		Machines: map[string]string{"env": "prod"},
	})
	if err != nil {
		t.Fatal(err)
	}
	launched.Machines["env"] = "mut"
	if _, err := p.Sync(t.Context(), "m", api.SyncRequest{
		Generation: 1, Session: "s1", Seq: 2, Facts: origFacts, State: origState,
		Instances: []api.InstanceStatus{{ID: launched.ID, Phase: api.PhaseReady}},
	}); err != nil {
		t.Fatal(err)
	}
	p.assign(launched.ID)
	if err := p.Update(t.Context(), launched.ID, func(i *store.Instance) {
		i.Report = &api.JobReport{Repository: "org/repo"}
		i.Result = &api.RunResult{ExitCode: 7}
	}); err != nil {
		t.Fatal(err)
	}
	inst, ok := p.Instance(launched.ID)
	if !ok {
		t.Fatal("missing instance")
	}
	inst.Machines["env"] = "mut2"
	inst.Assignment[0] ^= 0xff
	inst.Report.Repository = "bad/repo"
	inst.Result.ExitCode = 99

	list := p.Instances(nil)
	list[0].Machines["env"] = "mut3"
	list[0].Assignment[0] ^= 0xff
	list[0].Report.Repository = "bad2/repo"
	list[0].Result.ExitCode = 88

	fresh, _ := p.Instance(launched.ID)
	if fresh.Machines["env"] != "prod" || fresh.Report.Repository != "org/repo" || fresh.Result.ExitCode != 7 {
		t.Fatalf("live instance mutated via returned copy: %+v", fresh)
	}

	// Verify Paused returns an independent copy.
	if err := p.Pause(t.Context(), &api.Pause{By: "op", Reason: "maint", At: p.clock}); err != nil {
		t.Fatal(err)
	}
	pz := p.Paused()
	pz.Reason = "mutated"
	if got := p.Paused().Reason; got != "maint" {
		t.Fatalf("Paused mutated via returned copy: %q", got)
	}
}

func TestChangedMachinesFiresOnCapabilityLoss(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 16)
	qemu := []api.BackendFacts{{Name: "qemu", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}}
	baseState := api.AgentState{
		Accepting: true,
		Room:      api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 1000},
		Images:    []api.ImageState{{Name: "linux", Phase: "ready"}},
	}
	if _, err := p.Sync(t.Context(), "m", api.SyncRequest{
		Generation: 1, Session: "s1", Seq: 1,
		Facts: api.Facts{Backends: qemu}, State: baseState,
	}); err != nil {
		t.Fatal(err)
	}

	fired := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}

	// Steady-state identical poll should not fire.
	ch := p.Changed(Machines)
	if _, err := p.Sync(t.Context(), "m", api.SyncRequest{
		Generation: 1, Session: "s1", Seq: 2,
		Facts: api.Facts{Backends: qemu}, State: baseState,
	}); err != nil {
		t.Fatal(err)
	}
	if fired(ch) {
		t.Fatal("steady-state poll fired Changed(Machines)")
	}

	// Losing Backends while Accepting stays true must fire.
	if _, err := p.Sync(t.Context(), "m", api.SyncRequest{
		Generation: 1, Session: "s1", Seq: 3,
		Facts: api.Facts{Backends: nil}, State: baseState,
	}); err != nil {
		t.Fatal(err)
	}
	if !fired(ch) {
		t.Fatal("losing Backends did not fire Changed(Machines)")
	}

	// Restoring Backends fires.
	ch = p.Changed(Machines)
	if _, err := p.Sync(t.Context(), "m", api.SyncRequest{
		Generation: 1, Session: "s1", Seq: 4,
		Facts: api.Facts{Backends: qemu}, State: baseState,
	}); err != nil {
		t.Fatal(err)
	}
	if !fired(ch) {
		t.Fatal("restoring Backends did not fire Changed(Machines)")
	}

	// Accepting true -> false must fire.
	ch = p.Changed(Machines)
	unready := baseState
	unready.Accepting = false
	if _, err := p.Sync(t.Context(), "m", api.SyncRequest{
		Generation: 1, Session: "s1", Seq: 5,
		Facts: api.Facts{Backends: qemu}, State: unready,
	}); err != nil {
		t.Fatal(err)
	}
	if !fired(ch) {
		t.Fatal("Accepting true->false did not fire Changed(Machines)")
	}

	// Room change must fire.
	ch = p.Changed(Machines)
	smaller := unready
	smaller.Room.CPU = 4
	if _, err := p.Sync(t.Context(), "m", api.SyncRequest{
		Generation: 1, Session: "s1", Seq: 6,
		Facts: api.Facts{Backends: qemu}, State: smaller,
	}); err != nil {
		t.Fatal(err)
	}
	if !fired(ch) {
		t.Fatal("Room change did not fire Changed(Machines)")
	}
}

func TestEnrollAgentReflectsCommittedAgentAcrossFence(t *testing.T) {
	p := newPool(t, Config{})
	if err := p.db.PutJoinToken(t.Context(), &store.JoinToken{
		ID:        "jt_1",
		Hash:      "h",
		Labels:    map[string]string{"pool": "ci"},
		Uses:      1,
		CreatedBy: "admin",
		ExpiresAt: p.clock.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	cand := &store.Agent{ID: "agt_fence", Name: "fenced-host", CreatedAt: p.clock}
	cand.State.GPUs = map[string]int{"test": 1}
	_, _, err := p.EnrollAgent(
		t.Context(),
		"jt_1",
		func(*store.JoinToken) error { return nil },
		cand,
		func(tok *store.JoinToken, ag *store.Agent) (*api.AuditEvent, error) {
			// Simulate another goroutine fencing the fleet while the store TX
			// runs outside f.mu.
			p.mu.Lock()
			p.noteWriteError(store.ErrCommitUncertain)
			p.mu.Unlock()
			return &api.AuditEvent{Actor: tok.CreatedBy, Action: "machine.join", Object: ag.Name}, nil
		},
	)
	if !errors.Is(err, store.ErrCommitUncertain) || errors.Is(err, store.ErrNotLeader) {
		t.Fatalf("EnrollAgent across fence = %v, want non-retryable ErrCommitUncertain", err)
	}
	var u interface{ Uncertain() bool }
	if !errors.As(err, &u) || !u.Uncertain() {
		t.Fatalf("EnrollAgent error missing Uncertain()=true: %T %v", err, err)
	}
	cand.State.GPUs["test"] = 0
	if got := p.Agent("agt_fence"); got == nil || got.State.GPUs["test"] != 1 || got.Name != "fenced-host" || got.Labels["pool"] != "ci" {
		t.Fatalf("committed agent not reflected in memory across fence: %+v", got)
	}
	if _, err := p.db.Agent(t.Context(), "agt_fence"); err != nil {
		t.Fatalf("committed agent missing from store: %v", err)
	}
	var found bool
	for _, m := range p.Machines() {
		if m.ID == "agt_fence" {
			found = true
		}
	}
	if !found {
		t.Fatal("committed agent missing from Machines() after fence")
	}
}

func TestPauseAndAddAgentCopyInputs(t *testing.T) {
	p := newPool(t, Config{})
	pauseIn := &api.Pause{By: "op", Reason: "initial", At: p.clock}
	if err := p.Pause(t.Context(), pauseIn); err != nil {
		t.Fatal(err)
	}
	pauseIn.Reason = "mutated"
	if got := p.Paused(); got == nil || got.Reason != "initial" {
		t.Fatalf("mutating Pause input mutated fleet state: %+v", got)
	}

	row := &store.Agent{
		ID:     "agt_copy",
		Name:   "copy-host",
		Labels: map[string]string{"env": "prod"},
		Facts: api.Facts{
			Backends: []api.BackendFacts{{
				Name:     "qemu",
				Guests:   []api.Platform{{OS: api.Linux, Arch: api.X64}},
				MaxPerOS: map[api.OS]int{api.Linux: 2},
			}},
		},
		State: api.AgentState{
			GPUs:   map[string]int{"h100": 1},
			Images: []api.ImageState{{Name: "img-1", Phase: "ready"}},
			Tiers:  []api.TierState{{Kind: "ssd", Path: "/cache"}},
		},
		CreatedAt: p.clock,
	}
	if err := p.AddAgent(t.Context(), row); err != nil {
		t.Fatal(err)
	}
	row.Name = "mutated"
	row.Labels["env"] = "dev"
	row.Facts.Backends[0].Guests[0].Arch = api.ARM64
	row.Facts.Backends[0].MaxPerOS[api.Linux] = 99
	row.State.GPUs["h100"] = 99
	row.State.Images[0].Name = "img-mutated"
	row.State.Tiers[0].Kind = "hdd"

	got := p.Agent("agt_copy")
	if got == nil {
		t.Fatal("agent missing")
	}
	if got.Name != "copy-host" || got.Labels["env"] != "prod" {
		t.Fatalf("AddAgent aliased Name/Labels: %+v", got)
	}
	if got.Facts.Backends[0].Guests[0].Arch != api.X64 || got.Facts.Backends[0].MaxPerOS[api.Linux] != 2 {
		t.Fatalf("AddAgent aliased Facts: %+v", got.Facts)
	}
	if got.State.GPUs["h100"] != 1 || got.State.Images[0].Name != "img-1" || got.State.Tiers[0].Kind != "ssd" {
		t.Fatalf("AddAgent aliased State: %+v", got.State)
	}
}

func TestStartedSilentReviveRequiresLeftover(t *testing.T) {
	cases := []struct {
		name       string
		runner     string
		runnerDone bool
		wantState  api.InstanceState
		wantSilent bool
	}{
		{"no_runner_stays_ending", "", false, api.InstanceEnding, true},
		{"runner_done_stays_ending", "runner-done", true, api.InstanceEnding, true},
		{"leftover_revives", "runner-live", false, api.InstanceRunning, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newPool(t, Config{})
			p.add("m", 8, 16)
			p.step(0)
			id := p.launch("small", "ss")
			p.step(0)
			p.assign(id)
			if err := p.Update(t.Context(), id, func(i *store.Instance) {
				i.State = api.InstanceEnding
				i.Silent = true
				i.Runner = tc.runner
				i.RunnerDone = tc.runnerDone
				i.Reason = "the machine stopped answering"
				i.FinishedAt = p.clock
			}); err != nil {
				t.Fatal(err)
			}
			if err := p.Started(t.Context(), id, "job-1"); err != nil {
				t.Fatal(err)
			}
			got, ok := p.Instance(id)
			if !ok {
				t.Fatal("instance disappeared")
			}
			if got.State != tc.wantState || got.Silent != tc.wantSilent {
				t.Fatalf("got state=%s silent=%v, want state=%s silent=%v", got.State, got.Silent, tc.wantState, tc.wantSilent)
			}
		})
	}
}
