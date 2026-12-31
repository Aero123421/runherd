// Package fleet owns the VMs: it decides which exist, places them on machines
// and follows each until it is gone.
//
// Everything here is level-triggered. Agents report complete states, Sync answers
// with complete states, and callers look at Instances after each change instead
// of receiving events. A lost message or a restart therefore only costs time.
package fleet

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/scheduler"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

const (
	// offlineAfter is how long an agent may be silent. It polls every MaxPoll.
	offlineAfter = api.MaxPoll + 15*time.Second
	// abandonAfter is when VMs without a job on a silent machine are given up,
	// so that their jobs can start elsewhere.
	abandonAfter = 90 * time.Second
	// forgetAfter is when even running VMs on a silent machine count as gone.
	// GitHub gave their jobs up long before.
	forgetAfter = 24 * time.Hour
	// lingerAfter is how long a VM may stay once its job is done.
	lingerAfter = time.Minute
	// lastSeenEvery limits how often LastSeen is written to the database.
	lastSeenEvery = time.Minute
	// holdAfter is how long a job waits before a machine is kept free for it.
	holdAfter = 2 * time.Minute
	// warmFor is how long a VM waits for a job before a fresh one replaces it,
	// which then has the current image.
	warmFor = 24 * time.Hour

	keyPaused = "paused"
)

// Config is what the fleet needs from server.yaml.
type Config struct {
	Sizes map[string]config.Size
	Warm  map[string]config.Warm
	Jobs  config.Jobs
	// Settings returns what an agent should know apart from its VMs. It must not
	// call back into the fleet.
	Settings func(a *store.Agent) api.AgentSettings
}

// Fleet is safe for concurrent use.
type Fleet struct {
	db     *store.Store
	box    *secrets.Box
	cfg    Config
	log    *slog.Logger
	now    func() time.Time
	opened time.Time

	mu      sync.Mutex
	agents  map[string]*agent
	live    map[string]*store.Instance
	paused  *api.Pause
	wakes   map[string]chan struct{} // closed at the next change, by Changed's key
	tunnels map[string]*tunnel
}

type agent struct {
	row     *store.Agent
	session string
	seq     uint64
	polls   int       // requests being held right now
	seen    time.Time // last request
	saved   time.Time // last write of LastSeen
	wake    chan struct{}

	failures  int       // since a job started here
	failedAt  time.Time // the last of them
	failure   string    // and its reason
	restUntil time.Time
	noGitHub  time.Time         // since when runners here do not get through to GitHub
	messages  map[string]string // last message per instance, for people
}

func (a *agent) online(now time.Time) bool {
	return a.polls > 0 || now.Sub(a.seen) < offlineAfter
}

// free reports whether the machine takes jobs at the moment, room or not.
func (a *agent) free(now time.Time) bool {
	return a.online(now) && !a.row.Drained && a.row.State.Accepting
}

// Open loads the fleet from the database.
func Open(ctx context.Context, db *store.Store, box *secrets.Box, cfg Config, log *slog.Logger) (*Fleet, error) {
	f := &Fleet{
		db: db, box: box, cfg: cfg, log: log, now: time.Now, opened: time.Now(),
		agents: map[string]*agent{}, live: map[string]*store.Instance{},
		wakes: map[string]chan struct{}{}, tunnels: map[string]*tunnel{},
	}
	rows, err := db.Agents(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		f.agents[r.ID] = newAgent(r)
	}
	live, err := db.LiveInstances(ctx)
	if err != nil {
		return nil, err
	}
	for _, i := range live {
		f.live[i.ID] = i
		if i.State == api.InstancePending {
			// It has the image, size and labels of an earlier configuration.
			// Whoever wants it asks again.
			if err := f.end(ctx, i, "the server started anew before a machine had room"); err != nil {
				return nil, err
			}
		}
	}
	b, err := db.Get(ctx, keyPaused)
	if err == nil {
		err = json.Unmarshal(b, &f.paused)
	} else if errors.Is(err, store.ErrNotFound) {
		err = nil
	}
	return f, err
}

func newAgent(row *store.Agent) *agent {
	// Give agents time to come back after a server restart before their VMs are
	// given up.
	return &agent{row: row, seen: time.Now(), wake: make(chan struct{}), messages: map[string]string{}}
}

// Since returns how long ago t was, counted from the start of this process at most:
// what an earlier one wrote may come from a clock that was wrong, or this one is.
// Times from this process keep the monotonic clock, so they are not in UTC.
func (f *Fleet) Since(t time.Time) time.Duration {
	now := f.now()
	if t.After(now) || t.Before(f.opened) {
		t = f.opened
	}
	return now.Sub(t)
}

// Machines is the Changed key for machines that come, go, or become able to run
// something else.
const Machines = "machines"

// Changed returns a channel that closes at the next change to an owner's
// instances, or at any change when owner is empty. An owner is a scale set or a
// GitLab group. Ask for the channel before looking at the state.
func (f *Fleet) Changed(owner string) <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.wakes[owner] == nil {
		f.wakes[owner] = make(chan struct{})
	}
	return f.wakes[owner]
}

func owner(i *store.Instance) string { return i.ScaleSetID + i.Group }

// touch wakes everyone who waits for a change.
func (f *Fleet) touch() {
	for _, w := range f.wakes {
		close(w)
	}
	clear(f.wakes)
}

// touched wakes those whom a change to i concerns.
func (f *Fleet) touched(i *store.Instance) {
	for _, key := range []string{"", owner(i)} {
		if w := f.wakes[key]; w != nil {
			close(w)
			delete(f.wakes, key)
		}
	}
	f.poke(i.AgentID)
}

// poke makes an agent look at its instances.
func (f *Fleet) poke(agentID string) {
	if a := f.agents[agentID]; a != nil {
		a.poke()
	}
}

// Refresh makes every agent fetch its settings again, after something changed
// that Config.Settings reads.
func (f *Fleet) Refresh() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.agents {
		a.poke()
	}
}

func (a *agent) poke() {
	close(a.wake)
	a.wake = make(chan struct{})
}

// save writes an instance and keeps the copy in memory in step. A failed write
// leaves both as they were.
func (f *Fleet) save(ctx context.Context, i *store.Instance, change func(*store.Instance)) error {
	c := *i
	change(&c)
	if c.State == api.InstanceGone {
		// This comes first, because nobody looks after a VM that is gone. ctx can end in
		// between: agents break off their request when they have news.
		if err := f.db.AbortUploads(ctx, i.ID); err != nil {
			return err
		}
	}
	if err := f.db.PutInstance(ctx, &c); err != nil {
		return err
	}
	a := f.agents[i.AgentID]
	if a != nil && c.HadJob() && !i.HadJob() {
		a.failures, a.restUntil = 0, time.Time{}
	}
	if a != nil && reached(&c) && !reached(i) {
		a.noGitHub = time.Time{}
	}
	*i = c
	if c.State == api.InstanceGone {
		delete(f.live, i.ID)
		if a != nil {
			delete(a.messages, i.ID)
		}
	}
	f.touched(i)
	return nil
}

// reached reports whether a VM's runner got through to GitHub.
func reached(i *store.Instance) bool {
	return i.Purpose == api.PurposeGitHub && (i.Listening || i.HadJob())
}

// Launch is a request for one VM.
type Launch struct {
	Purpose    api.Purpose
	Size       string
	TargetID   string
	ScaleSetID string
	App        string
	Group      string
	SSHKey     string
	Machines   map[string]string
	Prefer     []string // machine IDs
	// Max is how many VMs of the App, or of GitLab, may have a machine at a time.
	// More of them wait. 0: any number.
	Max int
}

// Launch asks for a VM. It takes a warm one when there is one, and otherwise
// starts a new one as soon as a machine has room.
func (f *Fleet) Launch(ctx context.Context, l Launch) (store.Instance, error) {
	size, ok := f.cfg.Sizes[l.Size]
	if !ok {
		return store.Instance{}, fmt.Errorf("there is no size %q", l.Size)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	i := &store.Instance{
		ID: id.New("ins"), Purpose: l.Purpose, Size: l.Size,
		Platform: size.Platform(), Resources: size.Resources(), Image: size.Image,
		Machines: l.Machines, TargetID: l.TargetID, ScaleSetID: l.ScaleSetID, App: l.App, Group: l.Group,
		SSHKey: l.SSHKey, Max: l.Max, State: api.InstancePending, CreatedAt: f.now(),
	}
	if w := f.warm(i); w != nil && !f.full(i) {
		err := f.claim(ctx, w, i)
		return *w, err
	}
	if err := f.save(ctx, i, func(*store.Instance) {}); err != nil {
		return store.Instance{}, err
	}
	f.live[i.ID] = i
	err := f.place(ctx, l.Prefer...)
	return *i, err
}

// warm finds a VM that may stand in for one that has yet to start: ready ones
// first, then the oldest.
func (f *Fleet) warm(pending *store.Instance) *store.Instance {
	now := f.now()
	var best *store.Instance
	for _, i := range f.live {
		if i.Purpose != api.PurposeWarm || i.Size != pending.Size || (i.State != api.InstanceReady && i.State != api.InstanceBooting) {
			continue
		}
		a := f.agents[i.AgentID]
		if a == nil || !a.free(now) || now.Before(a.restUntil) || !hasLabels(a.row.Labels, pending.Machines) {
			continue
		}
		if best == nil || (i.State == api.InstanceReady) != (best.State == api.InstanceReady) && i.State == api.InstanceReady ||
			i.State == best.State && i.CreatedAt.Before(best.CreatedAt) {
			best = i
		}
	}
	return best
}

// claim gives a warm VM to whoever waits for the pending one.
func (f *Fleet) claim(ctx context.Context, warm, pending *store.Instance) error {
	return f.save(ctx, warm, func(i *store.Instance) {
		i.Purpose, i.TargetID, i.ScaleSetID, i.App = pending.Purpose, pending.TargetID, pending.ScaleSetID, pending.App
		i.Group, i.SSHKey, i.Max = pending.Group, pending.SSHKey, pending.Max
	})
}

// full reports whether as many VMs have a machine as the limit for i allows.
func (f *Fleet) full(i *store.Instance) bool { return f.placed().full(i) }

// share counts the VMs that have a machine, for limits on their number.
type share map[[2]string]int

func (f *Fleet) placed() share {
	s := share{}
	for _, v := range f.live {
		if v.Placed() {
			s.add(v)
		}
	}
	return s
}

func (s share) add(i *store.Instance) { s[[2]string{string(i.Purpose), i.App}]++ }

func (s share) full(i *store.Instance) bool {
	return i.Max > 0 && s[[2]string{string(i.Purpose), i.App}] >= i.Max
}

// alike reports whether two VMs need the same of a machine.
func alike(a, b *store.Instance) bool {
	return a.Purpose == b.Purpose && a.Size == b.Size && a.Platform == b.Platform && a.Resources == b.Resources &&
		a.Image == b.Image && maps.Equal(a.Machines, b.Machines)
}

func hasLabels(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

func request(i *store.Instance) scheduler.Request {
	return scheduler.Request{Platform: i.Platform, Resources: i.Resources, Image: i.Image, Labels: i.Machines}
}

// machines is the scheduler's view of all agents.
func (f *Fleet) machines() []*scheduler.Machine {
	now := f.now()
	out := make([]*scheduler.Machine, 0, len(f.agents))
	byID := map[string]*scheduler.Machine{}
	for _, a := range f.agents {
		m := &scheduler.Machine{
			ID: a.row.ID, Name: a.row.Name, Labels: a.row.Labels,
			Accepting: true, RestUntil: a.restUntil,
			Room: a.row.State.Room, CPURatio: a.row.State.CPURatio, MaxVMs: a.row.State.MaxVMs,
		}
		switch {
		case !a.online(now):
			m.Accepting, m.Reason = false, "is offline"
		case a.row.Drained:
			m.Accepting, m.Reason = false, "is drained"
		case !a.row.State.Accepting:
			m.Accepting, m.Reason = false, a.row.State.Reason
		}
		for _, b := range a.row.Facts.Backends {
			for _, p := range b.Guests {
				m.Guests = append(m.Guests, scheduler.Guest{Platform: p, Max: b.MaxPerOS[p.OS]})
			}
		}
		for _, img := range a.row.State.Images {
			if img.Phase == "ready" {
				m.Images = append(m.Images, img.Name)
			}
		}
		if b := a.row.State.Building; b.CPU > 0 { // a VM as well, but not one of ours
			m.Reserve(scheduler.Request{Resources: b})
		}
		out = append(out, m)
		byID[m.ID] = m
	}
	for _, i := range f.live {
		if m := byID[i.AgentID]; m != nil {
			m.Reserve(request(i))
		}
	}
	return out
}

// queue orders pending VMs. Everyone who waits gets a turn before anyone gets
// another, counting the VMs they already have: a repository with 200 jobs does
// not keep one with a single job waiting. Warm VMs only get what is left.
func (f *Fleet) queue(pending []*store.Instance) []*store.Instance {
	has := map[string]int{}
	for _, i := range f.live {
		if i.Placed() {
			has[owner(i)]++
		}
	}
	slices.SortFunc(pending, func(a, b *store.Instance) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	turn := make(map[*store.Instance]int, len(pending))
	for _, i := range pending {
		turn[i] = has[owner(i)]
		has[owner(i)]++
		if i.Purpose == api.PurposeWarm {
			turn[i] = math.MaxInt
		}
	}
	slices.SortStableFunc(pending, func(a, b *store.Instance) int { return cmp.Compare(turn[a], turn[b]) })
	return pending
}

// place puts pending VMs on machines.
func (f *Fleet) place(ctx context.Context, prefer ...string) error {
	if f.paused != nil {
		return nil
	}
	var pending []*store.Instance
	for _, i := range f.live {
		if i.State == api.InstancePending {
			pending = append(pending, i)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	now, machines := f.now(), f.machines()
	helped := map[api.Platform]bool{}
	wanted := map[string]bool{} // machines that a job waits for
	has := f.placed()
	var nowhere []*store.Instance // one of each kind that fits nowhere, for then no other does
	for _, i := range f.queue(pending) {
		if has.full(i) || slices.ContainsFunc(nowhere, func(v *store.Instance) bool { return alike(v, i) }) {
			continue
		}
		// It had to wait for its turn, so there may be a warm one by now.
		// gitlab-runner has the ID of its VM already and cannot use another.
		if w := f.warm(i); w != nil && i.Purpose == api.PurposeGitHub {
			if err := f.claim(ctx, w, i); err != nil {
				return err
			}
			if err := f.end(ctx, i, "a VM that was ready took its place"); err != nil {
				return err
			}
			has.add(w)
			continue
		}
		r, from := request(i), machines
		if i.Purpose == api.PurposeWarm {
			from = slices.DeleteFunc(slices.Clone(machines), func(m *scheduler.Machine) bool { return wanted[m.ID] })
		}
		m, _ := scheduler.Pick(now, from, r, prefer...)
		if m == nil && i.Purpose != api.PurposeWarm {
			possible := false
			for _, m := range machines {
				if m.Could(now, r) {
					wanted[m.ID], possible = true, true
				}
			}
			if possible && !helped[i.Platform] {
				helped[i.Platform] = true
				if err := f.makeRoom(ctx, machines, i); err != nil {
					return err
				}
			}
		}
		if m == nil {
			nowhere = append(nowhere, i)
			continue
		}
		m.Reserve(r)
		if err := f.save(ctx, i, func(i *store.Instance) {
			i.AgentID, i.State, i.PlacedAt = m.ID, api.InstanceBooting, f.now()
		}); err != nil {
			return err
		}
		has.add(i)
		f.log.Info("placed VM", "instance", i.ID, "size", i.Size, "machine", m.Name)
	}
	return nil
}

// makeRoom helps the job whose turn it is when it fits nowhere. VMs that wait for
// a job of another size give way. If that is not enough, a machine is kept free
// for it after a while. Otherwise smaller jobs could go on filling every gap.
func (f *Fleet) makeRoom(ctx context.Context, machines []*scheduler.Machine, i *store.Instance) error {
	now, r := f.now(), request(i)
	ending, idle := map[string][]*store.Instance{}, map[string][]*store.Instance{} // by machine
	for _, v := range f.live {
		switch {
		case v.State == api.InstanceEnding:
			ending[v.AgentID] = append(ending[v.AgentID], v)
		case v.Purpose == api.PurposeWarm:
			idle[v.AgentID] = append(idle[v.AgentID], v)
		}
	}
	var hold *scheduler.Machine
	var give []*store.Instance // the fewest that are enough
	for _, m := range machines {
		plan, warm := m.Clone(), idle[m.ID]
		for _, v := range ending[m.ID] {
			plan.Release(request(v))
		}
		n := 0
		for ; !plan.Fits(now, r) && n < len(warm); n++ {
			plan.Release(request(warm[n]))
		}
		if plan.Fits(now, r) && (hold == nil || n < len(give)) {
			hold, give = m, warm[:n]
		}
	}
	for _, v := range give {
		if err := f.end(ctx, v, "it made room for a job"); err != nil {
			return err
		}
	}
	if hold == nil && now.Sub(i.CreatedAt) > holdAfter {
		hold = scheduler.Hold(now, machines, r)
	}
	if hold != nil {
		hold.Reserve(r) // or others would be faster
	}
	return nil
}

// Offered reports whether at least one enrolled machine could ever run a size.
// Its disk does not matter here, because free space comes and goes.
func (f *Fleet) Offered(size string, labels map[string]string) bool {
	s, ok := f.cfg.Sizes[size]
	if !ok {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	need := s.Resources()
	need.DiskGiB = 0
	impossible, _ := scheduler.Impossible(f.now(), f.machines(), scheduler.Request{Platform: s.Platform(), Resources: need, Labels: labels})
	return !impossible
}

// Instances returns copies of the live instances that match, oldest first.
func (f *Fleet) Instances(match func(*store.Instance) bool) []store.Instance {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.Instance
	for _, i := range f.live {
		if match == nil || match(i) {
			out = append(out, *i)
		}
	}
	slices.SortFunc(out, func(a, b store.Instance) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

// Instance returns a copy of a live instance.
func (f *Fleet) Instance(id string) (store.Instance, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, ok := f.live[id]
	if !ok {
		return store.Instance{}, false
	}
	return *i, true
}

// Update changes the fields of a live instance that belong to its owner, such as
// Runner. State changes have their own methods.
func (f *Fleet) Update(ctx context.Context, id string, change func(*store.Instance)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, ok := f.live[id]
	if !ok {
		return store.ErrNotFound
	}
	return f.save(ctx, i, change)
}

// ErrState means the instance is no longer in a state that allows the operation.
var ErrState = errors.New("the VM is not in the right state")

// Assign gives a ready VM its work.
func (f *Fleet) Assign(ctx context.Context, id string, a api.Assignment) error {
	plain, err := json.Marshal(a)
	if err != nil {
		return err
	}
	sealed, err := f.box.Seal("assignment/"+id, plain)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	i, ok := f.live[id]
	if !ok || i.State != api.InstanceReady {
		return ErrState
	}
	return f.save(ctx, i, func(i *store.Instance) {
		i.Assignment, i.State, i.AssignedAt = sealed, api.InstanceAssigned, f.now()
	})
}

// Started records that a job began in the VM. That also brings back a VM that was
// given up because its machine is silent: the VM is evidently alive.
func (f *Fleet) Started(ctx context.Context, id, jobID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, ok := f.live[id]
	if !ok {
		return store.ErrNotFound
	}
	return f.save(ctx, i, func(i *store.Instance) {
		i.JobID = jobID
		if i.Silent {
			revive(i)
		} else if i.State == api.InstanceAssigned {
			i.State = api.InstanceRunning
		}
		if i.StartedAt.IsZero() {
			i.StartedAt = f.now()
		}
	})
}

// revive takes back that a VM was given up.
func revive(i *store.Instance) {
	i.State, i.Failed, i.Silent, i.Reason, i.FinishedAt = api.InstanceRunning, false, false, "", time.Time{}
}

// Finished records that GitHub regards the job in the VM as done. The VM normally
// ends by itself a moment later; Tick ends it when it does not.
func (f *Fleet) Finished(ctx context.Context, id string) error {
	return f.update(ctx, id, func(i *store.Instance) {
		i.RunnerDone = true
		if i.FinishedAt.IsZero() {
			i.FinishedAt = f.now()
		}
	})
}

// RunnerRemoved records that GitHub no longer knows the VM's runner.
func (f *Fleet) RunnerRemoved(ctx context.Context, id string) error {
	return f.update(ctx, id, func(i *store.Instance) { i.RunnerDone = true })
}

// update changes an instance that may be gone already.
func (f *Fleet) update(ctx context.Context, id string, change func(*store.Instance)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i, ok := f.live[id]; ok {
		return f.save(ctx, i, change)
	}
	_, err := f.db.UpdateInstance(ctx, id, func(i *store.Instance) error { change(i); return nil })
	return err
}

// End lets go of a VM, whatever it does. Its agent destroys it.
func (f *Fleet) End(ctx context.Context, id, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, ok := f.live[id]
	if !ok {
		return store.ErrNotFound
	}
	return f.end(ctx, i, reason)
}

func (f *Fleet) end(ctx context.Context, i *store.Instance, reason string) error {
	if i.State == api.InstanceEnding {
		if !i.Silent {
			return nil
		}
		// Not only its silent machine speaks against it, so it does not come back.
		return f.save(ctx, i, func(i *store.Instance) { i.Silent = false })
	}
	return f.save(ctx, i, func(i *store.Instance) {
		i.State, i.Assignment = api.InstanceEnding, nil
		if i.AgentID == "" {
			i.State, i.GoneAt = api.InstanceGone, f.now().UTC()
		}
		if i.Reason == "" {
			i.Reason = reason
		}
		if i.FinishedAt.IsZero() {
			i.FinishedAt = f.now()
		}
	})
}

// GiveUp ends a VM whose runner got no job although some waited. When the runner
// never got through to GitHub, the next one on that machine would not either.
func (f *Fleet) GiveUp(ctx context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	i, ok := f.live[id]
	if !ok {
		return store.ErrNotFound
	}
	a := f.agents[i.AgentID]
	if a == nil || i.State == api.InstanceEnding || reached(i) {
		return f.end(ctx, i, "GitHub gave its runner no job")
	}
	if a.noGitHub.IsZero() {
		a.noGitHub = f.now()
	}
	return f.broken(ctx, a, i, "its runner did not get through to GitHub")
}

// Pause stops new VMs everywhere, or lets them start again when p is nil.
func (f *Fleet) Pause(ctx context.Context, p *api.Pause) error {
	var b []byte
	if p != nil {
		var err error
		if b, err = json.Marshal(p); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.db.Set(ctx, keyPaused, b); err != nil {
		return err
	}
	f.paused = p
	f.touch()
	return nil
}

// Paused returns why nothing starts, or nil.
func (f *Fleet) Paused() *api.Pause {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.paused
}

// Sync takes an agent's state and returns the one it should have. It waits for a
// difference for as long as the agent allows.
func (f *Fleet) Sync(ctx context.Context, agentID string, req api.SyncRequest) (api.SyncResponse, error) {
	if err := f.observe(ctx, agentID, req); err != nil {
		return api.SyncResponse{}, err
	}
	timeout := time.NewTimer(min(time.Duration(req.WaitSeconds)*time.Second, api.MaxPoll))
	defer timeout.Stop()
	defer f.pollEnds(agentID)
	for {
		resp, wake, err := f.desired(agentID)
		if err != nil || resp.Revision != req.Revision || req.WaitSeconds <= 0 {
			return resp, err
		}
		select {
		case <-wake:
		case <-timeout.C:
			return resp, nil
		case <-ctx.Done():
			return api.SyncResponse{}, ctx.Err()
		}
	}
}

func (f *Fleet) pollEnds(agentID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a := f.agents[agentID]; a != nil {
		a.polls--
		a.seen = f.now()
	}
}

// desired computes an agent's target state. The revision is a hash of it, so it
// means the same before and after a server restart.
func (f *Fleet) desired(agentID string) (api.SyncResponse, <-chan struct{}, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.agents[agentID]
	if a == nil {
		return api.SyncResponse{}, nil, store.ErrNotFound
	}
	resp, err := f.desiredLocked(a)
	return resp, a.wake, err
}

func (f *Fleet) desiredLocked(a *agent) (api.SyncResponse, error) {
	resp := api.SyncResponse{Instances: []api.InstanceSpec{}}
	if f.cfg.Settings != nil {
		resp.Settings = f.cfg.Settings(a.row)
	}
	for _, i := range f.live {
		// Until GitHub has let go of its runner, a job may start in a VM that was
		// given up because its machine was silent.
		if i.AgentID != a.row.ID || i.State == api.InstanceEnding && !(i.Silent && i.Leftover()) {
			continue
		}
		spec := api.InstanceSpec{
			ID: i.ID, Purpose: i.Purpose, Size: i.Size, Platform: i.Platform, Resources: i.Resources,
			Image: i.Image, BootSeconds: int64(f.cfg.Jobs.BootTimeout.D() / time.Second),
		}
		if i.Assignment != nil {
			plain, err := f.box.Open("assignment/"+i.ID, i.Assignment)
			if err != nil {
				return resp, err
			}
			if err := json.Unmarshal(plain, &spec.Assignment); err != nil {
				return resp, err
			}
		}
		resp.Instances = append(resp.Instances, spec)
	}
	slices.SortFunc(resp.Instances, func(a, b api.InstanceSpec) int { return cmp.Compare(a.ID, b.ID) })
	for _, t := range f.tunnels {
		if t.agent == a.row.ID && !t.taken {
			resp.Tunnels = append(resp.Tunnels, t.offer)
		}
	}
	slices.SortFunc(resp.Tunnels, func(a, b api.TunnelOffer) int { return cmp.Compare(a.ID, b.ID) })
	b, err := json.Marshal(resp)
	if err != nil {
		return resp, err
	}
	sum := sha256.Sum256(b)
	resp.Revision = hex.EncodeToString(sum[:12])
	return resp, nil
}

// ErrStale means a later request of the same agent was handled already.
var ErrStale = errors.New("a later request has arrived")

func (f *Fleet) observe(ctx context.Context, agentID string, req api.SyncRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.agents[agentID]
	if a == nil {
		return store.ErrNotFound
	}
	if req.Session == a.session && req.Seq <= a.seq {
		return ErrStale
	}
	current, err := f.desiredLocked(a)
	if err != nil {
		return err
	}
	wasReady := a.row.State.Accepting && a.online(f.now()) && a.row.State.Room == req.State.Room &&
		reflect.DeepEqual(a.row.Facts.Backends, req.Facts.Backends)
	a.session, a.seq, a.seen = req.Session, req.Seq, f.now()
	a.row.Facts, a.row.State = req.Facts, req.State
	if f.now().Sub(a.saved) >= lastSeenEvery {
		if err := f.saveAgent(ctx, a); err != nil {
			return err
		}
	}

	status := make(map[string]*api.InstanceStatus, len(req.Instances))
	for n := range req.Instances {
		status[req.Instances[n].ID] = &req.Instances[n]
	}
	// The agent reports everything it knows, so what it does not report does not
	// exist, unless it has yet to hear of it.
	upToDate := req.Revision == current.Revision
	for _, i := range slices.Collect(maps.Values(f.live)) {
		if i.AgentID != agentID {
			continue
		}
		if err := f.follow(ctx, a, i, status[i.ID], upToDate); err != nil {
			return err
		}
	}
	a.polls++ // Sync undoes this in pollEnds; no error may follow
	if !wasReady && a.row.State.Accepting {
		f.touch()
	}
	if err := f.place(ctx); err != nil {
		f.log.Error("could not place VMs", "error", err)
	}
	return nil
}

func (f *Fleet) saveAgent(ctx context.Context, a *agent) error {
	a.row.LastSeen = a.seen.UTC()
	_, err := f.db.UpdateAgent(ctx, a.row.ID, func(r *store.Agent) error {
		r.Facts, r.State, r.LastSeen = a.row.Facts, a.row.State, a.row.LastSeen
		return nil
	})
	if err == nil {
		a.saved = a.seen
	}
	return err
}

// follow applies what an agent sees of one VM.
func (f *Fleet) follow(ctx context.Context, a *agent, i *store.Instance, s *api.InstanceStatus, upToDate bool) error {
	if s == nil {
		switch {
		case i.State == api.InstanceEnding:
			return f.save(ctx, i, func(i *store.Instance) { i.State, i.GoneAt = api.InstanceGone, f.now().UTC() })
		case upToDate:
			return f.broken(ctx, a, i, "the machine lost the VM")
		}
		return nil
	}
	if s.Message != "" && a.messages[i.ID] != s.Message {
		a.messages[i.ID] = s.Message
		f.log.Info("VM reports", "instance", i.ID, "machine", a.row.Name, "phase", s.Phase, "message", s.Message)
	}
	if i.State == api.InstanceEnding {
		switch {
		case !i.Silent, s.Job == nil && i.Leftover():
			return nil
		case s.Job == nil:
			return f.end(ctx, i, "") // the machine hears of it now
		}
		if err := f.save(ctx, i, revive); err != nil {
			return err
		}
	}
	if s.Job != nil && i.Report == nil {
		if err := f.save(ctx, i, func(i *store.Instance) { i.Report = s.Job }); err != nil {
			return err
		}
	}
	switch s.Phase {
	case api.PhaseReady, api.PhaseRunning:
		if i.State == api.InstanceBooting {
			if err := f.save(ctx, i, func(i *store.Instance) { i.State, i.ReadyAt = api.InstanceReady, f.now() }); err != nil {
				return err
			}
		}
		if s.Listening && !i.Listening {
			return f.save(ctx, i, func(i *store.Instance) { i.Listening = true })
		}
	case api.PhaseExited:
		if err := f.save(ctx, i, func(i *store.Instance) { i.Result = s.Result }); err != nil {
			return err
		}
		if !i.HadJob() && !i.RunnerDone {
			why := "its runner ended without a job"
			if s.Result != nil && s.Result.ExitCode != 0 {
				why += fmt.Sprintf(" (exit code %d)", s.Result.ExitCode)
			}
			return f.broken(ctx, a, i, why)
		}
		return f.end(ctx, i, "")
	case api.PhaseFailed:
		return f.broken(ctx, a, i, s.Message)
	}
	return nil
}

// broken ends a VM that failed by itself. When no job had started in it, the
// machine rests a little so that the replacement goes elsewhere, and longer each
// time until a job starts there. VMs that were there at the last failure may have
// failed for the same reason, so they do not count.
func (f *Fleet) broken(ctx context.Context, a *agent, i *store.Instance, why string) error {
	now, early := f.now(), !i.HadJob()
	if early && i.PlacedAt.After(a.failedAt) {
		a.failures++
		a.failedAt, a.failure = now, why
		a.restUntil = now.Add(min(time.Minute<<min(a.failures-1, 4), 15*time.Minute))
	}
	f.log.Warn("VM failed", "instance", i.ID, "machine", a.row.Name, "reason", why, "before_job", early)
	if err := f.save(ctx, i, func(i *store.Instance) {
		i.Failed, i.Reason = early, why
		i.Silent = !a.online(now) && !i.AssignedAt.IsZero() // no job starts before that
	}); err != nil {
		return err
	}
	return f.end(ctx, i, why)
}

// Run does what no message triggers: timeouts, warm VMs and places that become
// free. It returns when ctx ends.
func (f *Fleet) Run(ctx context.Context) {
	for t := time.NewTicker(2 * time.Second); ; {
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
			if err := f.Tick(ctx); err != nil && ctx.Err() == nil {
				f.log.Error("fleet upkeep failed", "error", err)
			}
		}
	}
}

// Tick runs the upkeep once.
func (f *Fleet) Tick(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.now()
	for _, i := range slices.Collect(maps.Values(f.live)) {
		a := f.agents[i.AgentID]
		if a == nil {
			if i.AgentID != "" { // the machine was removed
				if err := f.save(ctx, i, func(i *store.Instance) {
					i.State, i.GoneAt, i.Assignment, i.Reason = api.InstanceGone, now.UTC(), nil, "the machine was removed"
				}); err != nil {
					return err
				}
			}
			continue
		}
		silent := now.Sub(a.seen)
		if a.polls > 0 {
			silent = 0
		}
		began := i.AssignedAt
		if i.Purpose == api.PurposeGitLab {
			began = i.StartedAt // it may have waited long for a job
		}
		switch {
		case silent > forgetAfter:
			if err := f.save(ctx, i, func(i *store.Instance) {
				i.State, i.GoneAt, i.Assignment, i.Reason = api.InstanceGone, now.UTC(), nil, "the machine disappeared"
			}); err != nil {
				return err
			}
		case silent > abandonAfter && !i.HadJob() && i.State != api.InstanceEnding:
			if err := f.broken(ctx, a, i, "the machine stopped answering"); err != nil {
				return err
			}
		case i.State == api.InstanceBooting && a.session != "" && f.Since(i.PlacedAt) > f.cfg.Jobs.BootTimeout.D()+30*time.Second:
			// The agent notices first; this is for one that does not.
			if err := f.broken(ctx, a, i, "the VM did not start in time"); err != nil {
				return err
			}
		case (i.State == api.InstanceAssigned || i.State == api.InstanceRunning) && !i.FinishedAt.IsZero() && f.Since(i.FinishedAt) > lingerAfter:
			if err := f.end(ctx, i, "the job was finished, the VM was not"); err != nil {
				return err
			}
		case !began.IsZero() && f.Since(began) > f.cfg.Jobs.MaxDuration.D()+time.Minute:
			if err := f.end(ctx, i, "the job ran for too long"); err != nil {
				return err
			}
		}
	}
	if err := f.keepWarm(ctx); err != nil {
		return err
	}
	return f.place(ctx)
}

// keepWarm starts and ends waiting VMs to match the configuration.
func (f *Fleet) keepWarm(ctx context.Context) error {
	now := f.now()
	have := map[string][]*store.Instance{}
	for _, i := range slices.Collect(maps.Values(f.live)) {
		if i.Purpose != api.PurposeWarm || i.State == api.InstanceEnding {
			continue
		}
		if a := f.agents[i.AgentID]; a != nil && a.online(now) && !a.free(now) {
			if err := f.end(ctx, i, "its machine takes no jobs at the moment"); err != nil {
				return err
			}
			continue
		}
		have[i.Size] = append(have[i.Size], i)
	}
	sizes := slices.Sorted(maps.Keys(f.cfg.Warm))
	for s := range have {
		if _, ok := f.cfg.Warm[s]; !ok {
			sizes = append(sizes, s)
		}
	}
	for _, name := range sizes {
		w, size := f.cfg.Warm[name], f.cfg.Sizes[name]
		want := w.Count
		if !w.Hours.Contains(now) || f.paused != nil {
			want = 0
		}
		// The most useful ones first.
		waiting := have[name]
		order := []api.InstanceState{api.InstanceReady, api.InstanceBooting, api.InstancePending}
		slices.SortFunc(waiting, func(a, b *store.Instance) int {
			return cmp.Or(cmp.Compare(slices.Index(order, a.State), slices.Index(order, b.State)), a.CreatedAt.Compare(b.CreatedAt))
		})
		// One at a time, so that there is always one.
		if n := len(waiting); n > 0 && n == want && waiting[n-1].State == api.InstanceReady && now.Sub(waiting[0].ReadyAt) > warmFor {
			if err := f.end(ctx, waiting[0], "a fresh one replaces it"); err != nil {
				return err
			}
			waiting = waiting[1:]
		}
		for n := len(waiting); n < want; n++ {
			i := &store.Instance{
				ID: id.New("ins"), Purpose: api.PurposeWarm, Size: name,
				Platform: size.Platform(), Resources: size.Resources(), Image: size.Image,
				State: api.InstancePending, CreatedAt: now,
			}
			if err := f.save(ctx, i, func(*store.Instance) {}); err != nil {
				return err
			}
			f.live[i.ID] = i
		}
		for n := len(waiting); n > want; n-- {
			if err := f.end(ctx, waiting[n-1], "no longer needed"); err != nil {
				return err
			}
		}
	}
	return nil
}
