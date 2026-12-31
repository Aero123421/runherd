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
	if err := f.noteWriteError(f.db.PutAgent(ctx, row)); err != nil {
		return err
	}
	f.agents[row.ID] = newAgent(row)
	f.touch()
	return nil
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
	cp := *row
	cp.Labels = maps.Clone(row.Labels)
	return &cp, nil
}

// Agent returns a machine's record, or nil.
func (f *Fleet) Agent(id string) *store.Agent {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a := f.agents[id]; a != nil {
		row := *a.row
		return &row
	}
	return nil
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
			ID: a.row.ID, Name: a.row.Name, Labels: a.row.Labels,
			Online: (!a.unsynced || a.heard) && a.online(now), LastSeen: a.seen, Drained: a.row.Drained, DrainReason: a.row.DrainReason,
			Facts: a.row.Facts, State: a.row.State, NoGitHubSince: a.noGitHub, Used: a.row.State.Building,
		}
		if now.Before(a.restUntil) {
			m.RestingSince, m.RestingUntil, m.RestReason = a.failedAt, a.restUntil, a.failure
		}
		for _, i := range f.byAgent[a.row.ID] {
			m.Used = m.Used.Add(f.floorResources(i.Resources, i.Image))
			m.Instances++
		}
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
	f.mu.Lock()
	defer f.mu.Unlock()
	r := scheduler.Request{Platform: s.Platform(), Resources: f.sizeResources(s), Image: s.Image, Labels: labels}
	never, _ = scheduler.Impossible(f.now(), f.machines(), r)
	m, verdicts := scheduler.Pick(f.now(), f.machines(), r)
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
