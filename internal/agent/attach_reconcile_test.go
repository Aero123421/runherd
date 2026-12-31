package agent

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/vm"
)

type pinTrackingCache struct {
	Cache
	maxSlots int

	mu       sync.Mutex
	pins     map[string]bool // serial -> pinned (attached or uncertain)
	finishes []bool
}

func newPinTrackingCache(maxSlots int) *pinTrackingCache {
	return &pinTrackingCache{maxSlots: maxSlots, pins: map[string]bool{}}
}

func (c *pinTrackingCache) PrepareVolume(_ context.Context, _ string, r api.AttachRequest) (api.AttachResponse, string, func(bool), error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.pins[r.Key] && c.maxSlots > 0 && len(c.pins) >= c.maxSlots {
		return api.AttachResponse{}, "", nil, httpjson.Errorf(api.CodeUnsupported, "this VM has too many volumes")
	}
	finish := func(keep bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.finishes = append(c.finishes, keep)
		if keep {
			c.pins[r.Key] = true
		}
	}
	return api.AttachResponse{Hit: true, MatchedKey: r.Key, Serial: r.Key, Size: 64}, "/cache/" + r.Key, finish, nil
}

func (c *pinTrackingCache) Ended(string) {
	c.mu.Lock()
	clear(c.pins)
	c.mu.Unlock()
}

type scriptedAttachBackend struct {
	vm.Backend
	mu      sync.Mutex
	results []error
	calls   []vm.Disk
	onCall  func()
}

func (b *scriptedAttachBackend) Attach(_ context.Context, _ string, d vm.Disk) error {
	b.mu.Lock()
	b.calls = append(b.calls, d)
	var err error
	if len(b.results) > 0 {
		err = b.results[0]
		b.results = b.results[1:]
	}
	onCall := b.onCall
	b.mu.Unlock()
	if onCall != nil {
		onCall()
	}
	return err
}

func (b *scriptedAttachBackend) Destroy(context.Context, string) error { return nil }

func TestAttachErrAttachedPreservesPinAndShortCircuitsRetry(t *testing.T) {
	c := newPinTrackingCache(1)
	b := &scriptedAttachBackend{
		results: []error{errors.Join(context.Canceled, vm.ErrAttached)},
	}
	a := &Agent{Options: Options{Backend: b, Cache: c, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)}, instances: map[string]*instance{}}
	i := a.newInstance(record{Spec: api.InstanceSpec{ID: "vm-att"}, Status: api.InstanceStatus{ID: "vm-att", Phase: api.PhaseRunning}})

	if _, err := a.attach(post(`{"key":"v1"}`), i); !errors.Is(err, context.Canceled) || !errors.Is(err, vm.ErrAttached) {
		t.Fatalf("first attach err = %v, want context.Canceled + vm.ErrAttached", err)
	}
	c.mu.Lock()
	pinned := c.pins["v1"]
	finishes := slices.Clone(c.finishes)
	c.mu.Unlock()
	if !pinned || !slices.Equal(finishes, []bool{true}) {
		t.Fatalf("expected pin preserved: pinned=%v finishes=%v", pinned, finishes)
	}

	// Retry returns success without calling Backend.Attach again.
	v, err := a.attach(post(`{"key":"v1"}`), i)
	if err != nil {
		t.Fatalf("retry attach err = %v", err)
	}
	resp := v.(api.AttachResponse)
	if !resp.Hit || resp.Serial != "v1" || resp.MatchedKey != "v1" {
		t.Fatalf("retry resp = %+v", resp)
	}
	b.mu.Lock()
	nCalls := len(b.calls)
	b.mu.Unlock()
	if nCalls != 1 {
		t.Fatalf("Backend.Attach called %d times, want 1", nCalls)
	}

	// Slot remains reserved so a second distinct volume is rejected.
	if _, err := a.attach(post(`{"key":"v2"}`), i); !httpjson.IsCode(err, api.CodeUnsupported) {
		t.Fatalf("second volume err = %v, want CodeUnsupported", err)
	}
}

func TestAttachErrAttachUncertainPreservesPinAndRetriesBackend(t *testing.T) {
	c := newPinTrackingCache(1)
	b := &scriptedAttachBackend{
		results: []error{errors.Join(context.DeadlineExceeded, vm.ErrAttachUncertain), nil},
	}
	a := &Agent{Options: Options{Backend: b, Cache: c, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)}, instances: map[string]*instance{}}
	i := a.newInstance(record{Spec: api.InstanceSpec{ID: "vm-unc"}, Status: api.InstanceStatus{ID: "vm-unc", Phase: api.PhaseRunning}})

	if _, err := a.attach(post(`{"key":"v1"}`), i); !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, vm.ErrAttachUncertain) {
		t.Fatalf("first attach err = %v, want deadline + vm.ErrAttachUncertain", err)
	}
	a.mu.Lock()
	marked := i.attached["v1"]
	a.mu.Unlock()
	if marked {
		t.Fatal("must not mark serial attached when outcome is uncertain")
	}
	c.mu.Lock()
	pinned := c.pins["v1"]
	finishes := slices.Clone(c.finishes)
	c.mu.Unlock()
	if !pinned || !slices.Equal(finishes, []bool{true}) {
		t.Fatalf("expected pin preserved while uncertain: pinned=%v finishes=%v", pinned, finishes)
	}

	// Slot remains reserved while uncertain.
	if _, err := a.attach(post(`{"key":"v2"}`), i); !httpjson.IsCode(err, api.CodeUnsupported) {
		t.Fatalf("second volume while uncertain err = %v, want CodeUnsupported", err)
	}

	// Retry calls Backend.Attach again and publishes once confirmed.
	v, err := a.attach(post(`{"key":"v1"}`), i)
	if err != nil {
		t.Fatalf("retry attach err = %v", err)
	}
	if resp := v.(api.AttachResponse); !resp.Hit || resp.Serial != "v1" {
		t.Fatalf("retry resp = %+v", resp)
	}
	b.mu.Lock()
	nCalls := len(b.calls)
	b.mu.Unlock()
	if nCalls != 2 {
		t.Fatalf("Backend.Attach called %d times, want 2", nCalls)
	}
	a.mu.Lock()
	marked = i.attached["v1"]
	a.mu.Unlock()
	if !marked {
		t.Fatal("expected serial marked attached after successful retry")
	}
}

func TestAttachErrWhileEndingKeepsPinUntilDestroy(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "ErrAttached", err: errors.Join(context.Canceled, vm.ErrAttached)},
		{name: "ErrAttachUncertain", err: errors.Join(context.Canceled, vm.ErrAttachUncertain)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newPinTrackingCache(1)
			a := &Agent{Options: Options{Cache: c, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)}, instances: map[string]*instance{}}
			i := a.newInstance(record{Spec: api.InstanceSpec{ID: "vm-end"}, Status: api.InstanceStatus{ID: "vm-end", Phase: api.PhaseRunning}})
			b := &scriptedAttachBackend{
				results: []error{tc.err},
				onCall: func() {
					a.mu.Lock()
					i.Unwanted = true
					a.mu.Unlock()
				},
			}
			a.Backend = b

			if _, err := a.attach(post(`{"key":"v1"}`), i); !httpjson.IsCode(err, api.CodeConflict) {
				t.Fatalf("attach err = %v, want CodeConflict", err)
			}
			c.mu.Lock()
			finishes := slices.Clone(c.finishes)
			pinned := c.pins["v1"]
			c.mu.Unlock()
			if !pinned || !slices.Equal(finishes, []bool{true}) {
				t.Fatalf("expected pin held until Destroy: pinned=%v finishes=%v", pinned, finishes)
			}
		})
	}
}

func TestAttachSuccessWhileEndingOrCanceledKeepsPinAndMarksAttached(t *testing.T) {
	t.Run("ending after Attach returns nil", func(t *testing.T) {
		c := newPinTrackingCache(1)
		a := &Agent{Options: Options{Cache: c, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)}, instances: map[string]*instance{}}
		i := a.newInstance(record{Spec: api.InstanceSpec{ID: "vm-end-nil"}, Status: api.InstanceStatus{ID: "vm-end-nil", Phase: api.PhaseRunning}})
		b := &scriptedAttachBackend{
			results: []error{nil},
			onCall: func() {
				a.mu.Lock()
				i.Unwanted = true
				a.mu.Unlock()
			},
		}
		a.Backend = b

		if _, err := a.attach(post(`{"key":"v1"}`), i); !httpjson.IsCode(err, api.CodeConflict) {
			t.Fatalf("attach err = %v, want CodeConflict", err)
		}
		c.mu.Lock()
		finishes := slices.Clone(c.finishes)
		pinned := c.pins["v1"]
		c.mu.Unlock()
		a.mu.Lock()
		marked := i.attached["v1"]
		a.mu.Unlock()
		if !pinned || !slices.Equal(finishes, []bool{true}) || !marked {
			t.Fatalf("expected pin and attached mark preserved: pinned=%v finishes=%v marked=%v", pinned, finishes, marked)
		}
		if _, err := a.attach(post(`{"key":"v2"}`), i); !httpjson.IsCode(err, api.CodeConflict) {
			t.Fatalf("second volume on ending VM err = %v, want CodeConflict", err)
		}
	})

	t.Run("context canceled after Attach returns nil", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		c := newPinTrackingCache(1)
		a := &Agent{Options: Options{Cache: c, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)}, instances: map[string]*instance{}}
		i := a.newInstance(record{Spec: api.InstanceSpec{ID: "vm-ctx-nil"}, Status: api.InstanceStatus{ID: "vm-ctx-nil", Phase: api.PhaseRunning}})
		b := &scriptedAttachBackend{
			results: []error{nil},
			onCall:  cancel,
		}
		a.Backend = b

		if _, err := a.attach(post(`{"key":"v1"}`).WithContext(ctx), i); !errors.Is(err, context.Canceled) {
			t.Fatalf("attach err = %v, want context.Canceled", err)
		}
		c.mu.Lock()
		finishes := slices.Clone(c.finishes)
		pinned := c.pins["v1"]
		c.mu.Unlock()
		a.mu.Lock()
		marked := i.attached["v1"]
		a.mu.Unlock()
		if !pinned || !slices.Equal(finishes, []bool{true}) || !marked {
			t.Fatalf("expected pin and attached mark preserved: pinned=%v finishes=%v marked=%v", pinned, finishes, marked)
		}
		// Slot remains reserved for a second volume.
		if _, err := a.attach(post(`{"key":"v2"}`), i); !httpjson.IsCode(err, api.CodeUnsupported) {
			t.Fatalf("second volume err = %v, want CodeUnsupported", err)
		}
		// Retry for the attached volume short-circuits without calling Backend.Attach again.
		v, err := a.attach(post(`{"key":"v1"}`), i)
		if err != nil {
			t.Fatalf("retry attach err = %v", err)
		}
		if resp := v.(api.AttachResponse); !resp.Hit || resp.Serial != "v1" || resp.MatchedKey != "v1" {
			t.Fatalf("retry resp = %+v", resp)
		}
		b.mu.Lock()
		nCalls := len(b.calls)
		b.mu.Unlock()
		if nCalls != 1 {
			t.Fatalf("Backend.Attach called %d times, want 1", nCalls)
		}
	})
}
