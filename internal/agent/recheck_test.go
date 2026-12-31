package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/vm"
)

type replaceDirBackend struct {
	*adoptListBackend
	dir string
}

func (b *replaceDirBackend) List(ctx context.Context) ([]vm.State, error) {
	vms, err := b.adoptListBackend.List(ctx)
	if err != nil {
		return nil, err
	}
	if err := os.Rename(b.dir, b.dir+".held"); err != nil {
		return nil, err
	}
	if err := os.WriteFile(b.dir, []byte("placeholder"), 0o600); err != nil {
		return nil, err
	}
	return vms, nil
}

func TestAdoptLiteralVMDirAndReadDirFailure(t *testing.T) {
	writeRunning := func(t *testing.T, name string) (string, *adoptListBackend) {
		t.Helper()
		dir := filepath.Join(t.TempDir(), name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		rec := record{
			Spec:   api.InstanceSpec{ID: "ins-1"},
			Status: api.InstanceStatus{ID: "ins-1", Phase: api.PhaseRunning},
		}
		data, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "ins-1.json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
		return dir, &adoptListBackend{vms: []vm.State{{ID: "ins-1", Running: true}}}
	}

	t.Run("glob metacharacters in VMDir are literal", func(t *testing.T) {
		names := []string{"box", "[box]", "unclosed["}
		if runtime.GOOS != "windows" { // Windows reserves * and ? in file names.
			names = append(names, "a*b?")
		}
		for _, name := range names {
			t.Run(name, func(t *testing.T) {
				dir, b := writeRunning(t, name)
				a := &Agent{
					Options:   Options{Backend: b, VMDir: dir, Log: slog.New(slog.DiscardHandler)},
					instances: map[string]*instance{},
				}
				if err := a.adopt(t.Context()); err != nil {
					t.Fatalf("adopt failed: %v", err)
				}
				if a.VMs() != 1 || len(b.destroyed) != 0 {
					t.Fatalf("VMs=%d destroyed=%v, want 1 and none", a.VMs(), b.destroyed)
				}
			})
		}
	})

	t.Run("ReadDir failure aborts before Destroy", func(t *testing.T) {
		dir, b := writeRunning(t, "box")
		a := &Agent{
			Options:   Options{Backend: &replaceDirBackend{b, dir}, VMDir: dir, Log: slog.New(slog.DiscardHandler)},
			instances: map[string]*instance{},
		}
		err := a.adopt(t.Context())
		if err == nil {
			t.Fatal("expected adopt error when VMDir cannot be enumerated")
		}
		if len(b.destroyed) != 0 {
			t.Fatalf("adopt destroyed VMs on enumeration failure: %v", b.destroyed)
		}
		if _, statErr := os.Stat(filepath.Join(dir+".held", "ins-1.json")); statErr != nil {
			t.Fatalf("original record missing: %v", statErr)
		}
	})
}

func TestAssignmentReceivedBeforeHandOutAndNoReuse(t *testing.T) {
	vmDir := t.TempDir()
	b := &adoptListBackend{vms: []vm.State{{ID: "ins-warm", Running: true}}}
	a := &Agent{
		Options: Options{
			Backend: b, VMDir: vmDir, Log: slog.New(slog.DiscardHandler),
			Facts: func(context.Context) (api.Facts, error) { return api.Facts{}, nil },
			State: func() api.AgentState { return api.AgentState{} },
		},
		wake:      make(chan struct{}, 1),
		instances: map[string]*instance{},
	}
	i := a.newInstance(record{
		Spec:      api.InstanceSpec{ID: "ins-warm", BootSeconds: 60},
		TokenHash: secrets.Hash("tok"),
		Status:    api.InstanceStatus{ID: "ins-warm", Phase: api.PhaseReady},
		CreatedAt: time.Now(),
	})
	a.mu.Lock()
	a.instances[i.Spec.ID] = i
	i.assign(&api.Assignment{MaxSeconds: 120, GitHub: &api.GitHubAssignment{JITConfig: "secret-jit"}})
	a.mu.Unlock()

	if !i.Status.AssignmentReceived || i.Status.Phase != api.PhaseReady || !i.HandedAt.IsZero() {
		t.Fatalf("unexpected pre-handout state: status=%+v handedAt=%v", i.Status, i.HandedAt)
	}
	req, err := a.request(t.Context())
	if err != nil || len(req.Instances) != 1 || !req.Instances[0].AssignmentReceived || req.Instances[0].Phase != api.PhaseReady {
		t.Fatalf("sync request=%+v err=%v, want AssignmentReceived=true and Phase=ready", req.Instances, err)
	}
	if err := a.persist(i, false); err != nil {
		t.Fatalf("persist failed: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(vmDir, "ins-warm.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"assignment_received":true`) || strings.Contains(string(raw), "secret-jit") {
		t.Fatalf("unexpected persisted record: %s", raw)
	}

	// Restart before handOut: AssignmentReceived survives, reassignment is refused, handOut conflicts immediately.
	restarted := &Agent{
		Options:   Options{Backend: b, VMDir: vmDir, Log: slog.New(slog.DiscardHandler)},
		wake:      make(chan struct{}, 1),
		instances: map[string]*instance{},
	}
	if err := restarted.adopt(t.Context()); err != nil {
		t.Fatalf("adopt failed: %v", err)
	}
	ri := restarted.instances["ins-warm"]
	if ri == nil || !ri.Status.AssignmentReceived {
		t.Fatalf("restarted instance = %+v, want AssignmentReceived=true", ri)
	}
	ri.assign(&api.Assignment{MaxSeconds: 60, GitHub: &api.GitHubAssignment{JITConfig: "second-job"}})
	if ri.assignment != nil {
		t.Fatal("restarted VM with AssignmentReceived=true accepted a second assignment")
	}
	done := make(chan error, 1)
	go func() {
		_, err := restarted.handOut(httptest.NewRequest(http.MethodGet, "/", nil), ri)
		done <- err
	}()
	select {
	case err := <-done:
		if !httpjson.IsCode(err, api.CodeConflict) {
			t.Fatalf("handOut after restart = %v, want conflict", err)
		}
	case <-time.After(time.Second):
		t.Fatal("handOut hung instead of returning conflict for lost assignment")
	}

	t.Run("legacy records infer AssignmentReceived", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rec  record
		}{
			{"max_seconds", record{Spec: api.InstanceSpec{ID: "ins-l1"}, Status: api.InstanceStatus{ID: "ins-l1", Phase: api.PhaseReady}, MaxSeconds: 60}},
			{"gitlab", record{Spec: api.InstanceSpec{ID: "ins-l2"}, Status: api.InstanceStatus{ID: "ins-l2", Phase: api.PhaseReady}, GitLab: true}},
			{"handed_at", record{Spec: api.InstanceSpec{ID: "ins-l3"}, Status: api.InstanceStatus{ID: "ins-l3", Phase: api.PhaseReady}, HandedAt: time.Now()}},
			{"running", record{Spec: api.InstanceSpec{ID: "ins-l4"}, Status: api.InstanceStatus{ID: "ins-l4", Phase: api.PhaseRunning}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				data, err := json.Marshal(tc.rec)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, tc.rec.Spec.ID+".json"), data, 0o600); err != nil {
					t.Fatal(err)
				}
				ag := &Agent{
					Options:   Options{Backend: &adoptListBackend{vms: []vm.State{{ID: tc.rec.Spec.ID, Running: true}}}, VMDir: dir, Log: slog.New(slog.DiscardHandler)},
					instances: map[string]*instance{},
				}
				if err := ag.adopt(t.Context()); err != nil {
					t.Fatal(err)
				}
				got := ag.instances[tc.rec.Spec.ID]
				if got == nil || !got.status().AssignmentReceived {
					t.Fatalf("legacy record %s did not infer AssignmentReceived=true: %+v", tc.name, got)
				}
			})
		}
	})
}

func TestHandOutAndJobStartedPersistFailureAndRetry(t *testing.T) {
	for _, kind := range []string{"handout", "started"} {
		t.Run(kind, func(t *testing.T) {
			a := &Agent{
				Options:   Options{VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
				wake:      make(chan struct{}, 1),
				instances: map[string]*instance{},
			}
			i := a.newInstance(record{
				Spec:   api.InstanceSpec{ID: "ins-1"},
				Status: api.InstanceStatus{ID: "ins-1", Phase: api.PhaseReady},
			})
			a.instances["ins-1"] = i
			i.assign(&api.Assignment{MaxSeconds: 60, GitHub: &api.GitHubAssignment{}})
			if kind == "started" {
				i.HandedAt = time.Now()
				i.Status.Phase = api.PhaseRunning
				i.savedSeq = i.seq
			}
			var fail atomic.Bool
			var saves atomic.Int32
			fail.Store(true)
			i.save = func(r record) error {
				saves.Add(1)
				if fail.Load() {
					return os.ErrPermission
				}
				return nil
			}
			call := func(startedAt string) error {
				if kind == "started" {
					_, err := a.jobStarted(post(`{"started_at":"`+startedAt+`"}`), i)
					return err
				}
				_, err := a.handOut(httptest.NewRequest(http.MethodGet, "/", nil), i)
				return err
			}

			// First attempt and duplicate retry must both fail while persistence fails.
			a.mu.Lock()
			seqBefore, savedBefore := i.seq, i.savedSeq
			a.mu.Unlock()
			err1 := call("2026-12-30T01:04:27Z")
			err2 := call("2026-12-30T01:04:27Z")
			if !httpjson.IsCode(err1, api.CodeUnavailable) || !httpjson.IsCode(err2, api.CodeUnavailable) {
				t.Fatalf("expected unavailable on failed persist: first=%v retry=%v", err1, err2)
			}
			if saves.Load() != 2 {
				t.Fatalf("expected retry to attempt save again, saves=%d", saves.Load())
			}
			a.mu.Lock()
			if i.seq != seqBefore || i.savedSeq != savedBefore {
				a.mu.Unlock()
				t.Fatalf("seq/savedSeq changed after failed candidate writes: before=%d/%d after=%d/%d", seqBefore, savedBefore, i.seq, i.savedSeq)
			}
			if kind == "handout" {
				if !i.HandedAt.IsZero() || i.Status.Phase != api.PhaseReady {
					a.mu.Unlock()
					t.Fatalf("unsaved handOut leaked: handedAt=%v phase=%s", i.HandedAt, i.Status.Phase)
				}
			} else {
				if i.Status.Job != nil || !i.RefusedAt.IsZero() {
					a.mu.Unlock()
					t.Fatalf("unsaved jobStarted leaked: job=%+v refusedAt=%v", i.Status.Job, i.RefusedAt)
				}
			}
			a.mu.Unlock()
			a.Facts = func(context.Context) (api.Facts, error) { return api.Facts{}, nil }
			a.State = func() api.AgentState { return api.AgentState{} }
			if a.Backend == nil {
				a.Backend = &adoptListBackend{}
			}
			req, err := a.request(t.Context())
			if err != nil || len(req.Instances) != 1 {
				t.Fatalf("request() = %+v, %v", req.Instances, err)
			}
			if kind == "handout" && req.Instances[0].Phase != api.PhaseReady {
				t.Fatalf("sync saw unsaved phase %s after 503", req.Instances[0].Phase)
			}
			if kind == "started" && req.Instances[0].Job != nil {
				t.Fatalf("sync saw unsaved job %+v after 503", req.Instances[0].Job)
			}
			select {
			case <-a.wake:
				t.Fatal("should not poke before persistence succeeds")
			default:
			}

			if kind == "started" {
				// Because the previous 503 did not commit Status.Job, another attempt
				// while persistence is still failing also returns 503.
				if err := call("2026-12-30T02:00:00Z"); !httpjson.IsCode(err, api.CodeUnavailable) {
					t.Fatalf("mismatched started_at while failing = %v, want unavailable", err)
				}
			}

			// Once persistence recovers, retry succeeds, advances savedSeq, and pokes sync.
			fail.Store(false)
			if err := call("2026-12-30T01:04:27Z"); err != nil {
				t.Fatalf("retry after recovery failed: %v", err)
			}
			if kind == "started" {
				if err := call("2026-12-30T02:00:00Z"); !httpjson.IsCode(err, api.CodeConflict) {
					t.Fatalf("mismatched started_at after commit = %v, want conflict", err)
				}
			}
			a.mu.Lock()
			saved, seq := i.savedSeq, i.seq
			a.mu.Unlock()
			if saved < seq {
				t.Fatalf("savedSeq=%d < seq=%d after successful retry", saved, seq)
			}
			select {
			case <-a.wake:
			default:
				t.Fatal("expected poke after successful persistence retry")
			}
		})
	}

	t.Run("handOut bumps seq when Phase is already running with zero HandedAt", func(t *testing.T) {
		a := &Agent{
			Options:   Options{VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
			wake:      make(chan struct{}, 1),
			instances: map[string]*instance{},
		}
		i := a.newInstance(record{
			Spec:   api.InstanceSpec{ID: "ins-run"},
			Status: api.InstanceStatus{ID: "ins-run", Phase: api.PhaseRunning},
		})
		a.instances["ins-run"] = i
		i.assign(&api.Assignment{MaxSeconds: 60, GitHub: &api.GitHubAssignment{}})
		i.savedSeq = i.seq
		var sawHanded bool
		i.save = func(r record) error {
			sawHanded = !r.HandedAt.IsZero()
			return nil
		}
		if _, err := a.handOut(httptest.NewRequest(http.MethodGet, "/", nil), i); err != nil {
			t.Fatalf("handOut failed: %v", err)
		}
		if !sawHanded || i.savedSeq != i.seq {
			t.Fatalf("expected HandedAt persisted: sawHanded=%v savedSeq=%d seq=%d", sawHanded, i.savedSeq, i.seq)
		}
	})

	t.Run("handOut still succeeds when handedSeq is saved and a later seq fails", func(t *testing.T) {
		a := &Agent{
			Options:   Options{VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
			wake:      make(chan struct{}, 1),
			instances: map[string]*instance{},
		}
		i := a.newInstance(record{
			Spec:   api.InstanceSpec{ID: "ins-later"},
			Status: api.InstanceStatus{ID: "ins-later", Phase: api.PhaseReady},
		})
		a.instances["ins-later"] = i
		i.assign(&api.Assignment{MaxSeconds: 60, GitHub: &api.GitHubAssignment{}})
		i.save = func(record) error { return nil }
		if _, err := a.handOut(httptest.NewRequest(http.MethodGet, "/", nil), i); err != nil {
			t.Fatalf("initial handOut failed: %v", err)
		}
		a.mu.Lock()
		i.Status.Listening = true
		i.seq++
		a.mu.Unlock()
		i.save = func(record) error { return os.ErrPermission }
		if _, err := a.handOut(httptest.NewRequest(http.MethodGet, "/", nil), i); err != nil {
			t.Fatalf("retry handOut after handedSeq saved failed: %v", err)
		}
	})
}

func TestHandOutAndJobStartedConcurrentDuplicatesAwaitPersist(t *testing.T) {
	for _, kind := range []string{"handout", "started"} {
		for _, firstErr := range []error{nil, errors.New("transient disk error")} {
			name := kind + "/first_ok"
			if firstErr != nil {
				name = kind + "/first_fails_second_retries"
			}
			t.Run(name, func(t *testing.T) {
				a := &Agent{
					Options:   Options{VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
					wake:      make(chan struct{}, 1),
					instances: map[string]*instance{},
				}
				i := a.newInstance(record{
					Spec:   api.InstanceSpec{ID: "ins-1"},
					Status: api.InstanceStatus{ID: "ins-1", Phase: api.PhaseReady},
				})
				other := a.newInstance(record{
					Spec:      api.InstanceSpec{ID: "ins-other"},
					TokenHash: secrets.Hash("other-tok"),
					Status:    api.InstanceStatus{ID: "ins-other", Phase: api.PhaseBooting},
				})
				a.instances["ins-1"] = i
				a.instances["ins-other"] = other
				i.assign(&api.Assignment{MaxSeconds: 60, GitHub: &api.GitHubAssignment{}})
				if kind == "started" {
					i.HandedAt = time.Now()
					i.Status.Phase = api.PhaseRunning
					i.savedSeq = i.seq
				}

				entered := make(chan struct{}, 1)
				release := make(chan struct{})
				var attempts atomic.Int32
				i.save = func(r record) error {
					if attempts.Add(1) == 1 {
						entered <- struct{}{}
						<-release
						return firstErr
					}
					return nil
				}
				call := func() error {
					if kind == "started" {
						_, err := a.jobStarted(post(`{"started_at":"2026-12-30T01:04:27Z"}`), i)
						return err
					}
					_, err := a.handOut(httptest.NewRequest(http.MethodGet, "/", nil), i)
					return err
				}

				res1 := make(chan error, 1)
				res2 := make(chan error, 1)
				go func() { res1 <- call() }()
				<-entered

				// Start concurrent duplicate while first write is still blocked.
				go func() { res2 <- call() }()

				// Verify Agent.mu is NOT held during blocked persistence.
				req := post(`{"runner_version":"1.0"}`)
				req.Header.Set("X-Runherd-Token", "other-tok")
				if got, err := a.caller(req); err != nil || got != other {
					t.Fatalf("caller blocked or wrong VM while persist in flight: got=%v err=%v", got, err)
				}
				if _, err := a.hello(req, other); err != nil {
					t.Fatalf("hello failed while persist in flight: %v", err)
				}
				if n := a.VMs(); n != 2 {
					t.Fatalf("VMs() = %d, want 2", n)
				}

				// Neither caller may respond before persistence completes.
				time.Sleep(25 * time.Millisecond)
				select {
				case err := <-res1:
					t.Fatalf("first caller responded before persist completed: %v", err)
				case err := <-res2:
					t.Fatalf("concurrent duplicate responded before persist completed: %v", err)
				default:
				}

				close(release)
				err1 := <-res1
				err2 := <-res2
				if firstErr == nil {
					if err1 != nil || err2 != nil {
						t.Fatalf("expected both callers to succeed: err1=%v err2=%v", err1, err2)
					}
					if attempts.Load() != 1 {
						t.Fatalf("expected single disk write, got %d", attempts.Load())
					}
				} else {
					if !httpjson.IsCode(err1, api.CodeUnavailable) || err2 != nil {
						t.Fatalf("expected first unavailable and second retry ok: err1=%v err2=%v", err1, err2)
					}
					if attempts.Load() != 2 {
						t.Fatalf("expected retry write, got %d", attempts.Load())
					}
					select {
					case <-a.wake:
					default:
						t.Fatal("expected poke after second caller succeeded")
					}
				}
			})
		}
	}
}

func TestHandOutAndJobStartedCancelledOrInitPendingDuringPersist(t *testing.T) {
	for _, kind := range []string{"handout", "started"} {
		t.Run(kind+"/cancelled_during_persist", func(t *testing.T) {
			a := &Agent{
				Options:   Options{VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
				wake:      make(chan struct{}, 1),
				instances: map[string]*instance{},
			}
			i := a.newInstance(record{
				Spec:   api.InstanceSpec{ID: "ins-1"},
				Status: api.InstanceStatus{ID: "ins-1", Phase: api.PhaseReady},
			})
			a.instances["ins-1"] = i
			i.assign(&api.Assignment{MaxSeconds: 60, GitHub: &api.GitHubAssignment{}})
			if kind == "started" {
				i.HandedAt = time.Now()
				i.Status.Phase = api.PhaseRunning
				i.savedSeq = i.seq
			}
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			i.save = func(record) error {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-release
				return nil
			}
			done := make(chan error, 1)
			go func() {
				if kind == "started" {
					_, err := a.jobStarted(post(`{"started_at":"2026-12-30T01:04:27Z"}`), i)
					done <- err
					return
				}
				_, err := a.handOut(httptest.NewRequest(http.MethodGet, "/", nil), i)
				done <- err
			}()
			<-entered
			a.mu.Lock()
			i.cancel()
			a.mu.Unlock()
			close(release)
			if err := <-done; !httpjson.IsCode(err, api.CodeConflict) {
				t.Fatalf("expected conflict after cancel during persist, got %v", err)
			}
		})

		t.Run(kind+"/init_pending_does_not_false_succeed", func(t *testing.T) {
			a := &Agent{
				Options:   Options{VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
				wake:      make(chan struct{}, 1),
				instances: map[string]*instance{},
			}
			i := a.newInstance(record{
				Spec:   api.InstanceSpec{ID: "ins-1"},
				Status: api.InstanceStatus{ID: "ins-1", Phase: api.PhaseReady},
			})
			i.initPending = true
			a.instances["ins-1"] = i
			i.assign(&api.Assignment{MaxSeconds: 60, GitHub: &api.GitHubAssignment{}})
			if kind == "started" {
				i.HandedAt = time.Now()
				i.Status.Phase = api.PhaseRunning
			}
			var err error
			if kind == "started" {
				_, err = a.jobStarted(post(`{"started_at":"2026-12-30T01:04:27Z"}`), i)
			} else {
				_, err = a.handOut(httptest.NewRequest(http.MethodGet, "/", nil), i)
			}
			if !httpjson.IsCode(err, api.CodeUnavailable) {
				t.Fatalf("expected unavailable while initPending, got %v", err)
			}
		})
	}
}

func TestRestartAcceptsOnlySameAssignment(t *testing.T) {
	a := &Agent{Options: Options{VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler), Backend: &adoptListBackend{vms: []vm.State{{ID: "ins-keep", Running: true}}}}, instances: map[string]*instance{}, wake: make(chan struct{}, 1)}
	i := a.newInstance(record{Spec: api.InstanceSpec{ID: "ins-keep"}, Status: api.InstanceStatus{ID: "ins-keep", Phase: api.PhaseReady}})
	original := &api.Assignment{ID: "asg-original", MaxSeconds: 30, GitHub: &api.GitHubAssignment{JITConfig: "original"}}
	i.assign(original)
	if err := i.store(); err != nil {
		t.Fatal(err)
	}
	if err := a.adopt(t.Context()); err != nil {
		t.Fatal(err)
	}
	i = a.instances["ins-keep"]
	i.assign(&api.Assignment{ID: "asg-other"})
	if i.assignment != nil {
		t.Fatal("accepted another assignment after restart")
	}
	i.assign(original)
	if i.assignment != original {
		t.Fatal("rejected replay of original assignment")
	}
	if _, err := a.handOut(post(""), i); err != nil {
		t.Fatal(err)
	}
}

func TestRestartTaggedAssignmentUnrecoverableFailsImmediately(t *testing.T) {
	for _, tc := range []struct {
		name      string
		handed    bool
		resent    *api.Assignment
		wantErr   string
		wantPhase api.InstancePhase
	}{
		{name: "nil_assignment_unhanded", resent: nil, wantErr: api.CodeConflict, wantPhase: api.PhaseFailed},
		{name: "other_id_unhanded", resent: &api.Assignment{ID: "asg-other"}, wantErr: api.CodeConflict, wantPhase: api.PhaseFailed},
		{name: "empty_id_unhanded", resent: &api.Assignment{ID: ""}, wantErr: api.CodeConflict, wantPhase: api.PhaseFailed},
		{name: "same_id_recovers", resent: &api.Assignment{ID: "asg-original", MaxSeconds: 30, GitHub: &api.GitHubAssignment{JITConfig: "original"}}, wantPhase: api.PhaseRunning},
		{name: "nil_assignment_already_handed", handed: true, resent: nil, wantPhase: api.PhaseRunning},
		{name: "other_id_already_handed", handed: true, resent: &api.Assignment{ID: "asg-other"}, wantPhase: api.PhaseRunning},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vmDir := t.TempDir()
			b := &adoptListBackend{vms: []vm.State{{ID: "ins-tag", Running: true}}}
			a := &Agent{
				Options:   Options{Backend: b, VMDir: vmDir, Log: slog.New(slog.DiscardHandler)},
				instances: map[string]*instance{},
				wake:      make(chan struct{}, 1),
			}
			i := a.newInstance(record{Spec: api.InstanceSpec{ID: "ins-tag", BootSeconds: 60}, Status: api.InstanceStatus{ID: "ins-tag", Phase: api.PhaseReady}, CreatedAt: time.Now()})
			original := &api.Assignment{ID: "asg-original", MaxSeconds: 30, GitHub: &api.GitHubAssignment{JITConfig: "original"}}
			i.assign(original)
			if tc.handed {
				i.HandedAt = time.Now()
				i.Status.Phase = api.PhaseRunning
			}
			if err := i.store(); err != nil {
				t.Fatal(err)
			}
			if err := a.adopt(t.Context()); err != nil {
				t.Fatal(err)
			}
			ri := a.instances["ins-tag"]
			t.Cleanup(func() {
				for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
					a.mu.Lock()
					idle := !ri.flushing && !ri.busy
					a.mu.Unlock()
					if idle || time.Now().After(deadline) {
						return
					}
				}
			})

			waitingErr := make(chan error, 1)
			if !tc.handed {
				go func() {
					_, err := a.handOut(httptest.NewRequest(http.MethodGet, "/", nil), ri)
					waitingErr <- err
				}()
				// Let handOut enter the wait before apply runs.
				time.Sleep(10 * time.Millisecond)
			}

			a.apply(t.Context(), &api.SyncResponse{
				Revision:  "rev-1",
				Instances: []api.InstanceSpec{{ID: "ins-tag", BootSeconds: 60, Assignment: tc.resent}},
			})

			a.mu.Lock()
			phase := ri.Status.Phase
			handedAt := ri.HandedAt
			a.mu.Unlock()
			if tc.handed {
				if phase != api.PhaseRunning || handedAt.IsZero() {
					t.Fatalf("already-handed guest harmed: phase=%s handedAt=%v", phase, handedAt)
				}
				return
			}

			select {
			case err := <-waitingErr:
				if tc.wantErr != "" {
					if !httpjson.IsCode(err, tc.wantErr) {
						t.Fatalf("waiting handOut err = %v, want %s", err, tc.wantErr)
					}
					if phase != tc.wantPhase {
						t.Fatalf("phase = %s, want %s", phase, tc.wantPhase)
					}
					// Subsequent handOut must also return 409 immediately.
					if _, err2 := a.handOut(httptest.NewRequest(http.MethodGet, "/", nil), ri); !httpjson.IsCode(err2, api.CodeConflict) {
						t.Fatalf("subsequent handOut err = %v, want conflict", err2)
					}
				} else if err != nil {
					t.Fatalf("expected recovery handOut to succeed, got %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("handOut did not return promptly after apply")
			}
		})
	}
}

func TestJobStartedRefusedPersistFailureHidesRefusedAt(t *testing.T) {
	a := &Agent{
		Options: Options{
			Backend: &adoptListBackend{}, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler),
			Facts: func(context.Context) (api.Facts, error) { return api.Facts{}, nil },
			State: func() api.AgentState { return api.AgentState{} },
		},
		wake:      make(chan struct{}, 1),
		instances: map[string]*instance{},
	}
	i := a.newInstance(record{
		Spec:      api.InstanceSpec{ID: "ins-fork"},
		Status:    api.InstanceStatus{ID: "ins-fork", Phase: api.PhaseRunning},
		HandedAt:  time.Now(),
		CreatedAt: time.Now(),
	})
	a.instances["ins-fork"] = i
	var fail atomic.Bool
	fail.Store(true)
	i.save = func(r record) error {
		if fail.Load() {
			return os.ErrPermission
		}
		return nil
	}
	body := `{"repository":"acme/app","head_repository":"evil/app","event":"pull_request","started_at":"2026-12-30T01:04:27Z"}`
	if _, err := a.jobStarted(post(body), i); !httpjson.IsCode(err, api.CodeUnavailable) {
		t.Fatalf("expected unavailable on failed refused persist, got %v", err)
	}
	a.mu.Lock()
	refusedAt := i.RefusedAt
	job := i.Status.Job
	a.mu.Unlock()
	if !refusedAt.IsZero() || job != nil {
		t.Fatalf("unsaved refusal leaked: refusedAt=%v job=%+v", refusedAt, job)
	}
	req, err := a.request(t.Context())
	if err != nil || len(req.Instances) != 1 || req.Instances[0].Job != nil {
		t.Fatalf("sync saw unsaved refused job: %+v, err=%v", req.Instances, err)
	}

	fail.Store(false)
	v, err := a.jobStarted(post(body), i)
	if err != nil {
		t.Fatalf("retry after recovery failed: %v", err)
	}
	resp := v.(api.JobStartedResponse)
	if resp.Allow || resp.Message == "" {
		t.Fatalf("expected refusal response, got %+v", resp)
	}
	a.mu.Lock()
	refusedAt = i.RefusedAt
	job = i.Status.Job
	a.mu.Unlock()
	if refusedAt.IsZero() || job == nil || job.Refused == "" {
		t.Fatalf("refusal not committed after save succeeded: refusedAt=%v job=%+v", refusedAt, job)
	}
}

func TestHandOutConcurrentStateChangeNotMarkedSaved(t *testing.T) {
	a := &Agent{
		Options:   Options{VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
		wake:      make(chan struct{}, 1),
		instances: map[string]*instance{},
	}
	i := a.newInstance(record{
		Spec:   api.InstanceSpec{ID: "ins-conc"},
		Status: api.InstanceStatus{ID: "ins-conc", Phase: api.PhaseReady},
	})
	a.instances["ins-conc"] = i
	i.assign(&api.Assignment{MaxSeconds: 60, GitHub: &api.GitHubAssignment{}})
	i.savedSeq = i.seq

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	flushedListening := make(chan struct{}, 1)
	var writes atomic.Int32
	i.save = func(r record) error {
		n := writes.Add(1)
		if n == 1 {
			entered <- struct{}{}
			<-release
			return nil
		}
		if r.Status.Listening && !r.HandedAt.IsZero() {
			select {
			case flushedListening <- struct{}{}:
			default:
			}
		}
		return nil
	}

	done := make(chan error, 1)
	go func() {
		_, err := a.handOut(httptest.NewRequest(http.MethodGet, "/", nil), i)
		done <- err
	}()
	<-entered

	// Mutate another field while handOut's candidate write is in flight.
	a.mu.Lock()
	i.Status.Listening = true
	i.seq++
	a.mu.Unlock()
	close(release)

	if err := <-done; err != nil {
		t.Fatalf("handOut failed: %v", err)
	}
	select {
	case <-flushedListening:
	case <-time.After(time.Second):
		t.Fatal("background persist did not flush concurrent Listening update alongside HandedAt")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !i.Status.Listening || i.HandedAt.IsZero() || i.savedSeq != i.seq {
		t.Fatalf("unexpected state: listening=%v handedAt=%v savedSeq=%d seq=%d", i.Status.Listening, i.HandedAt, i.savedSeq, i.seq)
	}
}
