package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/private"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/vm"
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
	gone      bool                          // the VM has been destroyed
	destroyed bool                          // and so has the record
	save      func(record)                  // nil in tests
}

// record is what survives a restart of the agent. It holds no secrets.
type record struct {
	Spec      api.InstanceSpec   `json:"spec"` // without the assignment
	TokenHash string             `json:"token_hash"`
	Status    api.InstanceStatus `json:"status"`
	// Limits count from these three. They are not in UTC, because that would drop the
	// monotonic clock, and somebody who sets the clock would end VMs.
	CreatedAt  time.Time `json:"created_at"`
	HandedAt   time.Time `json:"handed_at,omitzero"`  // when the guest first received its assignment
	RefusedAt  time.Time `json:"refused_at,omitzero"` // when a job heard that it may not run
	MaxSeconds int64     `json:"max_seconds,omitempty"`
	// AllowForks is the policy for the job that is about to start.
	AllowForks bool  `json:"allow_forks,omitempty"`
	Waited     int64 `json:"waited,omitempty"`
	// GitLab has no hook that runs before the job, so whatever this VM says about
	// one comes from the job itself.
	GitLab bool `json:"gitlab,omitempty"`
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
	i.MaxSeconds, i.GitLab = a.MaxSeconds, a.GitLab != nil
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
	// Backends keep files of their own in this directory.
	files, err := filepath.Glob(filepath.Join(a.VMDir, "ins-*.json"))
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
		for _, at := range []*time.Time{&r.HandedAt, &r.RefusedAt} {
			if !at.IsZero() {
				*at = r.CreatedAt
			}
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

// sweep destroys the VMs that the server does not want, and those that are over:
// the server may be out of reach just now. The caller holds the lock.
func (a *Agent) sweep(ctx context.Context) {
	for id, i := range a.instances {
		if !i.busy && (a.unwanted(id) || i.Status.Phase.Ended() && !i.gone) {
			a.destroy(ctx, i)
		}
	}
}

// unwanted reports whether the server has said that a VM should not exist.
func (a *Agent) unwanted(id string) bool { return a.wanted != nil && !a.wanted[id] }

// destroy removes a VM in the background. The caller holds the lock. When it
// fails, the next sweep tries again.
func (a *Agent) destroy(ctx context.Context, i *instance) {
	i.busy = true
	id, gone := i.Spec.ID, i.gone
	go func() {
		var err error
		if !gone {
			err = a.Backend.Destroy(context.WithoutCancel(ctx), id)
		}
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
		i.gone = true
		if !gone && a.Cache != nil {
			go a.Cache.Ended(id)
		}
		if !a.unwanted(id) {
			return // the server still has to hear how it ended
		}
		i.destroyed = true
		if err := os.Remove(a.recordPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
			a.Log.Error("could not remove a VM record", "instance", id, "error", err)
		}
		delete(a.instances, id)
		a.poke()
	}()
}

// refusedFor is how long a refused job has to end by itself, which it does if its
// runner is told to stop.
const refusedFor = time.Minute

// watch notices what nobody reports: VMs that stopped, starts that hang, jobs
// that never end or fill the disk.
func (a *Agent) watch(ctx context.Context) {
	const every = 2 * time.Second
	problem, silent := "", "the guest did not report in time"
	if runtime.GOOS == "darwin" {
		silent += "; if the firewall of this Mac is on, allow connections to runherd in System Settings > Network > Firewall > Options"
	}
	var made time.Time // when makeRoom last saw a VM go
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
		var disk hostinfo.Disk
		if a.Space != nil {
			disk, _ = a.Space() // without an answer nothing is reserved
		}
		a.mu.Lock()
		changed := false
		fail := func(i *instance, why string) {
			if !i.set(api.PhaseFailed, why) {
				return
			}
			changed = true
			said := []any{"instance", i.Spec.ID, "reason", why}
			if c, ok := a.Backend.(vm.Console); ok {
				said = append(said, "console", c.Console(i.Spec.ID))
			}
			a.Log.Warn("a VM has failed", said...)
		}
		now := time.Now()
		for id, i := range a.instances {
			switch {
			case i.busy || i.Status.Phase.Ended() || i.started.After(asked): // the list may be older than the VM
			case !running[id]:
				fail(i, "the VM stopped by itself")
			case i.Status.Phase == api.PhaseBooting && now.Sub(i.CreatedAt) > time.Duration(i.Spec.BootSeconds)*time.Second:
				fail(i, silent)
			case !i.HandedAt.IsZero() && i.MaxSeconds > 0 && now.Sub(i.HandedAt) > time.Duration(i.MaxSeconds)*time.Second:
				fail(i, "the job ran for longer than allowed")
			case !i.RefusedAt.IsZero() && now.Sub(i.RefusedAt) > refusedFor:
				fail(i, "a job that may not run did not end")
			}
		}
		reserve := hostinfo.DiskReserve(disk.Total)
		if now.Sub(made) < 45*time.Second {
			reserve /= 2 // because the room may still be on its way: Btrfs takes half a minute
		}
		if disk.Free < reserve && a.makeRoom(vms) {
			made = now
		}
		a.sweep(ctx)
		a.mu.Unlock()
		if changed {
			a.poke()
		}
	}
}

// makeRoom gives up the VM that has written the most, so that a job cannot take
// the disk away from everything else on this machine. It leaves it at that if one
// is going already, and returns false if none can. The caller holds the lock.
func (a *Agent) makeRoom(vms []vm.State) bool {
	const worth = 1 << 30 // to end a job for less would not help
	var most *instance
	var written int64
	for _, v := range vms {
		switch i := a.instances[v.ID]; {
		case i == nil:
		case i.Status.Phase.Ended() || a.unwanted(v.ID):
			return true // its room is about to come back, or has since the disk was measured
		case !i.busy && v.Written > max(written, worth):
			most, written = i, v.Written
		}
	}
	if most == nil {
		return false
	}
	most.set(api.PhaseFailed,
		fmt.Sprintf("the disk of the machine was almost full, and this VM had written the most, %d GiB", written>>30))
	a.poke()
	return true
}
