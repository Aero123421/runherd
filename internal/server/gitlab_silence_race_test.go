package server

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/store"
)

func TestGitLabSilenceRecheckUnderFleetLock(t *testing.T) {
	s, v := startGitLabWithGuest(t, func(ctx context.Context, v *gitlabVMs, c *httpjson.Client, _ api.Bootstrap, a api.GitLabAssignment) {
		v.mu.Lock()
		v.keys[a.AuthorizedKey] = true
		v.mu.Unlock()
		_, _ = c.Do(ctx, http.MethodPost, "/guest/v1/listening", nil, nil)
	})
	client := s.person(api.RoleGitLab)

	newVMs := func(t *testing.T, group string, count int) []store.Instance {
		t.Helper()
		out := gitlabAsk(t, client, api.GitLabInstancesRequest{
			Group: group, Count: count, AuthorizedKey: gitlabKey(t),
		}, "")
		ids := make([]string, len(out))
		for i, vm := range out {
			ids[i] = vm.ID
		}
		t.Cleanup(func() {
			for _, id := range ids {
				_ = s.fleet.End(context.WithoutCancel(t.Context()), id, "cleanup")
			}
		})
		insts := make([]store.Instance, len(ids))
		eventually(t, "listening GitLab VMs", func() bool {
			for idx, id := range ids {
				i, ok := s.fleet.Instance(id)
				if !ok || !i.Listening || i.State != api.InstanceAssigned {
					return false
				}
				insts[idx] = i
			}
			return true
		})
		return insts
	}

	t.Run("connection opened after takeover planned", func(t *testing.T) {
		i := newVMs(t, "taking-over", 1)[0]
		s.gitlab.mu.Lock()
		s.gitlab.conns[i.ID]++
		s.gitlab.groupConns[i.Group]++
		s.gitlab.mu.Unlock()
		defer s.gitlab.hangUp(i.ID, i.Group)
		err := s.gitlab.takeOver(t.Context(), auth.Identity{Name: "runner", Role: api.RoleGitLab}, i.Group, []string{i.ID})
		if !httpjson.IsCode(err, api.CodeConflict) {
			t.Fatalf("takeover with open connection: %v", err)
		}
		if got, ok := s.fleet.Instance(i.ID); !ok || got.State != api.InstanceAssigned {
			t.Fatal("takeover interrupted an active VM")
		}
	})

	t.Run("still silent ends VM", func(t *testing.T) {
		inst := newVMs(t, "sil-end", 1)[0]
		late := s.gitlab.started.Add(gitlabSilence + time.Minute)
		// A concurrent upkeep pass can hold the lock during the recheck.
		// Retry at the same simulated time, without extending the silence.
		actions := []upkeepAction{{kind: actSilence, inst: inst}}
		eventually(t, "a still-silent VM to end", func() bool {
			if err := s.gitlab.applyUpkeep(t.Context(), actions, late); err != nil {
				t.Fatal(err)
			}
			got, ok := s.fleet.Instance(inst.ID)
			if ok && got.State == api.InstanceAssigned {
				return false
			}
			if ok && (got.State != api.InstanceEnding || !strings.Contains(got.Reason, "gitlab-runner")) {
				t.Fatalf("still-silent VM = %+v, want ending for silence", got)
			}
			return true
		})
	})

	t.Run("direct heartbeat refresh between guard and EndIf preserves VM", func(t *testing.T) {
		inst := newVMs(t, "sil-hb-direct", 1)[0]
		late := s.gitlab.started.Add(gitlabSilence + time.Minute)
		beforeEnd := func() {
			s.gitlab.mu.Lock()
			s.gitlab.heard["sil-hb-direct"] = late
			s.gitlab.mu.Unlock()
		}
		if err := s.gitlab.applyUpkeepWith(t.Context(), []upkeepAction{{kind: actSilence, inst: inst}}, late, beforeEnd); err != nil {
			t.Fatal(err)
		}
		if got, ok := s.fleet.Instance(inst.ID); !ok || got.State != api.InstanceAssigned {
			t.Fatalf("VM ended despite heartbeat refresh in lock window: %+v (ok=%t)", got, ok)
		}
	})

	t.Run("HTTP list heartbeat between guard and EndIf preserves VM via generation", func(t *testing.T) {
		inst := newVMs(t, "sil-hb-http", 1)[0]
		// Even when upkeep runs with a synthetic future timestamp ahead of time.Now(),
		// the generation bump from list() must prevent ending the recovered VM.
		late := s.gitlab.started.Add(gitlabSilence + time.Minute)
		beforeEnd := func() {
			if got := gitlabList(t, client, "sil-hb-http"); len(got) != 1 {
				t.Errorf("gitlabList = %+v, want 1 VM", got)
			}
		}
		if err := s.gitlab.applyUpkeepWith(t.Context(), []upkeepAction{{kind: actSilence, inst: inst}}, late, beforeEnd); err != nil {
			t.Fatal(err)
		}
		if got, ok := s.fleet.Instance(inst.ID); !ok || got.State != api.InstanceAssigned {
			t.Fatalf("VM ended despite HTTP list heartbeat in lock window: %+v (ok=%t)", got, ok)
		}
	})

	t.Run("same VM SSH conn between guard and EndIf preserves VM", func(t *testing.T) {
		inst := newVMs(t, "sil-ssh-self", 1)[0]
		late := s.gitlab.started.Add(gitlabSilence + time.Minute)
		beforeEnd := func() {
			s.gitlab.mu.Lock()
			s.gitlab.conns[inst.ID] = 1
			s.gitlab.groupConns["sil-ssh-self"] = 1
			s.gitlab.mu.Unlock()
		}
		t.Cleanup(func() {
			s.gitlab.mu.Lock()
			delete(s.gitlab.conns, inst.ID)
			delete(s.gitlab.groupConns, "sil-ssh-self")
			s.gitlab.mu.Unlock()
		})
		if err := s.gitlab.applyUpkeepWith(t.Context(), []upkeepAction{{kind: actSilence, inst: inst}}, late, beforeEnd); err != nil {
			t.Fatal(err)
		}
		if got, ok := s.fleet.Instance(inst.ID); !ok || got.State != api.InstanceAssigned {
			t.Fatalf("VM ended despite own SSH conn in lock window: %+v (ok=%t)", got, ok)
		}
	})

	t.Run("sibling VM SSH conn in group between guard and EndIf preserves VM", func(t *testing.T) {
		vms := newVMs(t, "sil-ssh-group", 2)
		late := s.gitlab.started.Add(gitlabSilence + time.Minute)
		beforeEnd := func() {
			s.gitlab.mu.Lock()
			s.gitlab.conns[vms[1].ID] = 1
			s.gitlab.groupConns["sil-ssh-group"] = 1
			s.gitlab.mu.Unlock()
		}
		t.Cleanup(func() {
			s.gitlab.mu.Lock()
			delete(s.gitlab.conns, vms[1].ID)
			delete(s.gitlab.groupConns, "sil-ssh-group")
			s.gitlab.mu.Unlock()
		})
		if err := s.gitlab.applyUpkeepWith(t.Context(), []upkeepAction{{kind: actSilence, inst: vms[0]}}, late, beforeEnd); err != nil {
			t.Fatal(err)
		}
		if got, ok := s.fleet.Instance(vms[0].ID); !ok || got.State != api.InstanceAssigned {
			t.Fatalf("VM ended despite sibling SSH conn in lock window: %+v (ok=%t)", got, ok)
		}
	})

	t.Run("contended gitlabPart lock defers silence end without blocking", func(t *testing.T) {
		inst := newVMs(t, "sil-contended", 1)[0]
		late := s.gitlab.started.Add(gitlabSilence + time.Minute)
		locked := false
		beforeEnd := func() {
			s.gitlab.mu.Lock()
			locked = true
		}
		done := make(chan error, 1)
		go func() {
			done <- s.gitlab.applyUpkeepWith(t.Context(), []upkeepAction{{kind: actSilence, inst: inst}}, late, beforeEnd)
		}()
		select {
		case err := <-done:
			if locked {
				s.gitlab.mu.Unlock()
			}
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			if locked {
				s.gitlab.mu.Unlock()
			}
			t.Fatal("EndIf blocked waiting for p.mu")
		}
		if got, ok := s.fleet.Instance(inst.ID); !ok || got.State != api.InstanceAssigned {
			t.Fatalf("VM ended while p.mu was contended: %+v (ok=%t)", got, ok)
		}
	})

	t.Run("pause recheck preserves VM gaining SSH conn in lock window", func(t *testing.T) {
		inst := newVMs(t, "pause-conn", 1)[0]
		// Plan from a paused snapshot. A live pause before the connection
		// arrives would let the server's own upkeep end this idle VM first.
		now := time.Now()
		actions := s.gitlab.planUpkeep([]store.Instance{inst}, true, now, now)
		if len(actions) != 1 || actions[0].kind != actPaused {
			t.Fatalf("planned actions = %+v, want single actPaused", actions)
		}
		beforeEnd := func() {
			s.gitlab.mu.Lock()
			s.gitlab.conns[inst.ID] = 1
			s.gitlab.groupConns["pause-conn"] = 1
			s.gitlab.mu.Unlock()
			if err := s.fleet.Pause(t.Context(), &api.Pause{Reason: "maint"}); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() {
			_ = s.fleet.Pause(context.WithoutCancel(t.Context()), nil)
			s.gitlab.mu.Lock()
			delete(s.gitlab.conns, inst.ID)
			delete(s.gitlab.groupConns, "pause-conn")
			s.gitlab.mu.Unlock()
		})
		if err := s.gitlab.applyUpkeepWith(t.Context(), actions, now, beforeEnd); err != nil {
			t.Fatal(err)
		}
		if s.fleet.Paused() == nil {
			t.Fatal("did not exercise the recheck with a live pause")
		}
		if got, ok := s.fleet.Instance(inst.ID); !ok || got.State != api.InstanceAssigned {
			t.Fatalf("VM ended despite SSH conn gained before EndIfPaused: %+v (ok=%t)", got, ok)
		}
	})

	t.Run("restart resets silence window and drain does not interrupt GitLab VM", func(t *testing.T) {
		inst := newVMs(t, "sil-restart", 1)[0]
		s.gitlab.mu.Lock()
		clear(s.gitlab.heard)
		clear(s.gitlab.heardGen)
		s.gitlab.started = time.Now()
		s.gitlab.mu.Unlock()
		// Drain the machine: GitLab VM must keep waiting safely through restart window.
		mID := s.fleet.Machines()[0].ID
		if _, err := s.fleet.UpdateAgent(t.Context(), mID, func(a *store.Agent) error { a.Drained = true; return nil }); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = s.fleet.UpdateAgent(context.WithoutCancel(t.Context()), mID, func(a *store.Agent) error { a.Drained = false; return nil })
		})
		if err := s.gitlab.upkeep(t.Context(), s.gitlab.started.Add(gitlabSilence-time.Second)); err != nil {
			t.Fatal(err)
		}
		if got, ok := s.fleet.Instance(inst.ID); !ok || got.State != api.InstanceAssigned {
			t.Fatalf("VM ended before silence elapsed after restart: %+v (ok=%t)", got, ok)
		}
		if err := s.gitlab.upkeep(t.Context(), s.gitlab.started.Add(gitlabSilence+time.Second)); err != nil {
			t.Fatal(err)
		}
		if got, ok := s.fleet.Instance(inst.ID); ok && got.State != api.InstanceEnding {
			t.Fatalf("VM survived genuine silence after restart: %+v", got)
		}
	})

	t.Run("concurrent heartbeat SSH and upkeep race stress", func(t *testing.T) {
		g, err := gitlabPlugin(s, "sil-race")
		if err != nil {
			t.Fatal(err)
		}
		if n, err := g.Increase(t.Context(), 2); n != 2 || err != nil {
			t.Fatalf("Increase = (%d, %v)", n, err)
		}
		ids := gitlabUsable(t, g, 2)
		var wg sync.WaitGroup
		stop := make(chan struct{})
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					_ = gitlabList(t, client, "sil-race")
				}
			}
		})
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					conn := gitlabDial(t, g, ids[0])
					conn.Close()
				}
			}
		})
		for range 20 {
			_ = s.gitlab.upkeep(t.Context(), time.Now())
		}
		close(stop)
		wg.Wait()
		if got := gitlabUsable(t, g, 2); len(got) != 2 {
			t.Fatalf("healthy VMs lost during concurrent upkeep: %v", got)
		}
		_ = g.Shutdown(t.Context())
		eventually(t, "all race VMs destroyed", func() bool { return v.Count() == 0 })
	})
}
