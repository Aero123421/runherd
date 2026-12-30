package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"runherd/internal/api"
	"runherd/internal/httpjson"
	"runherd/internal/vm"
)

// herd has VMs that run and take up disk space until they are destroyed.
type herd struct {
	vm.Backend // nothing else is called
	mu         sync.Mutex
	written    map[string]int64
	destroyed  []string
	full       atomic.Bool
}

func (h *herd) List(context.Context) (out []vm.State, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, n := range h.written {
		out = append(out, vm.State{ID: id, Running: true, Written: n})
	}
	return out, nil
}

func (h *herd) Destroy(_ context.Context, id string) error {
	time.Sleep(3 * time.Second) // longer than the agent takes to look again
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.written, id)
	h.destroyed = append(h.destroyed, id)
	return nil
}

// take returns what was destroyed since the last call.
func (h *herd) take() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	was := h.destroyed
	h.destroyed = nil
	slices.Sort(was)
	return was
}

// alone returns an agent whose VMs have their work already, and which looks after
// them without a server.
func alone(t *testing.T, h *herd) *Agent {
	a := &Agent{
		Options: Options{Backend: h, VMDir: t.TempDir(), DiskFull: h.full.Load, Log: slog.New(slog.DiscardHandler)},
		wake:    make(chan struct{}, 1), instances: map[string]*instance{},
	}
	for id := range h.written {
		i := a.newInstance(record{
			Spec: api.InstanceSpec{ID: id}, CreatedAt: time.Now(), HandedAt: time.Now(),
			Status: api.InstanceStatus{ID: id, Phase: api.PhaseRunning},
		})
		i.store()
		a.instances[id] = i
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { a.watch(ctx); close(done) }()
	t.Cleanup(func() { stop(); <-done })
	return a
}

func post(body string) *http.Request {
	return httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
}

// TestWithoutServer ends VMs whose time is over while the server cannot be reached.
func TestWithoutServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &herd{written: map[string]int64{"exited": 0, "fork": 0, "late": 0, "fine": 0}}
		a := alone(t, h)
		a.mu.Lock()
		a.instances["late"].MaxSeconds = 3600
		a.mu.Unlock()
		if _, err := a.exited(post(`{"exit_code": 0}`), a.instances["exited"]); err != nil {
			t.Fatal(err)
		}
		resp, err := a.jobStarted(post(`{"repository": "acme/site", "head_repository": "stranger/site"}`), a.instances["fork"])
		if err != nil || resp.(api.JobStartedResponse).Allow {
			t.Fatalf("a fork gets %+v, %v", resp, err)
		}
		for _, step := range []struct {
			after time.Duration
			ends  string
		}{{30 * time.Second, "exited"}, {time.Minute, "fork"}, {time.Hour, "late"}, {24 * time.Hour, ""}} {
			time.Sleep(step.after)
			if got := strings.Join(h.take(), " "); got != step.ends {
				t.Errorf("%v later these VMs were destroyed: %q, not %q", step.after, got, step.ends)
			}
		}

		// Now the server hears how they ended, and is content.
		a.mu.Lock()
		for id, want := range map[string]api.InstancePhase{"exited": api.PhaseExited, "fork": api.PhaseFailed, "late": api.PhaseFailed, "fine": api.PhaseRunning} {
			if i := a.instances[id]; i == nil || i.Status.Phase != want {
				t.Errorf("the server hears about %s: %+v", id, i)
			}
		}
		a.wanted = map[string]bool{"fine": true}
		a.mu.Unlock()
		time.Sleep(10 * time.Second)
		if again := h.take(); a.VMs() != 1 || len(again) > 0 {
			t.Errorf("%d VMs are left, and destroyed again were %q", a.VMs(), again)
		}
	})
}

// TestFullDisk has a disk that stays full whatever goes.
func TestFullDisk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &herd{written: map[string]int64{"small": 100 << 20, "middle": 5 << 30, "large": 20 << 30}}
		a := alone(t, h)
		time.Sleep(time.Minute)
		if got := h.take(); len(got) > 0 {
			t.Fatalf("with enough space %q had to go", got)
		}
		h.full.Store(true)
		time.Sleep(6 * time.Second)
		if got := h.take(); !slices.Equal(got, []string{"large"}) {
			t.Errorf("at first %q had to go", got)
		}
		a.mu.Lock()
		if s := a.instances["large"].Status; s.Phase != api.PhaseFailed || !strings.Contains(s.Message, "20 GiB") {
			t.Errorf("the server hears %+v", s)
		}
		a.mu.Unlock()
		time.Sleep(time.Minute)
		if got := h.take(); !slices.Equal(got, []string{"middle"}) {
			t.Errorf("then %q had to go", got)
		}
	})
}

// TestWhatJobsSay sends what the hooks and the helper never would.
func TestWhatJobsSay(t *testing.T) {
	a := &Agent{wake: make(chan struct{}, 1)}
	started := func(i *instance, at string) error {
		_, err := a.jobStarted(post(`{"repository": "acme/site", "started_at": "`+at+`"}`), i)
		return err
	}
	github := &instance{record: record{HandedAt: time.Now()}}
	for _, at := range []string{"0000-01-01T00:00:00+01:00", "9999-12-31T23:59:59-01:00"} {
		if err := started(github, at); !httpjson.IsCode(err, api.CodeBadRequest) {
			t.Errorf("a job that started at %s gets %v", at, err)
		}
	}
	if err := started(github, "2026-12-30T00:00:00+24:00"); err != nil {
		t.Error(err)
	}
	if _, err := json.Marshal(github.record); err != nil {
		t.Errorf("the server will never hear about it: %v", err)
	}
	gitlab := &instance{record: record{HandedAt: time.Now(), GitLab: true}}
	if err := started(gitlab, "2026-12-30T00:00:00Z"); !httpjson.IsCode(err, api.CodeConflict) || gitlab.Status.Job != nil {
		t.Errorf("a job of GitLab gets %v", err)
	}

	<-a.wake
	for _, c := range []struct {
		i    *instance
		news int
	}{{github, 0}, {gitlab, 1}, {gitlab, 0}} {
		if _, err := a.authorized(nil, c.i); err != nil {
			t.Error(err)
		}
		if len(a.wake) != c.news {
			t.Errorf("the server is told %d times, not %d", len(a.wake), c.news)
		}
		for len(a.wake) > 0 {
			<-a.wake
		}
	}
}
