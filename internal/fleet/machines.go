package fleet

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/scheduler"
	"github.com/Aero123421/runherd/internal/store"
)

// AddAgent makes a newly enrolled machine known.
func (f *Fleet) AddAgent(ctx context.Context, row *store.Agent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uncertain != nil {
		return f.uncertainErr()
	}
	cp := cloneAgent(row)
	if err := f.noteWriteError(f.db.PutAgent(ctx, cp)); err != nil {
		return err
	}
	f.agents[cp.ID] = newAgent(cp)
	f.touch()
	return nil
}

// EnrollAgent atomically consumes a join token, stores the new agent, and
// appends its required audit event in the store before making the machine
// visible in memory. The store transaction runs without holding f.mu so fleet
// traffic does not stall behind database locks.
func (f *Fleet) EnrollAgent(
	ctx context.Context,
	tokenID string,
	check func(*store.JoinToken) error,
	candidate *store.Agent,
	audit func(*store.JoinToken, *store.Agent) (*api.AuditEvent, error),
) (*store.JoinToken, *store.Agent, error) {
	f.mu.Lock()
	if f.uncertain != nil {
		err := f.uncertainErr()
		f.mu.Unlock()
		return nil, nil, err
	}
	f.mu.Unlock()

	tok, row, err := f.db.EnrollAgent(ctx, tokenID, check, candidate, audit)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err != nil {
		return nil, nil, f.noteWriteError(err)
	}
	f.agents[row.ID] = newAgent(cloneAgent(row))
	if f.uncertain != nil {
		// The store transaction already committed; reflect it in memory while
		// returning a non-retryable uncertain error (never ErrNotLeader on PG).
		return nil, nil, uncertainError{err: store.ErrCommitUncertain}
	}
	f.touch()
	return tok, cloneAgent(row), nil
}

// UpdateAgent changes a machine's stored record: labels, drain, certificates.
func (f *Fleet) UpdateAgent(ctx context.Context, id string, change func(*store.Agent) error) (*store.Agent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uncertain != nil {
		return nil, f.uncertainErr()
	}
	a := f.agents[id]
	if a == nil {
		return nil, store.ErrNotFound
	}
	row, err := f.db.UpdateAgent(ctx, id, change)
	if err != nil {
		return nil, f.noteWriteError(err)
	}
	row.Facts, row.State = a.row.Facts, a.row.State
	a.row = row
	a.poke()
	f.touch()
	return cloneAgent(row), nil
}

// Agent returns a machine's record, or nil.
func (f *Fleet) Agent(id string) *store.Agent {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a := f.agents[id]; a != nil {
		return cloneAgent(a.row)
	}
	return nil
}

func cloneFacts(in api.Facts) api.Facts {
	out := in
	if in.Backends != nil {
		out.Backends = make([]api.BackendFacts, len(in.Backends))
		for idx, b := range in.Backends {
			b.Guests = slices.Clone(b.Guests)
			b.MaxPerOS = maps.Clone(b.MaxPerOS)
			out.Backends[idx] = b
		}
	}
	return out
}

func cloneAgentState(in api.AgentState) api.AgentState {
	out := in
	out.GPUs = maps.Clone(in.GPUs)
	out.Images = slices.Clone(in.Images)
	out.Tiers = slices.Clone(in.Tiers)
	return out
}

func cloneAgent(row *store.Agent) *store.Agent {
	cp := *row
	cp.Labels = maps.Clone(row.Labels)
	cp.Facts = cloneFacts(row.Facts)
	cp.State = cloneAgentState(row.State)
	return &cp
}

func cloneInstance(i store.Instance) store.Instance {
	i.Machines = maps.Clone(i.Machines)
	i.Assignment = slices.Clone(i.Assignment)
	if i.Report != nil {
		r := *i.Report
		i.Report = &r
	}
	if i.Result != nil {
		r := *i.Result
		i.Result = &r
	}
	return i
}

// RemoveAgent forgets a machine. Its certificate stops working and its VMs count
// as gone.
func (f *Fleet) RemoveAgent(ctx context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uncertain != nil {
		return f.uncertainErr()
	}
	a := f.agents[id]
	if a == nil {
		return store.ErrNotFound
	}
	// A previous removal may have committed without a reply. Reconcile
	// memory with the missing row but surface the mismatch to the caller.
	err := f.noteWriteError(f.db.DeleteAgent(ctx, id))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	a.poke()
	delete(f.agents, id)
	f.touch()
	return err
}

// Machines describes all machines for people.
func (f *Fleet) Machines() []api.Machine {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	out := make([]api.Machine, 0, len(f.agents))
	for _, a := range f.agents {
		m := api.Machine{
			ID: a.row.ID, Name: a.row.Name, Labels: maps.Clone(a.row.Labels),
			Online: (!a.unsynced || a.heard) && a.online(now), LastSeen: a.lastSeen(), Drained: a.row.Drained, DrainReason: a.row.DrainReason,
			Facts: cloneFacts(a.row.Facts), State: cloneAgentState(a.row.State), NoGitHubSince: a.noGitHub,
		}
		if until := f.restUntilFor(a); now.Before(until) {
			m.RestingSince, m.RestingUntil, m.RestReason = f.restingSinceFor(a), until, a.failure
		}
		sm := &scheduler.Machine{Room: a.row.State.Room, CPURatio: a.row.State.CPURatio, MaxVCPUs: a.row.State.MaxVCPUs}
		if b := a.row.State.Building; b.CPU > 0 {
			sm.ReserveBuild(b)
		}
		for _, i := range f.byAgent[a.row.ID] {
			sm.Reserve(f.requestFor(a, i))
			m.Instances++
		}
		m.Used = sm.Used
		m.Used.CPUReserveMilli = sm.ReservedMilli()
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b api.Machine) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

// Blocked explains why a size cannot start right now: per machine, one reason.
// never is set when waiting will not help.
func (f *Fleet) Blocked(size string, labels map[string]string) (verdicts []scheduler.Verdict, never bool) {
	s, ok := f.cfg.Sizes[size]
	if !ok {
		return nil, true
	}
	merged, err := config.MergeLabels(s.Machines, labels)
	if err != nil {
		return []scheduler.Verdict{{Reason: err.Error(), Never: true}}, true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	r := scheduler.Request{Platform: s.Platform(), Resources: f.sizeResources(s), GPU: s.GPURequest(), Image: s.Image, Labels: merged}
	machines := f.machines()
	never, _ = scheduler.Impossible(f.now(), machines, r)
	m, verdicts := scheduler.Pick(f.now(), machines, r)
	if m != nil {
		return nil, false
	}
	return verdicts, never
}

// Size returns the shape behind a label.
func (f *Fleet) Size(name string) (config.Size, bool) {
	s, ok := f.cfg.Sizes[name]
	return s, ok
}

// BootTime is how long recent VMs of this process took to become ready; zero if
// unknown.
func BootTime(i *store.Instance) time.Duration {
	if i.ReadyAt.IsZero() || i.PlacedAt.IsZero() {
		return 0
	}
	return i.ReadyAt.Sub(i.PlacedAt)
}
