package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitlab.com/gitlab-org/fleeting/fleeting/connector"
	"gitlab.com/gitlab-org/fleeting/fleeting/provider"

	"github.com/Aero123421/runherd/internal/agent"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/gitlab"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/vm/vmtest"
)

// startGitLabWithGuest starts a server, agent, and SSH listener whose fake guest
// helper invokes onAssign once a GitLab assignment arrives, allowing tests to
// simulate SSH setup stalls or failures without modifying gitlab_test.go.
func startGitLabWithGuest(t *testing.T, onAssign func(ctx context.Context, v *gitlabVMs, c *httpjson.Client, b api.Bootstrap, a api.GitLabAssignment), edit ...func(*config.Server)) (*testServer, *gitlabVMs) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	guest, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	v := &gitlabVMs{Backend: &vmtest.Backend{Dir: t.TempDir(), Guest: guest}, keys: map[string]bool{}}
	ctx, stop := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	port := gitlabPort
	gitlabPort = l.Addr().(*net.TCPAddr).Port
	t.Cleanup(func() {
		gitlabPort = port
		stop()
		l.Close()
		wg.Wait()
		vms, _ := v.List(context.Background())
		for _, vm := range vms {
			_ = v.Destroy(context.Background(), vm.ID)
		}
	})
	s := startServer(t, edit...)

	facts := func(ctx context.Context) (api.Facts, error) {
		f, err := v.Probe(ctx)
		return api.Facts{Hostname: "one", Platform: api.HostPlatform(), Backends: []api.BackendFacts{f}}, err
	}
	f, _ := facts(t.Context())
	a, err := agent.New(ctx, agent.Options{
		Link: s.machine("one", f), VMDir: t.TempDir(), Backend: v.Backend, Facts: facts, Log: s.log,
		GuestBinary: func(api.Platform) (string, error) { return guest, nil },
		State: func() api.AgentState {
			return api.AgentState{Accepting: true, Room: api.Resources{CPU: 64, MemoryMiB: 256 << 10, DiskGiB: 5000}, CPURatio: 1}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	wg.Go(func() { _ = a.Run(ctx) })
	wg.Go(func() { v.serve(t, l) })
	wg.Go(func() {
		var guests sync.WaitGroup
		defer guests.Wait()
		seen := map[string]bool{}
		for ; ctx.Err() == nil; time.Sleep(10 * time.Millisecond) {
			files, _ := filepath.Glob(filepath.Join(v.Dir, "*", "bootstrap.json"))
			for _, file := range files {
				var b api.Bootstrap
				text, _ := os.ReadFile(file)
				if seen[file] || json.Unmarshal(text, &b) != nil {
					continue
				}
				seen[file] = true
				guests.Go(func() {
					c := &httpjson.Client{HTTP: http.DefaultClient, Base: b.AgentURL, Token: b.Token}
					_, err := c.Do(ctx, http.MethodPost, "/guest/v1/hello", api.HelloRequest{Platform: api.Platform{OS: api.Linux, Arch: api.X64}}, nil)
					for err == nil && ctx.Err() == nil {
						var ga api.GuestAssignment
						var got bool
						if got, err = c.Do(ctx, http.MethodGet, "/guest/v1/assignment", nil, &ga); got && ga.Assignment.GitLab != nil {
							onAssign(ctx, v, c, b, *ga.Assignment.GitLab)
							return
						}
					}
				})
			}
		}
	})
	eventually(t, "the machine", s.room)
	return s, v
}

func pluginStates(t *testing.T, g *gitlab.InstanceGroup) map[string]provider.State {
	t.Helper()
	got := map[string]provider.State{}
	if err := g.Update(t.Context(), func(id string, st provider.State) { got[id] = st }); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestGitLabReadinessTimeoutIndependentOfHeartbeat(t *testing.T) {
	assigned := make(chan struct{}, 1)
	s, v := startGitLabWithGuest(t, func(_ context.Context, _ *gitlabVMs, _ *httpjson.Client, _ api.Bootstrap, _ api.GitLabAssignment) {
		select {
		case assigned <- struct{}{}:
		default:
		}
		// Simulate an older/stuck guest that never calls /guest/v1/listening or /guest/v1/exited.
	})
	g, err := gitlabPlugin(s, "g")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := g.Increase(t.Context(), 1); n != 1 || err != nil {
		t.Fatalf("Increase = (%d, %v), want (1, nil)", n, err)
	}
	select {
	case <-assigned:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for guest assignment")
	}
	var vmID string
	eventually(t, "assigned non-listening VM", func() bool {
		vms := s.gitlab.vms("g")
		if len(vms) != 1 || vms[0].State != api.InstanceAssigned || vms[0].Listening {
			return false
		}
		vmID = vms[0].ID
		return true
	})

	// Runner listing refreshes p.heard["g"] continuously even though the VM never listens.
	if st := pluginStates(t, g); st[vmID] != provider.StateCreating {
		t.Fatalf("plugin state = %v, want creating", st[vmID])
	}
	inst, _ := s.fleet.Instance(vmID)
	if err := s.gitlab.upkeep(t.Context(), inst.AssignedAt.Add(gitlabReadyTimeout-5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.fleet.Instance(vmID); got.State != api.InstanceAssigned {
		t.Fatalf("VM ended early: %+v", got)
	}

	// Refresh heartbeat right before readiness timeout expires.
	_ = pluginStates(t, g)
	s.gitlab.mu.Lock()
	heardAt := s.gitlab.heard["g"]
	s.gitlab.mu.Unlock()
	if heardAt.IsZero() {
		t.Fatal("expected list() to refresh heard[g]")
	}

	if err := s.gitlab.upkeep(t.Context(), inst.AssignedAt.Add(gitlabReadyTimeout+time.Second)); err != nil {
		t.Fatal(err)
	}
	if got, ok := s.fleet.Instance(vmID); ok {
		if got.State != api.InstanceEnding || !strings.Contains(got.Reason, "SSH server") {
			t.Fatalf("timed-out VM = %+v, want ending with SSH readiness reason", got)
		}
		if st, exists := pluginStates(t, g)[vmID]; exists && st != provider.StateDeleting {
			t.Fatalf("plugin state after timeout = %v, want deleting", st)
		}
	} else {
		stored, err := s.db.Instance(t.Context(), vmID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.State != api.InstanceGone || !strings.Contains(stored.Reason, "SSH server") {
			t.Fatalf("timed-out stored VM = %+v, want gone with SSH readiness reason", stored)
		}
	}
	eventually(t, "VM destruction", func() bool { return v.Count() == 0 })
}

func TestGitLabReadinessTimeoutKeepsReadyAndBusyVMs(t *testing.T) {
	var count atomic.Int32
	var stuckID string
	var mu sync.Mutex
	s, v := startGitLabWithGuest(t, func(ctx context.Context, v *gitlabVMs, c *httpjson.Client, b api.Bootstrap, a api.GitLabAssignment) {
		if count.Add(1) == 3 {
			mu.Lock()
			stuckID = b.Instance
			mu.Unlock()
			return // never listens
		}
		v.mu.Lock()
		v.keys[a.AuthorizedKey] = true
		v.mu.Unlock()
		_, _ = c.Do(ctx, http.MethodPost, "/guest/v1/listening", nil, nil)
	})
	g, err := gitlabPlugin(s, "g")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := g.Increase(t.Context(), 3); n != 3 || err != nil {
		t.Fatalf("Increase = (%d, %v), want (3, nil)", n, err)
	}
	usable := gitlabUsable(t, g, 2)
	var stuck string
	eventually(t, "stuck VM assigned", func() bool {
		mu.Lock()
		stuck = stuckID
		mu.Unlock()
		if stuck == "" {
			return false
		}
		i, ok := s.fleet.Instance(stuck)
		return ok && i.State == api.InstanceAssigned && !i.Listening
	})
	conn := gitlabDial(t, g, usable[0])
	stuckInst, _ := s.fleet.Instance(stuck)
	// Well past gitlabReadyTimeout, still within gitlabSilence.
	if err := s.gitlab.upkeep(t.Context(), stuckInst.AssignedAt.Add(gitlabReadyTimeout+time.Minute)); err != nil {
		t.Fatal(err)
	}
	if i, ok := s.fleet.Instance(stuck); ok && i.State != api.InstanceEnding {
		t.Fatalf("stuck VM stayed %s", i.State)
	}
	for _, id := range usable {
		i, ok := s.fleet.Instance(id)
		if !ok || i.State == api.InstanceEnding || !i.Listening {
			t.Fatalf("healthy VM %s was interrupted: %+v (ok=%t)", id, i, ok)
		}
	}
	if err := conn.Run(t.Context(), connector.RunOptions{Command: "true"}); err != nil {
		t.Fatalf("busy VM command failed after upkeep: %v", err)
	}
	eventually(t, "only stuck VM destroyed", func() bool { return v.Count() == 2 })
	_ = g.Shutdown(t.Context())
	eventually(t, "all VMs destroyed", func() bool { return v.Count() == 0 })
}

func TestGitLabReadinessWarmRestartPendingAndReady(t *testing.T) {
	t.Run("warm VM uses fresh readiness tracking", func(t *testing.T) {
		s, _ := startGitLabWithGuest(t, func(_ context.Context, _ *gitlabVMs, _ *httpjson.Client, _ api.Bootstrap, _ api.GitLabAssignment) {})
		now := time.Now()
		warm := store.Instance{
			ID: "ins-warm-1", Purpose: api.PurposeGitLab, Group: "g", Size: "runherd-linux",
			Platform: api.Platform{OS: api.Linux, Arch: api.X64},
			State:    api.InstanceReady, CreatedAt: now.Add(-15 * time.Minute), ReadyAt: now.Add(-10 * time.Minute),
			AgentID: s.fleet.Machines()[0].ID,
		}
		s.gitlab.mu.Lock()
		defer s.gitlab.mu.Unlock()
		if s.gitlab.notListeningLong(warm, now) {
			t.Fatal("freshly seen InstanceReady warm VM with stale ReadyAt timed out immediately")
		}
		if s.gitlab.notListeningLong(warm, now.Add(gitlabReadyTimeout-time.Second)) {
			t.Fatal("InstanceReady VM timed out before gitlabReadyTimeout")
		}
		if !s.gitlab.notListeningLong(warm, now.Add(gitlabReadyTimeout+time.Second)) {
			t.Fatal("InstanceReady VM stuck past gitlabReadyTimeout did not time out")
		}
	})

	t.Run("restart clamps old AssignedAt and pending VM never times out", func(t *testing.T) {
		s, _ := startGitLabWithGuest(t, func(_ context.Context, _ *gitlabVMs, _ *httpjson.Client, _ api.Bootstrap, _ api.GitLabAssignment) {})
		if err := s.gitlab.upkeep(t.Context(), s.gitlab.started); err != nil {
			t.Fatal(err)
		}
		// Simulated pre-restart assigned VM with stale AssignedAt.
		oldAssigned := store.Instance{
			ID: "ins-old", Purpose: api.PurposeGitLab, Group: "g",
			State: api.InstanceAssigned, AssignedAt: s.gitlab.started.Add(-10 * time.Minute),
		}
		s.gitlab.mu.Lock()
		earlyTimeout := s.gitlab.notListeningLong(oldAssigned, s.gitlab.started.Add(time.Second))
		lateTimeout := s.gitlab.notListeningLong(oldAssigned, s.gitlab.started.Add(gitlabReadyTimeout+time.Second))
		s.gitlab.mu.Unlock()
		if earlyTimeout {
			t.Fatal("pre-restart VM timed out immediately on startup")
		}
		if !lateTimeout {
			t.Fatal("pre-restart non-listening VM did not time out after gitlabReadyTimeout from start")
		}

		// Pending VM waiting for capacity must not time out even past gitlabReadyTimeout.
		if _, err := s.fleet.UpdateAgent(t.Context(), s.fleet.Machines()[0].ID, func(a *store.Agent) error { a.Drained = true; return nil }); err != nil {
			t.Fatal(err)
		}
		c := s.person(api.RoleGitLab)
		out := gitlabAsk(t, c, api.GitLabInstancesRequest{Group: "g", Count: 1, AuthorizedKey: gitlabKey(t)}, "")
		if err := s.gitlab.upkeep(t.Context(), time.Now().Add(gitlabReadyTimeout+time.Minute)); err != nil {
			t.Fatal(err)
		}
		got, ok := s.fleet.Instance(out[0].ID)
		if !ok || got.State != api.InstancePending {
			t.Fatalf("pending VM = %+v (ok=%t), want pending", got, ok)
		}
	})
}

func TestGitLabGuestSetupFailureEndsPromptly(t *testing.T) {
	var failFirst atomic.Bool
	failFirst.Store(true)
	s, v := startGitLabWithGuest(t, func(ctx context.Context, v *gitlabVMs, c *httpjson.Client, _ api.Bootstrap, a api.GitLabAssignment) {
		if failFirst.CompareAndSwap(true, false) {
			// Matches internal/guest/gitlab.go reportGitLabFailure.
			_, _ = c.Do(ctx, http.MethodPost, "/guest/v1/exited", api.RunnerExitedRequest{
				ExitCode: 1, Output: "start the SSH server: exit status 1",
			}, nil)
			return
		}
		v.mu.Lock()
		v.keys[a.AuthorizedKey] = true
		v.mu.Unlock()
		_, _ = c.Do(ctx, http.MethodPost, "/guest/v1/listening", nil, nil)
	}, func(c *config.Server) { c.GitLab.MaxVMs = 1 })

	g, err := gitlabPlugin(s, "g")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := g.Increase(t.Context(), 1); n != 1 || err != nil {
		t.Fatalf("Increase = (%d, %v), want (1, nil)", n, err)
	}
	// First VM fails immediately — must be cleaned up promptly, well before gitlabReadyTimeout.
	eventually(t, "failed VM ended and destroyed", func() bool { return v.Count() == 0 && len(s.gitlab.vms("g")) == 0 })
	// Plugin update clears it from gitlab-runner.
	_ = pluginStates(t, g)

	// MaxVMs capacity is freed immediately so another VM can be requested.
	if got := gitlabList(t, s.person(api.RoleGitLab), "g"); len(got) != 0 {
		t.Fatalf("failed VM still listed: %+v", got)
	}
	if n, err := g.Increase(t.Context(), 1); n != 1 || err != nil {
		t.Fatalf("replacement Increase = (%d, %v), want (1, nil)", n, err)
	}
	if got := s.gitlab.vms("g"); len(got) != 1 || got[0].State == api.InstanceEnding {
		t.Fatalf("replacement VM = %+v, want 1 live VM", got)
	}
}

func TestGitLabUpkeepRacesPreserveHealthyVMs(t *testing.T) {
	s, _ := startGitLabWithGuest(t, func(_ context.Context, _ *gitlabVMs, _ *httpjson.Client, _ api.Bootstrap, _ api.GitLabAssignment) {})

	newAssigned := func(t *testing.T, group string) (string, store.Instance) {
		t.Helper()
		out := gitlabAsk(t, s.person(api.RoleGitLab), api.GitLabInstancesRequest{
			Group: group, Count: 1, AuthorizedKey: gitlabKey(t),
		}, "")
		vmID := out[0].ID
		var inst store.Instance
		eventually(t, "assigned VM", func() bool {
			i, ok := s.fleet.Instance(vmID)
			if !ok || i.State != api.InstanceAssigned || i.AssignedAt.IsZero() {
				return false
			}
			inst = i
			return true
		})
		t.Cleanup(func() { _ = s.fleet.End(context.WithoutCancel(t.Context()), vmID, "cleanup") })
		return vmID, inst
	}

	t.Run("readiness timeout does not end VM that became listening", func(t *testing.T) {
		vmID, inst := newAssigned(t, "det-listen")
		deadline := inst.AssignedAt.Add(gitlabReadyTimeout + time.Second)
		actions := s.gitlab.planUpkeep([]store.Instance{inst}, false, deadline, time.Now())
		if len(actions) != 1 || actions[0].kind != actNotListening {
			t.Fatalf("planned actions = %+v, want single actNotListening", actions)
		}
		// Simulate /guest/v1/listening winning after snapshot and before apply.
		if err := s.fleet.Update(t.Context(), vmID, func(i *store.Instance) { i.Listening = true }); err != nil {
			t.Fatal(err)
		}
		if err := s.gitlab.applyUpkeep(t.Context(), actions, deadline); err != nil {
			t.Fatal(err)
		}
		got, ok := s.fleet.Instance(vmID)
		if !ok || got.State != api.InstanceAssigned || !got.Listening || strings.Contains(got.Reason, "SSH server") {
			t.Fatalf("listening VM was ended by stale readiness timeout: %+v (ok=%t)", got, ok)
		}
	})

	t.Run("readiness timeout does not end VM that started", func(t *testing.T) {
		vmID, inst := newAssigned(t, "det-started")
		deadline := inst.AssignedAt.Add(gitlabReadyTimeout + time.Second)
		actions := s.gitlab.planUpkeep([]store.Instance{inst}, false, deadline, time.Now())
		if len(actions) != 1 || actions[0].kind != actNotListening {
			t.Fatalf("planned actions = %+v, want single actNotListening", actions)
		}
		if err := s.fleet.Started(t.Context(), vmID, ""); err != nil {
			t.Fatal(err)
		}
		if err := s.gitlab.applyUpkeep(t.Context(), actions, deadline); err != nil {
			t.Fatal(err)
		}
		got, ok := s.fleet.Instance(vmID)
		if !ok || got.State != api.InstanceRunning || got.StartedAt.IsZero() || strings.Contains(got.Reason, "SSH server") {
			t.Fatalf("started VM was ended by stale readiness timeout: %+v (ok=%t)", got, ok)
		}
	})

	t.Run("readiness timeout does not end VM reassigned from Ready", func(t *testing.T) {
		vmID, ready := newAssigned(t, "det-phase")
		// Plan against the earlier Ready snapshot. The real VM has already
		// moved on to Assigned, as it would between planning and applying.
		ready.State, ready.AssignedAt = api.InstanceReady, time.Time{}
		ready.Listening, ready.StartedAt = false, time.Time{}
		ready.Assignment = nil
		now := s.gitlab.started.Add(gitlabReadyTimeout + time.Minute)
		s.gitlab.mu.Lock()
		s.gitlab.readySeen[vmID] = s.gitlab.started
		s.gitlab.mu.Unlock()
		actions := s.gitlab.planUpkeep([]store.Instance{ready}, false, now, time.Now())
		if len(actions) != 1 || actions[0].kind != actNotListening {
			t.Fatalf("planned actions = %+v, want single actNotListening", actions)
		}
		if err := s.gitlab.applyUpkeep(t.Context(), actions, now); err != nil {
			t.Fatal(err)
		}
		got, ok := s.fleet.Instance(vmID)
		if !ok || got.State != api.InstanceAssigned || got.AssignedAt.IsZero() || strings.Contains(got.Reason, "SSH server") {
			t.Fatalf("newly assigned VM was ended by stale Ready timeout: %+v (ok=%t)", got, ok)
		}
	})

	t.Run("paused upkeep respects unpause and Started after snapshot", func(t *testing.T) {
		vmID, inst := newAssigned(t, "det-pause")
		t.Cleanup(func() { _ = s.fleet.Pause(context.WithoutCancel(t.Context()), nil) })
		if err := s.fleet.Pause(t.Context(), &api.Pause{Reason: "maintenance"}); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		actions := s.gitlab.planUpkeep([]store.Instance{inst}, true, now, now)
		if len(actions) != 1 || actions[0].kind != actPaused {
			t.Fatalf("planned actions = %+v, want single actPaused", actions)
		}
		if err := s.fleet.Pause(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		if err := s.gitlab.applyUpkeep(t.Context(), actions, now); err != nil {
			t.Fatal(err)
		}
		if got, ok := s.fleet.Instance(vmID); !ok || got.State != api.InstanceAssigned {
			t.Fatalf("VM ended after unpause: %+v (ok=%t)", got, ok)
		}

		// Pause again, plan actPaused, then start VM before apply.
		if err := s.fleet.Pause(t.Context(), &api.Pause{Reason: "maintenance"}); err != nil {
			t.Fatal(err)
		}
		actions = s.gitlab.planUpkeep([]store.Instance{inst}, true, now, now)
		if len(actions) != 1 || actions[0].kind != actPaused {
			t.Fatalf("planned actions = %+v, want single actPaused", actions)
		}
		if err := s.fleet.Started(t.Context(), vmID, ""); err != nil {
			t.Fatal(err)
		}
		if err := s.gitlab.applyUpkeep(t.Context(), actions, now); err != nil {
			t.Fatal(err)
		}
		if got, ok := s.fleet.Instance(vmID); !ok || got.State != api.InstanceRunning {
			t.Fatalf("started VM ended by paused upkeep: %+v (ok=%t)", got, ok)
		}
	})

	t.Run("silence upkeep respects heartbeat refreshed after snapshot", func(t *testing.T) {
		vmID, inst := newAssigned(t, "det-silence")
		late := s.gitlab.started.Add(gitlabSilence + time.Minute)
		actions := s.gitlab.planUpkeep([]store.Instance{inst}, false, late, time.Now())
		if len(actions) != 1 || actions[0].kind != actSilence {
			t.Fatalf("planned actions = %+v, want single actSilence", actions)
		}
		s.gitlab.mu.Lock()
		s.gitlab.heard["det-silence"] = late
		s.gitlab.mu.Unlock()
		if err := s.gitlab.applyUpkeep(t.Context(), actions, late); err != nil {
			t.Fatal(err)
		}
		if got, ok := s.fleet.Instance(vmID); !ok || got.State == api.InstanceEnding {
			t.Fatalf("VM ended despite refreshed heartbeat: %+v (ok=%t)", got, ok)
		}
	})

	t.Run("silence upkeep respects dial started after snapshot", func(t *testing.T) {
		out := gitlabAsk(t, s.person(api.RoleGitLab), api.GitLabInstancesRequest{
			Group: "det-silence-dial", Count: 2, AuthorizedKey: gitlabKey(t),
		}, "")
		vm1, vm2 := out[0].ID, out[1].ID
		t.Cleanup(func() {
			_ = s.fleet.End(context.WithoutCancel(t.Context()), vm1, "cleanup")
			_ = s.fleet.End(context.WithoutCancel(t.Context()), vm2, "cleanup")
		})
		var inst1, inst2 store.Instance
		eventually(t, "two assigned VMs", func() bool {
			i1, ok1 := s.fleet.Instance(vm1)
			i2, ok2 := s.fleet.Instance(vm2)
			if !ok1 || !ok2 || i1.State != api.InstanceAssigned || i2.State != api.InstanceAssigned {
				return false
			}
			inst1, inst2 = i1, i2
			return true
		})
		late := s.gitlab.started.Add(gitlabSilence + time.Minute)
		actions := s.gitlab.planUpkeep([]store.Instance{inst1, inst2}, false, late, time.Now())
		if len(actions) != 2 || actions[0].kind != actSilence || actions[1].kind != actSilence {
			t.Fatalf("planned actions = %+v, want two actSilence", actions)
		}
		// Simulate dial() incrementing conn counters for vm1 between plan and apply.
		s.gitlab.mu.Lock()
		s.gitlab.conns[vm1] = 1
		s.gitlab.groupConns["det-silence-dial"] = 1
		s.gitlab.mu.Unlock()
		t.Cleanup(func() {
			s.gitlab.mu.Lock()
			delete(s.gitlab.conns, vm1)
			delete(s.gitlab.groupConns, "det-silence-dial")
			s.gitlab.mu.Unlock()
		})
		if err := s.gitlab.applyUpkeep(t.Context(), actions, late); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{vm1, vm2} {
			if got, ok := s.fleet.Instance(id); !ok || got.State == api.InstanceEnding {
				t.Fatalf("VM %s ended despite active dial in group: %+v (ok=%t)", id, got, ok)
			}
		}
	})

	t.Run("concurrent upkeep stress stays race-free", func(t *testing.T) {
		key := gitlabKey(t)
		for range 10 {
			out := gitlabAsk(t, s.person(api.RoleGitLab), api.GitLabInstancesRequest{
				Group: "race-listen", Count: 1, AuthorizedKey: key,
			}, "")
			vmID := out[0].ID
			var inst store.Instance
			eventually(t, "assigned VM", func() bool {
				i, ok := s.fleet.Instance(vmID)
				if !ok || i.State != api.InstanceAssigned || i.AssignedAt.IsZero() {
					return false
				}
				inst = i
				return true
			})
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(3)
			go func() {
				defer wg.Done()
				<-start
				_ = s.gitlab.upkeep(t.Context(), inst.AssignedAt.Add(gitlabReadyTimeout+time.Second))
			}()
			go func() {
				defer wg.Done()
				<-start
				_ = s.fleet.Update(t.Context(), vmID, func(i *store.Instance) { i.Listening = true })
			}()
			go func() {
				defer wg.Done()
				<-start
				_ = s.fleet.Started(t.Context(), vmID, "")
			}()
			close(start)
			wg.Wait()
			_ = s.fleet.End(t.Context(), vmID, "cleanup")
		}
	})
}

func TestGitLabSSHRejectsBeforeUpgradeAndPoolLockNotHeld(t *testing.T) {
	s, v := startGitLabWithGuest(t, func(ctx context.Context, v *gitlabVMs, c *httpjson.Client, _ api.Bootstrap, a api.GitLabAssignment) {
		v.mu.Lock()
		v.keys[a.AuthorizedKey] = true
		v.mu.Unlock()
		_, _ = c.Do(ctx, http.MethodPost, "/guest/v1/listening", nil, nil)
	})
	g, err := gitlabPlugin(s, "g")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := g.Increase(t.Context(), 1); n != 1 || err != nil {
		t.Fatalf("Increase = (%d, %v), want (1, nil)", n, err)
	}
	usable := gitlabUsable(t, g, 1)

	// Missing Upgrade header must fail with HTTP 400 before marking VM started.
	client := s.person(api.RoleGitLab)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, client.Base+"/api/v1/gitlab/instances/"+usable[0]+"/ssh", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+client.Token.Reveal())
	resp, err := client.HTTP.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("SSH without Upgrade = %d, want 400", resp.StatusCode)
	}
	if inst, ok := s.fleet.Instance(usable[0]); !ok || !inst.StartedAt.IsZero() {
		t.Fatalf("SSH without Upgrade marked VM started: %+v (ok=%t)", inst, ok)
	}

	// Pool lock must stay free across upkeep's EndIf/Assign fleet calls.
	// Holding p.mu while applyUpkeep executes would deadlock if p.mu were
	// acquired around fleet/DB I/O.
	inst, _ := s.fleet.Instance(usable[0])
	s.gitlab.mu.Lock()
	done := make(chan error, 1)
	go func() {
		done <- s.gitlab.applyUpkeep(t.Context(), []upkeepAction{{kind: actNotListening, inst: inst}}, s.gitlab.started.Add(gitlabReadyTimeout+time.Minute))
	}()
	select {
	case err := <-done:
		s.gitlab.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		s.gitlab.mu.Unlock()
		t.Fatal("applyUpkeep blocked waiting for p.mu during fleet/DB I/O")
	}

	// If fleet.Started fails, /ssh must return an HTTP error instead of sending
	// 101 Switching Protocols and dropping the hijacked connection.
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(s.cfg.DataDir, "runherd.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.ExecContext(t.Context(), "CREATE TRIGGER fail_started BEFORE UPDATE ON instances WHEN json_extract(NEW.doc, '$.State') = 'running' BEGIN SELECT RAISE(ABORT, 'started failed'); END"); err != nil {
		t.Fatal(err)
	}
	sshReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, client.Base+"/api/v1/gitlab/instances/"+usable[0]+"/ssh", nil)
	if err != nil {
		t.Fatal(err)
	}
	sshReq.Header.Set("Authorization", "Bearer "+client.Token.Reveal())
	sshReq.Header.Set("Connection", "Upgrade")
	sshReq.Header.Set("Upgrade", api.TunnelProtocol)
	sshResp, err := client.HTTP.Do(sshReq)
	if err != nil {
		t.Fatal(err)
	}
	sshResp.Body.Close()
	if sshResp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("SSH with failing Started = %d, want 500", sshResp.StatusCode)
	}
	if _, err := raw.ExecContext(t.Context(), "DROP TRIGGER fail_started"); err != nil {
		t.Fatal(err)
	}
	s.gitlab.mu.Lock()
	connsLeft := s.gitlab.conns[usable[0]]
	s.gitlab.mu.Unlock()
	if connsLeft != 0 {
		t.Fatalf("conns leaked after failed Started: %d", connsLeft)
	}

	_ = g.Shutdown(t.Context())
	eventually(t, "all VMs destroyed", func() bool { return v.Count() == 0 })
}

func TestGitLabSSHRejectsHTTP2BeforeStartedAndDial(t *testing.T) {
	s, v := startGitLabWithGuest(t, func(ctx context.Context, v *gitlabVMs, c *httpjson.Client, _ api.Bootstrap, a api.GitLabAssignment) {
		v.mu.Lock()
		v.keys[a.AuthorizedKey] = true
		v.mu.Unlock()
		_, _ = c.Do(ctx, http.MethodPost, "/guest/v1/listening", nil, nil)
	})
	g, err := gitlabPlugin(s, "g")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := g.Increase(t.Context(), 1); n != 1 || err != nil {
		t.Fatalf("Increase = (%d, %v), want (1, nil)", n, err)
	}
	usable := gitlabUsable(t, g, 1)

	client := s.person(api.RoleGitLab)
	for _, tc := range []struct {
		name         string
		proto        string
		major, minor int
	}{
		{"HTTP/2.0", "HTTP/2.0", 2, 0},
		{"HTTP/1.0", "HTTP/1.0", 1, 0},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, client.Base+"/api/v1/gitlab/instances/"+usable[0]+"/ssh", nil)
		req.Proto = tc.proto
		req.ProtoMajor = tc.major
		req.ProtoMinor = tc.minor
		req.SetPathValue("id", usable[0])
		req.Header.Set("Authorization", "Bearer "+client.Token.Reveal())
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", api.TunnelProtocol)
		rec := httptest.NewRecorder()
		s.gitlab.ssh(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "HTTP/1.1") {
			t.Fatalf("%s /ssh = %d %s, want 400 HTTP/1.1 required", tc.name, rec.Code, rec.Body.String())
		}
		if inst, ok := s.fleet.Instance(usable[0]); !ok || !inst.StartedAt.IsZero() || inst.State != api.InstanceAssigned {
			t.Fatalf("%s /ssh marked VM started or changed state: %+v (ok=%t)", tc.name, inst, ok)
		}
		s.gitlab.mu.Lock()
		connsLeft := s.gitlab.conns[usable[0]]
		groupConnsLeft := s.gitlab.groupConns["g"]
		s.gitlab.mu.Unlock()
		if connsLeft != 0 || groupConnsLeft != 0 {
			t.Fatalf("conn counters leaked after %s rejection: vm=%d group=%d", tc.name, connsLeft, groupConnsLeft)
		}
	}

	_ = g.Shutdown(t.Context())
	eventually(t, "all VMs destroyed", func() bool { return v.Count() == 0 })
}
