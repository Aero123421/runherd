package agent

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/vm"
)

// Options are the parts an agent is made of.
type Options struct {
	Link    *Link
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
	// Volume finds a cached volume and brings it onto this machine. The path is
	// empty when there is none.
	Volume(ctx context.Context, instance string, req api.AttachRequest) (resp api.AttachResponse, path string, err error)
	// Ended is called once a VM is gone.
	Ended(instance string)
	// Lines are printed at the end of the VM's job.
	Lines(instance string) []string
	// Tiers reports the fill level.
	Tiers() []api.TierState
}

// Agent is a running agent.
type Agent struct {
	Options
	wake  chan struct{} // capacity 1
	reach *api.Reach    // of the last response, nil before the first; only sync uses it

	mu        sync.Mutex
	instances map[string]*instance
	revision  string          // of the last response that was applied
	wanted    map[string]bool // instances in it; nil before the first
	proxy     *api.Proxy      // for guests
	tunnels   map[string]bool // being opened
	guestURL  string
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
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, i := range a.instances {
		if !i.gone {
			n++
		}
	}
	return n
}

// Run works until ctx ends. VMs go on without it.
func (a *Agent) Run(ctx context.Context) error {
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
	session := id.New("ses")
	pause, removed := time.Second, 0
	for seq := uint64(1); ctx.Err() == nil; seq++ {
		req, err := a.request(ctx)
		if err != nil {
			return err
		}
		req.Session, req.Seq = session, seq
		resp, err := a.poll(ctx, req)
		switch {
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, errPoked):
			continue
		case err == nil:
			pause, removed = time.Second, 0
			a.apply(ctx, resp)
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
		_, err := a.Link.Do(ctx, http.MethodPost, "/agent/v1/sync", req, resp)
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
	a.reach = &resp.Settings.Reach
	a.configure(ctx)
	a.Backend.Images().Want(resp.Settings)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.proxy = resp.Settings.Proxy
	a.wanted = make(map[string]bool, len(resp.Instances))
	for _, spec := range resp.Instances {
		a.wanted[spec.ID] = true
		i := a.instances[spec.ID]
		if i == nil {
			i = a.create(ctx, spec)
		}
		i.assign(spec.Assignment)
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

func (a *Agent) configure(ctx context.Context) {
	if err := a.Backend.Configure(ctx, *a.reach); err != nil {
		a.Log.Error("could not apply the network settings", "error", err)
	}
}
