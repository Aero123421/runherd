package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/vm"
	"github.com/Aero123421/runherd/internal/vm/vmtest"
)

type recordingImages struct {
	mu    sync.Mutex
	calls []api.AgentSettings
}

func (r *recordingImages) Want(s api.AgentSettings) {
	r.mu.Lock()
	r.calls = append(r.calls, s)
	r.mu.Unlock()
}

func (r *recordingImages) States() []api.ImageState { return nil }

func (r *recordingImages) snapshot() []api.AgentSettings {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]api.AgentSettings, len(r.calls))
	copy(out, r.calls)
	return out
}

type recordingBackend struct {
	vmtest.Backend
	images     *recordingImages
	configures atomic.Int32
}

func (r *recordingBackend) Images() vm.Images { return r.images }

func (r *recordingBackend) Configure(context.Context, api.Reach) error {
	r.configures.Add(1)
	return nil
}

func TestAgentUsage(t *testing.T) {
	a := &Agent{
		instances: map[string]*instance{
			"booting": {record: record{Spec: api.InstanceSpec{ID: "booting", Resources: api.Resources{CPU: 2, MemoryMiB: 4 << 10, DiskGiB: 64}}}},
			"running": {record: record{Spec: api.InstanceSpec{ID: "running", Resources: api.Resources{CPU: 4, MemoryMiB: 8 << 10, DiskGiB: 100}}}},
			"gone":    {record: record{Spec: api.InstanceSpec{ID: "gone", Resources: api.Resources{CPU: 8, MemoryMiB: 16 << 10, DiskGiB: 200}}}, gone: true},
		},
	}
	used, n := a.Usage()
	want := api.Resources{CPU: 6, CPUReserveMilli: 6000, MemoryMiB: 12 << 10, DiskGiB: 164}
	if n != 2 || used != want {
		t.Fatalf("Usage() = (%+v, %d), want (%+v, 2)", used, n, want)
	}
	if got := a.VMs(); got != 2 {
		t.Fatalf("VMs() = %d, want 2", got)
	}
}

func TestAgentSkipsImageWantWithoutBackends(t *testing.T) {
	imgs := &recordingImages{}
	b := &recordingBackend{images: imgs}
	a := &Agent{
		Options:   Options{Backend: b, Log: slog.New(slog.DiscardHandler)},
		wake:      make(chan struct{}, 1),
		instances: map[string]*instance{},
	}

	initial := api.AgentSettings{
		SigningKey: "key-1",
		Images:     []api.ImageSpec{{Name: "macos-arm64", Platform: api.Platform{OS: api.MacOS, Arch: api.ARM64}}},
	}
	a.applyWith(t.Context(), &api.SyncResponse{Revision: "r1", Settings: initial}, true)
	if got := imgs.snapshot(); len(got) != 1 || len(got[0].Images) != 1 {
		t.Fatalf("initial Want calls = %+v, want 1 call with macos-arm64", got)
	}

	// Temporary probe/keychain failure causes server to omit images for absent backends.
	a.applyWith(t.Context(), &api.SyncResponse{Revision: "r2", Settings: api.AgentSettings{SigningKey: "key-1"}}, false)
	if got := imgs.snapshot(); len(got) != 1 {
		t.Fatalf("Want should be skipped when withBackends=false and signing key unchanged, got %d calls", len(got))
	}
	if b.configures.Load() != 2 {
		t.Fatalf("Configure calls = %d, want 2 (network isolation still updates)", b.configures.Load())
	}

	// Moving to another server (different signing key) still updates images even without backends.
	a.applyWith(t.Context(), &api.SyncResponse{Revision: "r3", Settings: api.AgentSettings{SigningKey: "key-2"}}, false)
	if got := imgs.snapshot(); len(got) != 2 || got[1].SigningKey != "key-2" {
		t.Fatalf("expected Want on signing key change, got %+v", got)
	}

	// Once backends recover, normal image updates resume.
	recovered := api.AgentSettings{
		SigningKey: "key-2",
		Images:     []api.ImageSpec{{Name: "macos-arm64", Platform: api.Platform{OS: api.MacOS, Arch: api.ARM64}}},
	}
	a.applyWith(t.Context(), &api.SyncResponse{Revision: "r4", Settings: recovered}, true)
	if got := imgs.snapshot(); len(got) != 3 || len(got[2].Images) != 1 {
		t.Fatalf("expected Want after backend recovery, got %+v", got)
	}
}

func TestSyncProtectsImagesWhenProbeHasNoBackends(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		hasBackend atomic.Bool
		reqs       atomic.Int32
		sentEmpty  atomic.Int32
		sentFull   atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req api.SyncRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		n := reqs.Add(1)
		if len(req.Facts.Backends) == 0 {
			if sentEmpty.Add(1) > 1 {
				<-r.Context().Done()
				return
			}
		} else if sentFull.Add(1) > 1 {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		resp := api.SyncResponse{
			Revision:  "rev-" + string(rune('0'+n)),
			Instances: []api.InstanceSpec{},
			Settings:  api.AgentSettings{SigningKey: "key-1"},
		}
		if len(req.Facts.Backends) > 0 {
			resp.Settings.Images = []api.ImageSpec{{Name: "macos-arm64", Platform: api.Platform{OS: api.MacOS, Arch: api.ARM64}}}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	imgs := &recordingImages{}
	b := &recordingBackend{images: imgs}
	a := &Agent{
		Options: Options{
			Link:    &Link{http: srv.Client(), id: &Identity{Servers: []string{srv.URL}}},
			Backend: b,
			Log:     slog.New(slog.DiscardHandler),
			Facts: func(context.Context) (api.Facts, error) {
				if !hasBackend.Load() {
					return api.Facts{}, nil
				}
				return api.Facts{Backends: []api.BackendFacts{{Name: "tart"}}}, nil
			},
			State: func() api.AgentState { return api.AgentState{} },
		},
		wake:      make(chan struct{}, 1),
		instances: map[string]*instance{},
	}

	// First sync has no backends -> Want is skipped; once backends appear -> Want runs.
	done := make(chan error, 1)
	go func() { done <- a.sync(ctx) }()

	deadline := time.Now().Add(3 * time.Second)
	for reqs.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := len(imgs.snapshot()); n != 0 {
		t.Fatalf("Want called %d times while Facts.Backends empty, want 0", n)
	}
	hasBackend.Store(true)
	a.poke()
	for len(imgs.snapshot()) < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("sync() = %v, want nil", err)
	}
	got := imgs.snapshot()
	if len(got) != 1 || len(got[0].Images) != 1 {
		t.Fatalf("Want calls = %+v, want exactly 1 call after backends appeared", got)
	}
}
