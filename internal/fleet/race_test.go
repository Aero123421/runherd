package fleet

import (
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/store"
)

func (p *pool) rawSync(name, session string, seq uint64, revision string, instances ...api.InstanceStatus) api.SyncResponse {
	p.Helper()
	resp, err := p.Sync(p.Context(), name, api.SyncRequest{
		Session: session, Seq: seq, Revision: revision, WaitSeconds: 0,
		State:     *p.state[name],
		Facts:     api.Facts{Backends: []api.BackendFacts{{Name: "x", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}}},
		Instances: instances,
	})
	if err != nil {
		p.Fatal(err)
	}
	return resp
}

func TestLostObservedVMNotRecreatedOnEmptyRevision(t *testing.T) {
	t.Run("booting VM already observed is not recreated across agent and server restarts", func(t *testing.T) {
		p := newPool(t, Config{})
		p.add("m", 8, 16)
		p.rawSync("m", "ses-1", 1, "")

		id := p.launch("small", "ss-1")
		resp := p.rawSync("m", "ses-1", 2, "", api.InstanceStatus{ID: id, Phase: api.PhaseBooting})
		if len(resp.Instances) != 1 || resp.Instances[0].ID != id {
			t.Fatalf("expected %s to remain desired while booting, got %+v", id, resp.Instances)
		}
		if i, ok := p.Instance(id); !ok || !i.Observed {
			t.Fatalf("instance = %+v (ok=%v), want Observed=true", i, ok)
		}

		// Server restarts, then agent restarts with empty revision and empty inventory.
		sizes := p.cfg.Sizes
		p.restart(Config{Sizes: sizes})
		resp = p.rawSync("m", "ses-2", 1, "")
		if len(resp.Instances) != 0 {
			t.Fatalf("recreated lost observed VM %s: %+v", id, resp.Instances)
		}
		if i, ok := p.Instance(id); !ok || i.State != api.InstanceEnding || !i.Failed || i.Assignment != nil {
			t.Fatalf("lost VM state = %+v (ok=%v), want ending/failed without assignment", i, ok)
		}
		p.rawSync("m", "ses-2", 2, resp.Revision)
		if _, ok := p.Instance(id); ok {
			t.Fatalf("lost VM %s still live after second empty report", id)
		}
	})

	t.Run("assigned GitHub VM lost after restart clears assignment and keeps leftover runner", func(t *testing.T) {
		p := newPool(t, Config{})
		p.add("m", 8, 16)
		p.rawSync("m", "ses-1", 1, "")

		id := p.launch("small", "ss-1")
		p.rawSync("m", "ses-1", 2, "", api.InstanceStatus{ID: id, Phase: api.PhaseReady})
		if err := p.Update(t.Context(), id, func(i *store.Instance) { i.Runner = "rh-runner-1" }); err != nil {
			t.Fatal(err)
		}
		p.assign(id)

		resp := p.rawSync("m", "ses-2", 1, "")
		if len(resp.Instances) != 0 {
			t.Fatalf("recreated lost assigned VM: %+v", resp.Instances)
		}
		i, ok := p.Instance(id)
		if !ok || i.State != api.InstanceEnding || i.Assignment != nil || !i.Leftover() {
			t.Fatalf("lost assigned GitHub VM = %+v (ok=%v), want ending, no assignment, leftover=true", i, ok)
		}
		p.rawSync("m", "ses-2", 2, resp.Revision)
		gone, err := p.db.Instance(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if gone.State != api.InstanceGone || !gone.Leftover() || gone.Runner != "rh-runner-1" || gone.Assignment != nil {
			t.Fatalf("gone GitHub VM = %+v, want gone with leftover runner preserved", gone)
		}
	})

	t.Run("legacy DB row without Observed flag is still protected", func(t *testing.T) {
		p := newPool(t, Config{})
		p.add("m", 8, 16)
		p.rawSync("m", "ses-1", 1, "")

		id := p.launch("small", "ss-1")
		p.rawSync("m", "ses-1", 2, "", api.InstanceStatus{ID: id, Phase: api.PhaseReady})
		if err := p.Update(t.Context(), id, func(i *store.Instance) { i.Runner = "legacy-runner" }); err != nil {
			t.Fatal(err)
		}
		p.assign(id)
		if err := p.Update(t.Context(), id, func(i *store.Instance) { i.Observed = false }); err != nil {
			t.Fatal(err)
		}
		sizes := p.cfg.Sizes
		p.restart(Config{Sizes: sizes})

		resp := p.rawSync("m", "ses-2", 1, "")
		if len(resp.Instances) != 0 {
			t.Fatalf("recreated legacy assigned VM: %+v", resp.Instances)
		}
		if i, ok := p.Instance(id); !ok || i.State != api.InstanceEnding || !i.Leftover() || i.Assignment != nil {
			t.Fatalf("legacy VM = %+v (ok=%v), want ending/leftover without assignment", i, ok)
		}
	})

	t.Run("GitLab started VM lost after restart is ended without blaming machine", func(t *testing.T) {
		p := newPool(t, Config{})
		p.add("m", 8, 16)
		p.rawSync("m", "ses-1", 1, "")

		i, err := p.Launch(t.Context(), Launch{Purpose: api.PurposeGitLab, Size: "small", Group: "g", SSHKey: "ssh-ed25519 AAA"})
		if err != nil {
			t.Fatal(err)
		}
		p.rawSync("m", "ses-1", 2, "", api.InstanceStatus{ID: i.ID, Phase: api.PhaseReady})
		p.assign(i.ID)
		if err := p.Started(t.Context(), i.ID, "gl-job-1"); err != nil {
			t.Fatal(err)
		}

		resp := p.rawSync("m", "ses-2", 1, "")
		if len(resp.Instances) != 0 {
			t.Fatalf("recreated lost GitLab VM: %+v", resp.Instances)
		}
		cur, ok := p.Instance(i.ID)
		if !ok || cur.State != api.InstanceEnding || cur.Failed || cur.Assignment != nil {
			t.Fatalf("lost started GitLab VM = %+v (ok=%v), want ending and not early-failed", cur, ok)
		}
		if rest, _ := p.rests("m"); rest != 0 {
			t.Fatalf("machine rested %v after job already started", rest)
		}
	})

	t.Run("unobserved booting VM is still provisioned and adopted VM is kept", func(t *testing.T) {
		p := newPool(t, Config{})
		p.add("m", 8, 16)
		p.rawSync("m", "ses-1", 1, "")

		id := p.launch("small", "ss-1")
		// Agent restarts with empty revision before ever reporting id.
		resp := p.rawSync("m", "ses-2", 1, "")
		if len(resp.Instances) != 1 || resp.Instances[0].ID != id {
			t.Fatalf("unobserved initial VM was dropped instead of provisioned: %+v", resp.Instances)
		}
		// Once adopted and reported with empty revision, it stays alive.
		resp = p.rawSync("m", "ses-3", 1, "", api.InstanceStatus{ID: id, Phase: api.PhaseBooting})
		if len(resp.Instances) != 1 || resp.Instances[0].ID != id {
			t.Fatalf("adopted VM was dropped: %+v", resp.Instances)
		}
		p.is(id, api.InstanceBooting)
	})
}

func TestDBRestoredMachineWaitsForFirstHeartbeatBeforePlacement(t *testing.T) {
	p := newPool(t, Config{})
	p.add("m", 8, 16)
	p.rawSync("m", "ses-1", 1, "")

	sizes := p.cfg.Sizes
	p.restart(Config{Sizes: sizes})
	woke := p.Changed("")

	job := p.launch("small", "ss-1")
	p.is(job, api.InstancePending)
	if got := p.on(job); got != "" {
		t.Fatalf("placed %s on unsynced DB-restored machine %q before fresh heartbeat", job, got)
	}
	if verdicts, never := p.Blocked("small", nil); never || len(verdicts) != 1 || verdicts[0].Reason != "has not reported since the server started" {
		t.Fatalf("Blocked = (%+v, never=%v), want unsynced reason and never=false", verdicts, never)
	}

	// First fresh heartbeat with identical state wakes waiters and allows placement.
	resp := p.rawSync("m", "ses-2", 1, "")
	select {
	case <-woke:
	default:
		t.Fatal("expected first fresh heartbeat on DB-restored machine to wake waiters")
	}
	if p.on(job) != "m" || len(resp.Instances) != 1 || resp.Instances[0].ID != job {
		t.Fatalf("after fresh heartbeat: on=%q resp=%+v, want m and %s", p.on(job), resp.Instances, job)
	}

	// Tick must not retire a warm VM on a DB-restored unsynced machine before it reports.
	p.cfg.Warm = map[string]config.Warm{"small": {Count: 1}}
	p.clock = p.clock.Add(time.Second)
	p.rawSync("m", "ses-2", 2, "", api.InstanceStatus{ID: job, Phase: api.PhaseReady})
	p.end(job)
	p.rawSync("m", "ses-2", 3, "")
	if err := p.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.rawSync("m", "ses-2", 4, "")
	warmID := p.warmOnes()[0].ID
	p.rawSync("m", "ses-2", 5, "", api.InstanceStatus{ID: warmID, Phase: api.PhaseReady})
	warmCfg := Config{Sizes: sizes, Warm: p.cfg.Warm}
	p.restart(warmCfg)
	if err := p.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if w, ok := p.Instance(warmID); !ok || w.State != api.InstanceReady {
		t.Fatalf("warm VM on unsynced machine after Tick = %+v (ok=%v), want ready", w, ok)
	}
}
