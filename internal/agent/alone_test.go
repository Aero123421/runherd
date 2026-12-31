package agent

import (
	"bytes"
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

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/vm"
)

// herd has VMs that run and take up disk space until they are destroyed.
type herd struct {
	vm.Backend // nothing else is called
	mu         sync.Mutex
	written    map[string]int64
	destroyed  []string
	free       atomic.Int64 // of 400 GiB, 20 of them reserved
	log        bytes.Buffer // the agent's
}

func (h *herd) Console(id string) string { return "the end of " + id }

func (h *herd) space() (hostinfo.Disk, error) {
	return hostinfo.Disk{Total: 400 << 30, Free: h.free.Load()}, nil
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

// shelf notes which VMs the cache has let go of.
type shelf struct {
	Cache // nothing else is called
	ended chan string
}

func (s shelf) Ended(id string) { s.ended <- id }

// alone returns an agent whose VMs have their work already, and which looks after
// them without a server.
func alone(t *testing.T, h *herd) (*Agent, shelf) {
	h.free.Store(100 << 30)
	s := shelf{ended: make(chan string, 9)}
	a := &Agent{
		Options: Options{Backend: h, VMDir: t.TempDir(), Space: h.space, Cache: s, Log: slog.New(slog.NewTextHandler(&h.log, nil))},
		wake:    make(chan struct{}, 1), instances: map[string]*instance{},
	}
	for id := range h.written {
		i := a.newInstance(record{
			Spec: api.InstanceSpec{ID: id}, TokenHash: secrets.Hash(id), CreatedAt: time.Now(), HandedAt: time.Now(),
			Status: api.InstanceStatus{ID: id, Phase: api.PhaseRunning},
		})
		i.store()
		a.instances[id] = i
	}
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { a.watch(ctx); close(done) }()
	t.Cleanup(func() { stop(); <-done })
	return a, s
}

func post(body string) *http.Request {
	return httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
}

// TestWithoutServer ends VMs whose time is over while the server cannot be reached.
func TestWithoutServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &herd{written: map[string]int64{"exited": 0, "fork": 0, "late": 0, "fine": 0}}
		a, cache := alone(t, h)
		a.mu.Lock()
		a.instances["late"].MaxSeconds = 3600
		a.mu.Unlock()
		if _, err := a.exited(post(`{"exit_code": 0, "output": "`+strings.Repeat("x", 2000)+`bad configuration"}`), a.instances["exited"]); err != nil {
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
		if a.VMs() != 1 || len(cache.ended) != 3 {
			t.Errorf("%d VMs count, and the cache has let go of %d", a.VMs(), len(cache.ended))
		}
		for id, there := range map[string]bool{"fine": true, "late": false} {
			r := post("")
			r.Header.Set("X-Runherd-Token", id)
			if _, err := a.caller(r); (err == nil) != there {
				t.Errorf("the token of %s: %v", id, err)
			}
		}

		// The VMs are deleted, so their last words have to be in the log.
		a.mu.Lock()
		if log := h.log.String(); len(log) > 2000 || !strings.Contains(log, `xbad configuration"`) || !strings.Contains(log, `console="the end of late"`) {
			t.Errorf("the agent's log says:\n%s", log)
		}

		// Now the server hears how they ended, and is content.
		for id, want := range map[string]api.InstancePhase{"exited": api.PhaseExited, "fork": api.PhaseFailed, "late": api.PhaseFailed, "fine": api.PhaseRunning} {
			if i := a.instances[id]; i == nil || i.Status.Phase != want {
				t.Errorf("the server hears about %s: %+v", id, i)
			}
		}
		a.wanted = map[string]bool{"fine": true}
		a.mu.Unlock()
		time.Sleep(10 * time.Second)
		a.mu.Lock()
		defer a.mu.Unlock()
		if again := h.take(); len(a.instances) != 1 || len(again) > 0 || len(cache.ended) != 3 {
			t.Errorf("%d VMs are left, and destroyed again were %q", len(a.instances), again)
		}
	})
}

// TestClockSetWhileAway restarts the agent after its machine's clock was hours ahead.
func TestClockSetWhileAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &herd{written: map[string]int64{"ins-fork": 0, "ins-late": 0, "ins-fine": 0}}
		a, _ := alone(t, h)
		a.mu.Lock()
		ahead := time.Now().Add(9 * time.Hour)
		a.instances["ins-late"].MaxSeconds = 3600
		a.instances["ins-fork"].RefusedAt = ahead
		for _, i := range a.instances {
			i.CreatedAt, i.HandedAt = ahead, ahead
			i.store()
		}
		clear(a.instances)
		err := a.adopt(t.Context())
		a.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		for _, step := range []struct {
			after time.Duration
			ends  string
		}{{30 * time.Second, ""}, {time.Minute, "ins-fork"}, {time.Hour, "ins-late"}, {24 * time.Hour, ""}} {
			time.Sleep(step.after)
			if got := strings.Join(h.take(), " "); got != step.ends {
				t.Errorf("%v later these VMs were destroyed: %q, not %q", step.after, got, step.ends)
			}
		}
	})
}

// TestFullDisk ends the VMs that have written the most, and none that could stay.
func TestFullDisk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &herd{written: map[string]int64{
			"over": 60 << 30, "a": 45 << 30, "b": 30 << 30, "c": 20 << 30, "d": 5 << 30, "small": 100 << 20,
		}}
		a, _ := alone(t, h)
		time.Sleep(time.Minute + 500*time.Millisecond) // everything else happens at full seconds
		a.mu.Lock()
		a.wanted = map[string]bool{"a": true, "b": true, "c": true, "d": true, "small": true}
		a.sweep(t.Context())
		a.mu.Unlock()
		for _, step := range []struct {
			free  int64 // in GiB
			after time.Duration
			ends  string
		}{
			{19, 2 * time.Second, ""},      // one is going already
			{19, 33 * time.Second, "over"}, // half a minute until Btrfs gives its room back
			{79, time.Minute, ""},
			{19, 6 * time.Second, "a"},
			{12, 32 * time.Second, ""}, // the same again
			{9, 4 * time.Second, "b"},  // there is no time to wait
			{19, time.Minute, "c"},     // and this did not help
			{19, time.Minute, "d"},
			{0, time.Hour, ""},
		} {
			h.free.Store(step.free << 30)
			time.Sleep(step.after)
			if got := strings.Join(h.take(), " "); got != step.ends {
				t.Errorf("within %v with %d GiB left these had to go: %q, not %q", step.after, step.free, got, step.ends)
			}
			if told := len(a.wake) > 0; told != (step.ends != "") {
				t.Errorf("within %v with %d GiB left the server was told something: %t", step.after, step.free, told)
			}
			for len(a.wake) > 0 {
				<-a.wake
			}
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if s := a.instances["a"].Status; s.Phase != api.PhaseFailed || !strings.Contains(s.Message, "45 GiB") {
			t.Errorf("the server hears %+v", s)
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
	}{{github, 1}, {github, 0}, {gitlab, 1}, {gitlab, 0}} {
		if _, err := a.listening(nil, c.i); err != nil {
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
