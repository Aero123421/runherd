package agent

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/scheduler"
	"github.com/Aero123421/runherd/internal/vm"
)

// SyncSession numbers both startup probes and complete inventories in order.
// The host passes the session to the agent after the hypervisor is ready.
type SyncSession struct {
	generation uint64
	session    string
	seq        uint64
}

// Stamp assigns the next sequence number before sending a report.
func (s *SyncSession) Stamp(r *api.SyncRequest) {
	if s.session == "" {
		s.session = id.New("ses")
	}
	s.seq++
	r.Generation, r.Session, r.Seq = s.generation, s.session, s.seq
}

// Options are the parts an agent is made of.
type Options struct {
	Link    *Link
	Session SyncSession
	VMDir   string // records of running VMs
	Backend vm.Backend
	// GuestBinary returns the runherd-guest program for a platform.
	GuestBinary func(api.Platform) (string, error)
	// Facts describes the machine; State its present condition apart from images.
	Facts func(ctx context.Context) (api.Facts, error)
	State func() api.AgentState
	// Wake is signalled when State has changed. It may be nil.
	Wake <-chan struct{}
	// Space measures the disk that the VMs write to. It may be nil.
	Space func() (hostinfo.Disk, error)
	// Cache serves guests below /guest/v1/cache/ and volumes. It may be nil.
	Cache Cache
	Log   *slog.Logger
}

// Cache is what guests can reach apart from their own work.
type Cache interface {
	// ServeHTTP answers everything outside /guest/v1/. Such requests carry no
	// token of the VM: their address is signed, by the cache itself (/blobs/) or
	// by gitlab-runner (S3).
	http.Handler
	// ServeGuest answers a request below /guest/v1/cache/. The caller has
	// checked which VM it is and has removed its token.
	ServeGuest(w http.ResponseWriter, r *http.Request, instance string)
	// PrepareVolume finds a cached volume, brings it onto this machine, and pins
	// it until finish is called. The path is empty when there is none. Passing
	// true to finish keeps the pin until the VM ends and logs the restore once;
	// passing false releases this caller's pin without logging.
	PrepareVolume(ctx context.Context, instance string, req api.AttachRequest) (resp api.AttachResponse, path string, finish func(attached bool), err error)
	// Ended is called once a VM is gone.
	Ended(instance string)
	// Lines are printed at the end of the VM's job.
	Lines(instance string) []string
	// Tiers reports the fill level.
	Tiers() []api.TierState
	// SetReplicas replaces the desired background cache replicas for this machine.
	SetReplicas(specs []api.ReplicaSpec)
}

// Agent is a running agent.
type Agent struct {
	Options
	wake  chan struct{} // capacity 1
	reach *api.Reach    // of the last response, nil before the first; only sync uses it

	mu             sync.Mutex
	instances      map[string]*instance
	revision       string          // of the last response that was applied
	wanted         map[string]bool // instances in it; nil before the first
	lastSigningKey string          // signing key of the last image update applied with active backends
	proxy          *api.Proxy      // for guests
	tunnels        map[string]bool // being opened
	guestURL       string
}

// New adopts VMs that a previous process left running.
func New(ctx context.Context, o Options) (*Agent, error) {
	a := &Agent{Options: o, wake: make(chan struct{}, 1), instances: map[string]*instance{}, tunnels: map[string]bool{}}
	return a, a.adopt(ctx)
}

// poke makes the sync loop report again.
func (a *Agent) poke() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// VMs returns how many VMs there are.
func (a *Agent) VMs() (n int) {
	_, n = a.Usage()
	return n
}

// Usage returns the resources reserved by all non-destroyed VMs and their count.
// CPUReserveMilli is resolved per VM using the current CPURatio for legacy VMs.
func (a *Agent) Usage() (api.Resources, int) {
	var cpuRatio float64
	if a.State != nil {
		cpuRatio = a.State().CPURatio
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var sm scheduler.Machine
	sm.CPURatio = cpuRatio
	var n int
	for _, i := range a.instances {
		if !i.gone {
			sm.Reserve(scheduler.Request{Platform: i.Spec.Platform, Resources: i.Spec.Resources})
			n++
		}
	}
	used := sm.Used
	used.CPUReserveMilli = sm.ReservedMilli()
	return used, n
}

// Run works until ctx ends. VMs go on without it.
func (a *Agent) Run(ctx context.Context) error {
	if a.Session.generation == 0 {
		session, err := a.Link.BeginSync()
		if err != nil {
			return err
		}
		a.Session = session
	}
	listener, address, err := a.Backend.Listen(ctx, api.GuestPort)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.guestURL = address
	a.mu.Unlock()
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return a.serveGuests(ctx, listener) })
	g.Go(func() error { a.watch(ctx); return nil })
	g.Go(func() error { a.keepIdentity(ctx); return nil })
	g.Go(func() error { return a.sync(ctx) })
	if a.Wake != nil {
		g.Go(func() error {
			for {
				select {
				case <-ctx.Done():
					return nil
				case <-a.Wake:
					a.poke()
				}
			}
		})
	}
	return g.Wait()
}

func (a *Agent) keepIdentity(ctx context.Context) {
	for t := time.NewTicker(10 * time.Minute); ; {
		if err := a.Link.renew(ctx); err != nil && ctx.Err() == nil {
			a.Log.Warn("could not renew the certificate, trying again", "error", err)
		}
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// ErrRemoved means the server no longer knows this machine.
var ErrRemoved = errors.New("the server has removed this machine; add it again with a new join token")

// sync keeps one request open to the server. A change on this side cancels the
// request and sends the new state; the server answers when something changes on
// its side.
func (a *Agent) sync(ctx context.Context) error {
	pause, removed := time.Second, 0
	for ctx.Err() == nil {
		req, err := a.request(ctx)
		if err != nil {
			return err
		}
		a.Session.Stamp(&req)
		resp, err := a.poll(ctx, req)
		switch {
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, errPoked):
			continue
		case err == nil:
			pause, removed = time.Second, 0
			a.applyWith(ctx, resp, len(req.Facts.Backends) > 0)
			continue
		case !httpjson.IsCode(err, api.CodeRemoved):
			removed = 0 // other refusals may pass, for example when a clock is set right
		default:
			// This ends all jobs, so be sure.
			if removed++; removed == 3 {
				a.abandon(ctx)
				return ErrRemoved
			}
			pause = time.Second
		}
		a.Log.Warn("cannot work with the server, running jobs go on", "error", err, "retry_in", pause)
		a.Link.reconnect() // a connection keeps the certificate that it began with
		if a.reach != nil {
			a.configure(ctx) // this machine may have come into another network
		}
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
		pause = min(pause*2, 15*time.Second)
	}
	return nil
}

// abandon destroys all VMs: nobody would ever take care of them.
func (a *Agent) abandon(ctx context.Context) {
	for deadline := time.Now().Add(time.Minute); ctx.Err() == nil && time.Now().Before(deadline); {
		a.mu.Lock()
		a.wanted = map[string]bool{}
		a.sweep(ctx)
		left := len(a.instances)
		a.mu.Unlock()
		if left == 0 {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(200 * time.Millisecond):
		}
	}
}

var errPoked = errors.New("the local state has changed")

func (a *Agent) poll(ctx context.Context, req api.SyncRequest) (*api.SyncResponse, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	type result struct {
		resp *api.SyncResponse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		ctx, stop := context.WithTimeout(ctx, api.MaxPoll+20*time.Second)
		defer stop()
		resp := &api.SyncResponse{}
		_, err := a.Link.do(ctx, http.MethodPost, "/agent/v1/sync", req, resp, func(got bool) error {
			if !got || strings.TrimSpace(resp.Revision) == "" || resp.Instances == nil {
				return errors.New("the server gave an incomplete sync response")
			}
			return nil
		})
		done <- result{resp, err}
	}()
	select {
	case r := <-done:
		return r.resp, r.err
	case <-a.wake:
	}
	// The answer may be on its way; it is stale now either way. Changes often
	// come in pairs, so wait a moment for the second.
	cancel(errPoked)
	<-done
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Millisecond):
	}
	select {
	case <-a.wake:
	default:
	}
	return nil, errPoked
}

// request describes this machine as it is now.
func (a *Agent) request(ctx context.Context) (api.SyncRequest, error) {
	facts, err := a.Facts(ctx)
	if err != nil {
		return api.SyncRequest{}, err
	}
	req := api.SyncRequest{Facts: facts, State: a.State(), Instances: []api.InstanceStatus{}, WaitSeconds: int(api.MaxPoll / time.Second)}
	req.State.Images = a.Backend.Images().States()
	if a.Cache != nil {
		req.State.Tiers = a.Cache.Tiers()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	req.Revision = a.revision
	for _, i := range a.instances {
		req.Instances = append(req.Instances, i.status())
	}
	return req, nil
}

// apply works towards what the server wants.
func (a *Agent) apply(ctx context.Context, resp *api.SyncResponse) {
	a.applyWith(ctx, resp, true)
}

func (a *Agent) applyWith(ctx context.Context, resp *api.SyncResponse, withBackends bool) {
	if resp == nil {
		return
	}
	wanted := make(map[string]bool, len(resp.Instances))
	for _, spec := range resp.Instances {
		wanted[spec.ID] = true
	}
	// Apply cancellations immediately before network configuration or image work
	// so removed VMs stop accepting requests and start tearing down right away.
	a.mu.Lock()
	a.wanted = wanted
	a.sweep(ctx)
	a.mu.Unlock()

	a.reach = &resp.Settings.Reach
	a.configure(ctx)
	if a.Cache != nil {
		a.Cache.SetReplicas(resp.Settings.Replicate)
	}
	if a.shouldUpdateImages(resp.Settings, withBackends) {
		a.Backend.Images().Want(resp.Settings)
	} else if a.Log != nil {
		a.Log.Debug("keeping current images while no hypervisor backend is available")
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	a.proxy = resp.Settings.Proxy
	for _, spec := range resp.Instances {
		i := a.instances[spec.ID]
		if i == nil {
			i = a.create(ctx, spec)
		}
		i.assign(spec.Assignment)
		if i.Status.AssignmentReceived && i.assignment == nil && i.AssignmentID != "" &&
			i.HandedAt.IsZero() && i.Status.Job == nil && i.Status.Phase != api.PhaseRunning &&
			!i.gone && !i.Unwanted {
			if i.set(api.PhaseFailed, "the assignment could not be restored") {
				a.Log.Warn("a VM lost its assignment and cannot be restored", "instance", i.Spec.ID, "assignment", i.AssignmentID)
				a.poke()
			}
		}
		if !i.initPending && !i.destroyed && i.save != nil && i.seq > i.savedSeq {
			a.schedulePersist(i)
		}
	}
	a.sweep(ctx)
	a.revision = resp.Revision
	for _, t := range resp.Tunnels {
		if !a.tunnels[t.ID] {
			a.tunnels[t.ID] = true
			go a.openTunnel(ctx, t)
		}
	}
}

// shouldUpdateImages avoids replacing the image set when a temporary probe
// failure (for example, a locked macOS keychain) caused the agent to report no
// backends, because the server filters Settings.Images by offered backends.
func (a *Agent) shouldUpdateImages(s api.AgentSettings, withBackends bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if withBackends {
		a.lastSigningKey = s.SigningKey
		return true
	}
	if a.lastSigningKey != "" && s.SigningKey != a.lastSigningKey {
		a.lastSigningKey = s.SigningKey
		return true
	}
	return false
}

func (a *Agent) configure(ctx context.Context) {
	if err := a.Backend.Configure(ctx, *a.reach); err != nil {
		a.Log.Error("could not apply the network settings", "error", err)
	}
}
