package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"runherd/internal/api"
	"runherd/internal/id"
	"runherd/internal/private"
	"runherd/internal/secrets"
	"runherd/internal/vm"
)

// instance is one VM on this machine. Agent.mu guards it.
type instance struct {
	record
	assignment *api.Assignment
	// assigned is closed once assignment is set.
	assigned  chan struct{}
	attached  map[string]api.AttachResponse // by serial
	busy      bool                          // a goroutine starts or destroys the VM
	started   time.Time                     // when this process had started it
	destroyed bool
	save      func(record) // nil in tests
}

// record is what survives a restart of the agent. It holds no secrets.
type record struct {
	Spec      api.InstanceSpec   `json:"spec"` // without the assignment
	TokenHash string             `json:"token_hash"`
	Status    api.InstanceStatus `json:"status"`
	// Limits count from these two. They are not in UTC, because that would drop the
	// monotonic clock, and somebody who sets the clock would end VMs.
	CreatedAt  time.Time `json:"created_at"`
	HandedAt   time.Time `json:"handed_at,omitzero"` // when the guest first received its assignment
	MaxSeconds int64     `json:"max_seconds,omitempty"`
	// AllowForks is the policy for the job that is about to start.
	AllowForks bool  `json:"allow_forks,omitempty"`
	Waited     int64 `json:"waited,omitempty"`
}

func (i *instance) status() api.InstanceStatus { return i.Status }

// set changes the phase. Ended is final.
func (i *instance) set(phase api.InstancePhase, message string) bool {
	if i.Status.Phase.Ended() || i.Status.Phase == phase {
		return false
	}
	i.Status.Phase, i.Status.Message = phase, message
	i.store()
	return true
}

func (i *instance) store() {
	if i.save != nil && !i.destroyed {
		i.save(i.record)
	}
}

func (i *instance) assign(a *api.Assignment) {
	if a == nil || i.assignment != nil {
		return
	}
	i.assignment = a
	i.MaxSeconds = a.MaxSeconds
	if a.GitHub != nil {
		i.AllowForks, i.Waited = a.GitHub.AllowForks, a.GitHub.WaitedSeconds
	}
	i.store()
	close(i.assigned)
}

func (a *Agent) recordPath(id string) string { return filepath.Join(a.VMDir, id+".json") }

func (a *Agent) newInstance(r record) *instance {
	i := &instance{record: r, assigned: make(chan struct{}), attached: map[string]api.AttachResponse{}}
	i.save = func(r record) {
		b, err := json.Marshal(r)
		if err == nil {
			err = private.Write(a.recordPath(r.Spec.ID), b)
		}
		if err != nil {
			a.Log.Error("could not save the state of a VM", "instance", r.Spec.ID, "error", err)
		}
	}
	return i
}

// adopt picks up VMs that outlived the previous agent process.
func (a *Agent) adopt(ctx context.Context) error {
	if err := private.Dir(a.VMDir); err != nil {
		return err
	}
	vms, err := a.Backend.List(ctx)
	if err != nil {
		return err
	}
	running := map[string]bool{}
	for _, v := range vms {
		running[v.ID] = v.Running
	}
	files, err := filepath.Glob(filepath.Join(a.VMDir, "*.json"))
	if err != nil {
		return err
	}
	for _, f := range files {
		var r record
		b, err := os.ReadFile(f)
		if err == nil {
			err = json.Unmarshal(b, &r)
		}
		if err != nil || r.Spec.ID != strings.TrimSuffix(filepath.Base(f), ".json") {
			a.Log.Warn("ignoring an unreadable VM record", "file", f, "error", err)
			_ = os.Remove(f)
			continue
		}
		// The clock may have been wrong when these were written.
		r.CreatedAt = time.Now()
		if !r.HandedAt.IsZero() {
			r.HandedAt = r.CreatedAt
		}
		i := a.newInstance(r)
		if !running[r.Spec.ID] {
			i.set(api.PhaseFailed, "the VM was gone when the agent started")
		}
		a.instances[r.Spec.ID] = i
	}
	// A VM without a record belongs to nobody.
	for id := range running {
		if a.instances[id] == nil {
			a.Log.Warn("destroying a VM without a record", "instance", id)
			if err := a.Backend.Destroy(ctx, id); err != nil {
				a.Log.Error("could not destroy a VM", "instance", id, "error", err)
			}
		}
	}
	return nil
}

// create starts a VM in the background. The caller holds the lock.
func (a *Agent) create(ctx context.Context, spec api.InstanceSpec) *instance {
	token := id.Secret()
	spec.Assignment = nil
	i := a.newInstance(record{
		Spec: spec, TokenHash: secrets.Hash(token), CreatedAt: time.Now(),
		Status: api.InstanceStatus{ID: spec.ID, Phase: api.PhaseBooting},
	})
	a.instances[spec.ID] = i
	i.store()
	i.busy = true
	boot := api.Bootstrap{Version: 1, Instance: spec.ID, AgentURL: a.guestURL, Token: api.Secret(token)}
	go func() {
		helper, err := a.GuestBinary(spec.Platform)
		if err == nil {
			// Starting must not stop halfway when the agent does; the next
			// process adopts the VM.
			err = a.Backend.Start(context.WithoutCancel(ctx), vm.Spec{
				ID: spec.ID, Platform: spec.Platform, Resources: spec.Resources, Image: spec.Image,
				Bootstrap: boot, GuestBinary: helper,
			})
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		i.busy, i.started = false, time.Now()
		if err != nil {
			a.Log.Error("could not start a VM", "instance", spec.ID, "error", err)
			i.set(api.PhaseFailed, "the VM did not start: "+err.Error())
			a.poke()
		}
		a.sweep(ctx) // it may be unwanted by now
	}()
	return i
}

// sweep destroys the VMs the server does not want. The caller holds the lock.
func (a *Agent) sweep(ctx context.Context) {
	if a.wanted == nil {
		return // the server has not spoken yet
	}
	for id, i := range a.instances {
		if !a.wanted[id] && !i.busy {
			a.destroy(ctx, i)
		}
	}
}

// destroy removes a VM in the background. The caller holds the lock. When it
// fails, the next sweep tries again.
func (a *Agent) destroy(ctx context.Context, i *instance) {
	i.busy = true
	id := i.Spec.ID
	go func() {
		err := a.Backend.Destroy(context.WithoutCancel(ctx), id)
		if err != nil {
			a.Log.Error("could not destroy a VM, trying again", "instance", id, "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Second):
			}
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		i.busy = false
		if err != nil {
			return
		}
		i.destroyed = true
		if err := os.Remove(a.recordPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
			a.Log.Error("could not remove a VM record", "instance", id, "error", err)
		}
		delete(a.instances, id)
		if a.Cache != nil {
			go a.Cache.Ended(id)
		}
		a.poke()
	}()
}

// watch notices what nobody reports: VMs that stopped, starts that hang, jobs
// that never end.
func (a *Agent) watch(ctx context.Context) {
	const every = 2 * time.Second
	problem := ""
	for t := time.NewTicker(every); ; {
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		asked := time.Now()
		vms, err := a.Backend.List(ctx)
		if err != nil {
			if ctx.Err() == nil && err.Error() != problem {
				problem = err.Error()
				a.Log.Warn("could not list VMs", "error", err)
			}
			continue
		}
		problem = ""
		running := map[string]bool{}
		for _, v := range vms {
			running[v.ID] = v.Running
		}
		a.mu.Lock()
		changed := false
		now := time.Now()
		for id, i := range a.instances {
			switch {
			case i.busy || i.Status.Phase.Ended() || i.started.After(asked): // the list may be older than the VM
			case !running[id]:
				changed = i.set(api.PhaseFailed, "the VM stopped by itself") || changed
			case i.Status.Phase == api.PhaseBooting && now.Sub(i.CreatedAt) > time.Duration(i.Spec.BootSeconds)*time.Second:
				changed = i.set(api.PhaseFailed, "the guest did not report in time") || changed
			case !i.HandedAt.IsZero() && i.MaxSeconds > 0 && now.Sub(i.HandedAt) > time.Duration(i.MaxSeconds)*time.Second:
				changed = i.set(api.PhaseFailed, "the job ran for longer than allowed") || changed
			}
		}
		a.sweep(ctx)
		a.mu.Unlock()
		if changed {
			a.poke()
		}
	}
}
