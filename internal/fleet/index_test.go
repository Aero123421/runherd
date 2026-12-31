package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/store"
)

func assertAgentIndex(t testing.TB, f *Fleet) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()

	want := 0
	for id, i := range f.live {
		if i.State == api.InstanceGone {
			t.Fatalf("gone instance %s still in f.live", id)
		}
		if i.AgentID == "" {
			continue
		}
		want++
		got := f.byAgent[i.AgentID][id]
		if got != i {
			t.Fatalf("f.byAgent[%q][%q] = %p, want %p", i.AgentID, id, got, i)
		}
	}
	got := 0
	for agentID, m := range f.byAgent {
		if agentID == "" {
			t.Fatalf("empty agentID bucket present in f.byAgent: %v", m)
		}
		if len(m) == 0 {
			t.Fatalf("empty bucket retained in f.byAgent[%q]", agentID)
		}
		for id, i := range m {
			got++
			if f.live[id] != i || i.AgentID != agentID || i.State == api.InstanceGone {
				t.Fatalf("stale index entry f.byAgent[%q][%q] = %+v (live=%p)", agentID, id, i, f.live[id])
			}
		}
	}
	if got != want {
		t.Fatalf("f.byAgent entry count = %d, want %d", got, want)
	}
}

func machineByID(t *testing.T, f *Fleet, id string) api.Machine {
	t.Helper()
	for _, m := range f.Machines() {
		if m.ID == id {
			return m
		}
	}
	t.Fatalf("machine %q not found", id)
	return api.Machine{}
}

func TestAgentIndexLifecycle(t *testing.T) {
	p := newPool(t, Config{})
	p.add("a", 8, 16)
	p.add("b", 8, 16)
	p.step(0)
	assertAgentIndex(t, p.Fleet)

	// Unassigned pending VM stays out of f.byAgent until placed.
	p.state["a"].Accepting = false
	p.state["b"].Accepting = false
	p.step(0)
	pendingID := p.launch("small", "ss-1")
	assertAgentIndex(t, p.Fleet)
	p.mu.Lock()
	if len(p.byAgent) != 0 {
		t.Fatalf("byAgent = %v, want empty for unassigned pending VM", p.byAgent)
	}
	p.mu.Unlock()

	// Ending an unassigned pending VM drops it from f.live cleanly.
	p.end(pendingID)
	assertAgentIndex(t, p.Fleet)
	if _, ok := p.Instance(pendingID); ok {
		t.Fatalf("pending VM %s still live after End", pendingID)
	}

	// Placing onto "a" indexes it and shows up in Machines and Sync.
	p.state["a"].Accepting = true
	p.state["b"].Accepting = true
	p.step(0)
	id := p.launch("small", "ss-1")
	if got := p.on(id); got != "a" && got != "b" {
		t.Fatalf("placed on %q, want a or b", got)
	}
	from := p.on(id)
	to := "b"
	if from == "b" {
		to = "a"
	}
	assertAgentIndex(t, p.Fleet)
	if m := machineByID(t, p.Fleet, from); m.Instances != 1 || m.Used.CPU != 2 {
		t.Fatalf("machine %s = %+v, want 1 instance / 2 CPU", from, m)
	}

	// Reassigning via Update moves the index entry and updates Sync/Machines.
	if err := p.Update(t.Context(), id, func(i *store.Instance) { i.AgentID = to }); err != nil {
		t.Fatal(err)
	}
	assertAgentIndex(t, p.Fleet)
	if m := machineByID(t, p.Fleet, from); m.Instances != 0 || m.Used.CPU != 0 {
		t.Fatalf("old machine %s = %+v, want 0 instances", from, m)
	}
	if m := machineByID(t, p.Fleet, to); m.Instances != 1 || m.Used.CPU != 2 {
		t.Fatalf("new machine %s = %+v, want 1 instance / 2 CPU", to, m)
	}
	if resp := p.rawSync(from, "ses", 1, ""); len(resp.Instances) != 0 {
		t.Fatalf("old machine desired = %+v, want empty", resp.Instances)
	}
	if resp := p.rawSync(to, "ses", 1, ""); len(resp.Instances) != 1 || resp.Instances[0].ID != id {
		t.Fatalf("new machine desired = %+v, want [%s]", resp.Instances, id)
	}

	// Clearing AgentID removes the bucket; setting it again restores it.
	if err := p.Update(t.Context(), id, func(i *store.Instance) { i.AgentID = "" }); err != nil {
		t.Fatal(err)
	}
	assertAgentIndex(t, p.Fleet)
	if m := machineByID(t, p.Fleet, to); m.Instances != 0 {
		t.Fatalf("machine %s still reports %d instances after clearing AgentID", to, m.Instances)
	}
	if err := p.Update(t.Context(), id, func(i *store.Instance) { i.AgentID = from }); err != nil {
		t.Fatal(err)
	}
	assertAgentIndex(t, p.Fleet)

	// Ending keeps an assigned VM indexed until the agent reports it gone.
	p.end(id)
	assertAgentIndex(t, p.Fleet)
	if m := machineByID(t, p.Fleet, from); m.Instances != 1 {
		t.Fatalf("machine %s = %+v while ending, want 1 instance", from, m)
	}
	if resp := p.rawSync(from, "ses", 2, ""); len(resp.Instances) != 0 {
		t.Fatalf("ending VM still desired: %+v", resp.Instances)
	}
	assertAgentIndex(t, p.Fleet)
	if _, ok := p.Instance(id); ok {
		t.Fatalf("ending VM %s still live after agent omitted it", id)
	}

	// Direct transition to InstanceGone removes from both f.live and f.byAgent.
	id2 := p.launch("small", "ss-1")
	on2 := p.on(id2)
	assertAgentIndex(t, p.Fleet)
	if err := p.Update(t.Context(), id2, func(i *store.Instance) {
		i.State, i.GoneAt = api.InstanceGone, p.now().UTC()
	}); err != nil {
		t.Fatal(err)
	}
	assertAgentIndex(t, p.Fleet)
	if m := machineByID(t, p.Fleet, on2); m.Instances != 0 {
		t.Fatalf("machine %s = %+v after direct Gone, want 0 instances", on2, m)
	}
}

func TestAgentIndexFailedWritesLeaveStateUnchanged(t *testing.T) {
	p := newPool(t, Config{})
	p.add("a", 8, 16)
	p.add("b", 8, 16)
	p.step(0)

	id := p.launch("small", "ss-1")
	from := p.on(id)
	to := "b"
	if from == "b" {
		to = "a"
	}
	assertAgentIndex(t, p.Fleet)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	// Failed Launch must leave f.live and f.byAgent unchanged.
	if _, err := p.Launch(canceled, Launch{Purpose: api.PurposeGitHub, Size: "small", ScaleSetID: "ss-1"}); err == nil {
		t.Fatal("expected canceled Launch to fail")
	}
	assertAgentIndex(t, p.Fleet)

	// Failed reassignment, unassignment, End, and direct Gone must not alter state or index.
	for name, fn := range map[string]func() error{
		"reassign": func() error {
			return p.Update(canceled, id, func(i *store.Instance) { i.AgentID = to })
		},
		"unassign": func() error {
			return p.Update(canceled, id, func(i *store.Instance) { i.AgentID = "" })
		},
		"end": func() error {
			return p.End(canceled, id, "nope")
		},
		"gone": func() error {
			return p.Update(canceled, id, func(i *store.Instance) {
				i.State, i.GoneAt = api.InstanceGone, p.now().UTC()
			})
		},
	} {
		if err := fn(); err == nil {
			t.Fatalf("%s unexpectedly succeeded with canceled context", name)
		}
		assertAgentIndex(t, p.Fleet)
		cur, ok := p.Instance(id)
		if !ok || cur.AgentID != from || cur.State != api.InstanceBooting {
			t.Fatalf("after failed %s: instance = %+v (ok=%v), want booting on %q", name, cur, ok, from)
		}
	}

	// Let AbortUploads succeed, then fail inside PutInstance. A year outside
	// the RFC 3339 range cannot be saved in the instance's JSON document.
	saveErr := p.Update(t.Context(), id, func(i *store.Instance) {
		i.State = api.InstanceGone
		i.GoneAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	})
	var marshalErr *json.MarshalerError
	if !errors.As(saveErr, &marshalErr) {
		t.Fatalf("expected PutInstance to fail encoding the VM, got %v", saveErr)
	}
	assertAgentIndex(t, p.Fleet)
	if cur, ok := p.Instance(id); !ok || cur.AgentID != from || cur.State != api.InstanceBooting {
		t.Fatalf("failed PutInstance changed the VM: %+v (ok=%v)", cur, ok)
	}

	// Failed observe while retiring an ending VM leaves it indexed and live.
	p.end(id)
	assertAgentIndex(t, p.Fleet)
	if err := p.observe(canceled, from, api.SyncRequest{Session: "ses", Seq: 1, State: *p.state[from]}); err == nil {
		t.Fatal("expected canceled observe to fail")
	}
	assertAgentIndex(t, p.Fleet)
	if cur, ok := p.Instance(id); !ok || cur.State != api.InstanceEnding || cur.AgentID != from {
		t.Fatalf("after failed observe: instance = %+v (ok=%v), want ending on %q", cur, ok, from)
	}

	// Failed placement keeps pending instance unassigned and unindexed.
	p.state["a"].Accepting = false
	p.state["b"].Accepting = false
	p.step(0)
	pend := p.launch("small", "ss-1")
	p.mu.Lock()
	p.agents["a"].row.State.Accepting = true
	err := p.place(canceled)
	p.mu.Unlock()
	if err == nil {
		t.Fatal("expected canceled place to fail")
	}
	assertAgentIndex(t, p.Fleet)
	if cur, ok := p.Instance(pend); !ok || cur.AgentID != "" || cur.State != api.InstancePending {
		t.Fatalf("after failed place: instance = %+v (ok=%v), want pending unassigned", cur, ok)
	}
}

func TestAgentIndexRestartAndMissingAgent(t *testing.T) {
	p := newPool(t, Config{Warm: map[string]config.Warm{"small": {Count: 1}}})
	p.add("a", 8, 16)
	p.add("b", 8, 16)
	p.step(0)
	p.step(time.Second)

	// Running VM on "a" that will survive restart.
	p.state["b"].Accepting = false
	p.sync("b")
	runningID := p.launch("small", "ss-1")
	if got := p.on(runningID); got != "a" {
		t.Fatalf("runningID placed on %q, want a", got)
	}
	p.seq++
	p.rawSync("a", "s", p.seq, "", api.InstanceStatus{ID: runningID, Phase: api.PhaseReady})
	p.assign(runningID)
	if err := p.Started(t.Context(), runningID, "job-1"); err != nil {
		t.Fatal(err)
	}
	p.state["b"].Accepting = true
	p.step(0)

	// Silent leftover VM on "a" that stays desired across restart.
	leftoverID := p.launch("small", "ss-1")
	if err := p.Update(t.Context(), leftoverID, func(i *store.Instance) {
		i.AgentID, i.State, i.Silent, i.Runner = "a", api.InstanceEnding, true, "runner-left"
		i.AssignedAt, i.Observed = p.now(), true
	}); err != nil {
		t.Fatal(err)
	}

	// Live VM on a machine missing from the agents table on Open.
	orphanID := "ins_orphan"
	now := p.now()
	if err := p.db.PutInstance(t.Context(), &store.Instance{
		ID: orphanID, AgentID: "orphan", Purpose: api.PurposeGitHub, Size: "small",
		Platform: p.cfg.Sizes["small"].Platform(), Resources: p.cfg.Sizes["small"].Resources(),
		Image: "linux", State: api.InstanceRunning, CreatedAt: now, PlacedAt: now, ReadyAt: now,
		AssignedAt: now, StartedAt: now, Observed: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Stale warm VM on "a" (Open marks it InstanceEnding) and pending unassigned VM (Open marks it Gone).
	staleWarmID := "ins_stale_warm"
	if err := p.db.PutInstance(t.Context(), &store.Instance{
		ID: staleWarmID, AgentID: "a", Purpose: api.PurposeWarm, Size: "small",
		Platform: p.cfg.Sizes["small"].Platform(), Resources: api.Resources{CPU: 99, MemoryMiB: 1024, DiskGiB: 10},
		Image: "linux", State: api.InstanceReady, CreatedAt: now, PlacedAt: now, ReadyAt: now, Observed: true,
	}); err != nil {
		t.Fatal(err)
	}
	pendingID := "ins_old_pending"
	if err := p.db.PutInstance(t.Context(), &store.Instance{
		ID: pendingID, Purpose: api.PurposeGitHub, Size: "small",
		Platform: p.cfg.Sizes["small"].Platform(), Resources: p.cfg.Sizes["small"].Resources(),
		Image: "linux", State: api.InstancePending, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	// Also test RemoveAgent on live VM assigned to "b".
	bID := p.launch("small", "ss-2")
	if err := p.Update(t.Context(), bID, func(i *store.Instance) { i.AgentID = "b" }); err != nil {
		t.Fatal(err)
	}
	if err := p.RemoveAgent(t.Context(), "b"); err != nil {
		t.Fatal(err)
	}
	assertAgentIndex(t, p.Fleet)

	// Capture pre-restart desired revision for "a" (only runningID and leftoverID belong in desired).
	p.mu.Lock()
	preResp, err := p.desiredLocked(p.agents["a"])
	p.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	p.restart(Config{Sizes: p.cfg.Sizes, Warm: p.cfg.Warm})
	assertAgentIndex(t, p.Fleet)

	if _, ok := p.Instance(pendingID); ok {
		t.Fatalf("pending VM %s survived restart", pendingID)
	}
	if w, ok := p.Instance(staleWarmID); !ok || w.State != api.InstanceEnding {
		t.Fatalf("stale warm VM = %+v (ok=%v), want ending", w, ok)
	}
	p.mu.Lock()
	if p.byAgent["orphan"][orphanID] == nil || p.byAgent["b"][bID] == nil {
		p.mu.Unlock()
		t.Fatalf("missing-agent VMs missing from f.byAgent after Open")
	}
	postResp, err := p.desiredLocked(p.agents["a"])
	p.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if postResp.Revision != preResp.Revision {
		t.Fatalf("revision across restart = %q, want %q", postResp.Revision, preResp.Revision)
	}

	// Tick reaps missing-agent VMs and removes their empty buckets.
	if err := p.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertAgentIndex(t, p.Fleet)
	if _, ok := p.Instance(orphanID); ok {
		t.Fatalf("orphan VM %s still live after Tick", orphanID)
	}
	if _, ok := p.Instance(bID); ok {
		t.Fatalf("removed-agent VM %s still live after Tick", bID)
	}
	p.mu.Lock()
	if _, exists := p.byAgent["orphan"]; exists {
		p.mu.Unlock()
		t.Fatalf("empty orphan bucket retained after Tick")
	}
	if _, exists := p.byAgent["b"]; exists {
		p.mu.Unlock()
		t.Fatalf("empty removed-agent bucket retained after Tick")
	}
	p.mu.Unlock()
}

func TestSyncRevisionSemanticsWithIndex(t *testing.T) {
	setting := "v1"
	cfg := Config{
		Settings: func(*store.Agent) api.AgentSettings {
			return api.AgentSettings{SigningKey: setting}
		},
	}
	p := newPool(t, cfg)
	p.add("a", 8, 16)
	var seq uint64
	nextSeq := func() uint64 { seq++; return seq }
	p.rawSync("a", "ses-1", nextSeq(), "")

	id := p.launch("small", "ss-1")
	p.rawSync("a", "ses-1", nextSeq(), "", api.InstanceStatus{ID: id, Phase: api.PhaseReady})
	base := p.rawSync("a", "ses-1", nextSeq(), "", api.InstanceStatus{ID: id, Phase: api.PhaseReady})

	// Settings change changes revision.
	setting = "v2"
	withSettings := p.rawSync("a", "ses-1", nextSeq(), base.Revision, api.InstanceStatus{ID: id, Phase: api.PhaseReady})
	if withSettings.Revision == base.Revision {
		t.Fatalf("settings change did not change revision: %q", withSettings.Revision)
	}

	// Tunnel offer changes revision; accepting it restores the revision.
	dialCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dialErr := make(chan error, 1)
	go func() {
		conn, err := p.Dial(dialCtx, id, 22)
		if err == nil {
			_ = conn.Close()
		}
		dialErr <- err
	}()
	var withTunnel api.SyncResponse
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		withTunnel = p.rawSync("a", "ses-1", nextSeq(), withSettings.Revision, api.InstanceStatus{ID: id, Phase: api.PhaseReady})
		if len(withTunnel.Tunnels) == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(withTunnel.Tunnels) != 1 || withTunnel.Revision == withSettings.Revision {
		t.Fatalf("tunnel offer did not change revision: %+v vs %q", withTunnel, withSettings.Revision)
	}
	c1, c2 := net.Pipe()
	defer c1.Close()
	if err := p.Accept("a", withTunnel.Tunnels[0].ID, c2); err != nil {
		t.Fatal(err)
	}
	if err := <-dialErr; err != nil && err != io.EOF {
		t.Fatal(err)
	}
	afterTunnel := p.rawSync("a", "ses-1", nextSeq(), withTunnel.Revision, api.InstanceStatus{ID: id, Phase: api.PhaseReady})
	if afterTunnel.Revision != withSettings.Revision {
		t.Fatalf("revision after tunnel accepted = %q, want %q", afterTunnel.Revision, withSettings.Revision)
	}
	assertAgentIndex(t, p.Fleet)
}

func BenchmarkDesiredAndObserve(b *testing.B) {
	f := newScaleFleet(1000, false)
	// Clear pending VMs so observe exercises steady-state per-agent lookup rather
	// than placeWith's pending scan.
	for id, i := range f.live {
		if i.State == api.InstancePending {
			delete(f.live, id)
		}
	}
	a := f.agents["m-0"]
	now := f.now()
	a.saved = now
	req := api.SyncRequest{Session: "ses", State: a.row.State, Facts: a.row.Facts}
	for _, i := range f.byAgent[a.row.ID] {
		i.Observed = true
		req.Instances = append(req.Instances, api.InstanceStatus{ID: i.ID, Phase: api.PhaseReady})
	}
	f.mu.Lock()
	resp, err := f.desiredLocked(a)
	f.mu.Unlock()
	if err != nil {
		b.Fatal(err)
	}
	req.Revision = resp.Revision
	ctx := b.Context()

	b.Run("desiredLocked", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			f.mu.Lock()
			_, err := f.desiredLocked(a)
			f.mu.Unlock()
			if err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("observe", func(b *testing.B) {
		b.ReportAllocs()
		var seq uint64
		for b.Loop() {
			seq++
			req.Seq = seq
			if err := f.observe(ctx, a.row.ID, req); err != nil {
				b.Fatal(err)
			}
			f.pollEnds(a.row.ID)
		}
	})
}
