package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/private"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/vm"
)

// instance is one VM on this machine. Agent.mu guards all fields except saveMu.
type instance struct {
	record
	assignment *api.Assignment
	// assigned is closed once assignment is set.
	assigned       chan struct{}
	done           chan struct{} // closed once the VM is unwanted or ended
	doneClosed     bool
	attaching      bool
	attachWait     chan struct{}
	attached       map[string]bool // serials already attached to this VM
	busy           bool            // a goroutine starts or destroys the VM
	initPending    bool            // initial record write has not completed yet
	destroyPending bool            // destroy waits for an in-flight attach to finish
	destroyCtx     context.Context
	started        time.Time // when this process had started it
	lastPoll       time.Time // last /hello transition to Ready or /assignment poll arrival (monotonic)
	pollsInFlight  int       // active /assignment long polls
	gone           bool      // the VM has been destroyed
	destroyed      bool      // and so has the record (or none was written)

	// Persistence tracking: seq/savedSeq/unwantedPersisted/flushing are guarded
	// by Agent.mu. saveMu serializes disk writes and removal for this VM without
	// holding Agent.mu. Lock order is always saveMu -> Agent.mu.
	seq               uint64
	savedSeq          uint64
	unwantedPersisted bool
	flushing          bool
	saveMu            sync.Mutex

	save   func(record) error // nil in tests
	remove func() error       // nil in tests
}

// record is what survives a restart of the agent. It holds no secrets.
type record struct {
	Spec         api.InstanceSpec   `json:"spec"` // without the assignment
	TokenHash    string             `json:"token_hash"`
	GuestIP      string             `json:"guest_ip,omitempty"` // canonical IP bound on first /hello
	AssignmentID string             `json:"assignment_id,omitempty"`
	Status       api.InstanceStatus `json:"status"`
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
	// Unwanted is set once the server has confirmed the VM should be destroyed.
	Unwanted bool `json:"unwanted,omitempty"`
}

func (i *instance) status() api.InstanceStatus {
	s := i.Status
	if i.assignment != nil || !i.HandedAt.IsZero() || s.Job != nil || s.Phase == api.PhaseRunning {
		s.AssignmentReceived = true
	}
	return s
}

func (i *instance) closeDone() {
	if i.done != nil && !i.doneClosed {
		i.doneClosed = true
		close(i.done)
	}
}

func (i *instance) cancel() {
	if i.Unwanted {
		return
	}
	i.Unwanted = true
	i.closeDone()
	if !i.gone {
		i.seq++
	}
}

// set changes the phase. Ended is final.
func (i *instance) set(phase api.InstancePhase, message string) bool {
	if i.Status.Phase.Ended() || i.Status.Phase == phase {
		return false
	}
	i.Status.Phase, i.Status.Message = phase, message
	if phase.Ended() {
		i.closeDone()
	}
	i.seq++
	return true
}

func (i *instance) store() error {
	if i.save == nil || i.destroyed {
		return nil
	}
	i.saveMu.Lock()
	defer i.saveMu.Unlock()
	if i.destroyed {
		return nil
	}
	return i.save(i.record)
}

func (i *instance) assign(a *api.Assignment) {
	if a == nil || i.assignment != nil || i.Status.Phase.Ended() || i.Unwanted || i.gone {
		return
	}
	if i.Status.AssignmentReceived && (i.AssignmentID == "" || i.AssignmentID != a.ID) {
		return
	}
	i.assignment = a
	i.AssignmentID = a.ID
	i.Status.AssignmentReceived = true
	i.MaxSeconds, i.GitLab = a.MaxSeconds, a.GitLab != nil
	if a.GitHub != nil {
		i.AllowForks, i.Waited = a.GitHub.AllowForks, a.GitHub.WaitedSeconds
	}
	i.seq++
	close(i.assigned)
}

// schedulePersist starts a background flush for dirty state without blocking
// Agent.mu on disk I/O. The caller holds Agent.mu.
func (a *Agent) schedulePersist(i *instance) {
	if i.flushing || i.initPending || i.destroyed || i.save == nil || i.seq <= i.savedSeq {
		return
	}
	i.flushing = true
	go func() {
		_ = a.persist(i, true)
	}()
}

// persist writes the latest record snapshots for i in order without holding
// Agent.mu. If saving a cancellation fails while the VM may still be running,
// it removes any stale regular-file record so a restart treats the VM as an
// orphan instead of replaying stale state.
func (a *Agent) persist(i *instance, clearFlushing bool) error {
	i.saveMu.Lock()
	defer i.saveMu.Unlock()
	finish := func() {
		if clearFlushing {
			i.flushing = false
		}
	}
	for {
		a.mu.Lock()
		if i.destroyed || i.save == nil || i.initPending {
			finish()
			a.mu.Unlock()
			return nil
		}
		seq := i.seq
		if seq <= i.savedSeq {
			finish()
			a.mu.Unlock()
			return nil
		}
		r := i.record
		wantInvalidate := i.Unwanted && !i.gone && !i.unwantedPersisted
		a.mu.Unlock()

		if err := i.save(r); err != nil {
			if wantInvalidate {
				a.invalidateRecord(i)
			}
			if clearFlushing {
				a.mu.Lock()
				i.flushing = false
				a.mu.Unlock()
			}
			return err
		}

		a.mu.Lock()
		if seq > i.savedSeq {
			i.savedSeq = seq
		}
		if r.Unwanted {
			i.unwantedPersisted = true
		}
		done := i.seq <= i.savedSeq || i.destroyed
		if done {
			finish()
		}
		a.mu.Unlock()
		if done {
			return nil
		}
	}
}

func (a *Agent) invalidateRecord(i *instance) {
	if i.remove != nil {
		if err := i.remove(); err != nil && !errors.Is(err, os.ErrNotExist) {
			a.Log.Error("could not remove a stale VM record after save failure", "instance", i.Spec.ID, "error", err)
		}
		return
	}
	path := a.recordPath(i.Spec.ID)
	st, err := os.Lstat(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			a.Log.Error("could not inspect a stale VM record after save failure", "instance", i.Spec.ID, "error", err)
		}
		return
	}
	if !st.Mode().IsRegular() {
		return
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		a.Log.Error("could not remove a stale VM record after save failure", "instance", i.Spec.ID, "error", err)
	}
}

func (a *Agent) recordPath(id string) string { return filepath.Join(a.VMDir, id+".json") }

func (a *Agent) newInstance(r record) *instance {
	i := &instance{record: r, assigned: make(chan struct{}), done: make(chan struct{}), attached: map[string]bool{}}
	if r.Unwanted || r.Status.Phase.Ended() {
		i.closeDone()
	}
	i.save = func(r record) error {
		b, err := json.Marshal(r)
		if err == nil {
			err = private.Write(a.recordPath(r.Spec.ID), b)
		}
		if err != nil {
			a.Log.Error("could not save the state of a VM", "instance", r.Spec.ID, "error", err)
		}
		return err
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
	entries, err := os.ReadDir(a.VMDir)
	if err != nil {
		return err
	}
	var files []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "ins-") && strings.HasSuffix(name, ".json") {
			files = append(files, filepath.Join(a.VMDir, name))
		}
	}
	for _, f := range files {
		var r record
		b, err := os.ReadFile(f)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			// Keep the file intact on read/IO errors so we do not orphan or
			// destroy a VM whose state could not be read transiently.
			return fmt.Errorf("could not read VM record %s: %w", f, err)
		}
		err = json.Unmarshal(b, &r)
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
		if !r.Status.AssignmentReceived && (!r.HandedAt.IsZero() || r.Status.Job != nil || r.Status.Phase == api.PhaseRunning || r.MaxSeconds > 0 || r.GitLab) {
			r.Status.AssignmentReceived = true
		}
		if r.GuestIP != "" {
			if addr, err := netip.ParseAddr(r.GuestIP); err == nil {
				r.GuestIP = addr.Unmap().String()
			} else {
				// Keep invalid non-empty value so caller() fails closed instead of weakening binding.
				a.Log.Warn("invalid guest IP in VM record; requests will be rejected", "instance", r.Spec.ID, "guest_ip", r.GuestIP)
			}
		}
		i := a.newInstance(r)
		i.unwantedPersisted = r.Unwanted
		if !running[r.Spec.ID] && i.set(api.PhaseFailed, "the VM was gone when the agent started") {
			if err := i.store(); err == nil {
				i.savedSeq = i.seq
			}
		}
		a.instances[r.Spec.ID] = i
	}
	// A VM without a record belongs to nobody.
	for id := range running {
		if a.instances[id] == nil {
			a.Log.Warn("destroying a VM without a record", "instance", id)
			if err := a.Backend.Destroy(ctx, id); err != nil {
				a.Log.Error("could not destroy a VM, trying again", "instance", id, "error", err)
				i := a.newInstance(record{
					Spec: api.InstanceSpec{ID: id},
					Status: api.InstanceStatus{
						ID:      id,
						Phase:   api.PhaseFailed,
						Message: "the VM had no readable record and could not be destroyed: " + err.Error(),
					},
					CreatedAt: time.Now(),
					Unwanted:  true,
				})
				i.destroyed = true
				a.instances[id] = i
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
	i.busy, i.initPending = true, true
	initSeq, initRec := i.seq, i.record
	a.instances[spec.ID] = i
	boot := api.Bootstrap{Version: 1, Instance: spec.ID, AgentURL: a.guestURL, Token: api.Secret(token)}
	go func() {
		// Persist before starting so a restarted agent cannot lose track of the
		// VM, without holding Agent.mu during disk I/O.
		if i.save != nil {
			i.saveMu.Lock()
			err := i.save(initRec)
			i.saveMu.Unlock()
			a.mu.Lock()
			i.initPending = false
			if err != nil {
				i.busy = false
				i.gone, i.destroyed = true, true
				i.assignment = nil
				i.Status.Phase = api.PhaseFailed
				i.Status.Message = "the VM did not start: could not save its state: " + err.Error()
				i.closeDone()
				wakeWait := i.attachWait
				i.attachWait = nil
				a.poke()
				a.sweep(ctx)
				a.mu.Unlock()
				if wakeWait != nil {
					close(wakeWait)
				}
				return
			}
			if initSeq > i.savedSeq {
				i.savedSeq = initSeq
			}
			if i.Unwanted {
				i.busy = false
				i.gone = true
				wakeWait := i.attachWait
				i.attachWait = nil
				a.sweep(ctx)
				a.mu.Unlock()
				if wakeWait != nil {
					close(wakeWait)
				}
				return
			}
			if i.seq > i.savedSeq {
				a.schedulePersist(i)
			}
			a.mu.Unlock()
		} else {
			a.mu.Lock()
			i.initPending = false
			if i.Unwanted {
				i.busy = false
				i.gone = true
				wakeWait := i.attachWait
				i.attachWait = nil
				a.sweep(ctx)
				a.mu.Unlock()
				if wakeWait != nil {
					close(wakeWait)
				}
				return
			}
			a.mu.Unlock()
		}

		helper, err := a.GuestBinary(spec.Platform)
		if err == nil {
			// Starting must not stop halfway when the agent does; the next
			// process adopts the VM.
			err = a.Backend.Start(context.WithoutCancel(ctx), vm.Spec{
				ID: spec.ID, Platform: spec.Platform, Resources: spec.Resources, GPU: spec.GPU, Image: spec.Image,
				Bootstrap: boot, GuestBinary: helper,
			})
		}
		a.mu.Lock()
		i.busy, i.started = false, time.Now()
		wakeWait := i.attachWait
		i.attachWait = nil
		if err != nil {
			a.Log.Error("could not start a VM", "instance", spec.ID, "error", err)
			i.set(api.PhaseFailed, "the VM did not start: "+err.Error())
			a.schedulePersist(i)
			a.poke()
		}
		a.sweep(ctx) // it may be unwanted by now
		a.mu.Unlock()
		if wakeWait != nil {
			close(wakeWait)
		}
	}()
	return i
}

// sweep destroys the VMs that the server does not want, and those that are over:
// the server may be out of reach just now. The caller holds the lock.
func (a *Agent) sweep(ctx context.Context) {
	for id, i := range a.instances {
		unwanted := a.unwanted(id) || i.Unwanted
		if unwanted {
			i.cancel()
		}
		if !i.initPending && !i.destroyed && i.save != nil && i.seq > i.savedSeq {
			a.schedulePersist(i)
		}
		if i.gone && i.destroyed && a.wanted[id] {
			continue // awaiting acknowledgment of the terminal status
		}
		if !i.busy && (unwanted || i.Status.Phase.Ended() && !i.gone) {
			if i.attaching {
				i.destroyPending = true
				i.destroyCtx = ctx
				continue
			}
			a.destroy(ctx, i)
		}
	}
}

// unwanted reports whether the server has said that a VM should not exist.
func (a *Agent) unwanted(id string) bool { return a.wanted != nil && !a.wanted[id] }

// destroy removes a VM in the background. The caller holds the lock and ensures
// no Backend.Attach is active for i. When it fails, the next sweep tries again.
func (a *Agent) destroy(ctx context.Context, i *instance) {
	if a.unwanted(i.Spec.ID) || i.Unwanted {
		i.cancel()
	}
	i.busy = true
	i.destroyPending = false
	i.destroyCtx = nil
	id, gone, destroyed := i.Spec.ID, i.gone, i.destroyed
	go func() {
		// Persist cancellation (or invalidate the stale record on failure)
		// before destroying so a restart mid-Destroy cannot replay old state.
		a.mu.Lock()
		needPersist := i.Unwanted && !gone && !destroyed && i.save != nil && i.seq > i.savedSeq
		a.mu.Unlock()
		if needPersist {
			_ = a.persist(i, false)
		}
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
		var removeDone, removeRecord bool
		var wakeWait chan struct{}
		a.mu.Lock()
		if err == nil {
			i.gone = true
			if !gone && a.Cache != nil {
				go a.Cache.Ended(id)
			}
			if a.unwanted(id) || i.Unwanted {
				i.destroyed = true
				removeDone = true
				removeRecord = !destroyed
			}
		}
		if !removeDone {
			i.busy = false
			wakeWait = i.attachWait
			i.attachWait = nil
			a.mu.Unlock()
			if wakeWait != nil {
				close(wakeWait)
			}
			return // either destroy failed or the server still has to hear how it ended
		}
		a.mu.Unlock()

		if removeRecord {
			// Remove the record under saveMu so a concurrent persist can never
			// recreate it after deletion, and without holding Agent.mu.
			i.saveMu.Lock()
			if err := os.Remove(a.recordPath(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
				a.Log.Error("could not remove a VM record", "instance", id, "error", err)
			}
			i.saveMu.Unlock()
		}

		a.mu.Lock()
		i.busy = false
		wakeWait = i.attachWait
		i.attachWait = nil
		// A sweep can finish while apply is configuring the backend without
		// the lock. Keep the terminal status until the server drops this ID,
		// or the same sync response can start the destroyed VM again.
		if a.wanted[id] {
			i.set(api.PhaseFailed, "the VM was already removed")
		} else {
			delete(a.instances, id)
		}
		a.poke()
		a.mu.Unlock()
		if wakeWait != nil {
			close(wakeWait)
		}
	}()
}

// refusedFor is how long a refused job has to end by itself, which it does if its
// runner is told to stop.
const refusedFor = time.Minute

// readyPollTimeout is how long a Ready VM without an assignment handed out may
// go without an active assignment long poll before its helper is considered
// stalled. Spanning three poll cycles exceeds the guest client's 2*MaxPoll
// timeout and retry backoff across an agent restart.
const readyPollTimeout = 3 * api.MaxPoll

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
			case i.Status.Phase == api.PhaseReady && i.HandedAt.IsZero() && i.pollsInFlight == 0:
				since := i.lastPoll
				if since.IsZero() {
					since = i.CreatedAt
				}
				if !since.IsZero() && now.Sub(since) > readyPollTimeout {
					fail(i, "the guest helper stopped polling for work")
				}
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
		case i.Status.Phase.Ended() || i.Unwanted || a.unwanted(v.ID):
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
