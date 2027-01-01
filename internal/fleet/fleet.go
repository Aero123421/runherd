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

	// maxOldSessions bounds superseded session IDs kept per agent to reject
	// delayed requests from earlier processes without unbounded memory.
	maxOldSessions = 64

	// maxRest bounds how long a machine rests after repeated pre-job failures.
	maxRest = 15 * time.Minute

	// maxUnknownDigests caps negative-cached image digests absent from the store.
	maxUnknownDigests = 1024

	keyPaused = "paused"
)

// Config is what the fleet needs from server.yaml.
type Config struct {
	Sizes map[string]config.Size
	Warm  map[string]config.Warm
	Jobs  config.Jobs
	// MinJobs sets opt-in non-preemptive scheduling floors per GitHub App name.
	MinJobs map[string]int
	// MinVMs sets an opt-in non-preemptive scheduling floor for the GitLab pool.
	MinVMs int
	// ImageDiskGiB returns the virtual disk size (in GiB) of the active build
	// of the named image, or 0 when unknown (for example, macOS images built
	// locally on each Mac or images without an active manifest yet). It runs
	// under the fleet's lock, so it must not call back into the fleet or do I/O.
	ImageDiskGiB func(name string) int64
	// Settings returns what an agent should know apart from its VMs. It must not
	// call back into the fleet.
	Settings func(a *store.Agent) api.AgentSettings
	// Saved, when set, runs synchronously after a VM change is written, with its
	// prior and current states. It runs under the fleet's lock, so it must not
	// mutate them, do I/O, or call back into the fleet.
	Saved func(prev, next store.Instance)
}

// Fleet is safe for concurrent use.
type Fleet struct {
	db     *store.Store
	box    *secrets.Box
	cfg    Config
	log    *slog.Logger
	now    func() time.Time
	opened time.Time

	mu             sync.Mutex
	agents         map[string]*agent
	live           map[string]*store.Instance
	byAgent        map[string]map[string]*store.Instance // live instances with non-empty AgentID
	demand         map[string][]time.Time                // adaptive warm pools: last demand time per concurrency level (1..max)
	paused         *api.Pause
	wakes          map[string]chan struct{} // closed at the next change, by Changed's key
	tunnels        map[string]*tunnel
	cacheHints     cacheHints
	imageDisks     imageDiskMap
	imagesDirty    bool
	unknownDigests map[[2]string]bool
	uncertain      error // first store.ErrCommitUncertain; fails closed until restart/takeover
}

type imageDiskMap struct {
	// byDigest maps image name -> digest -> virtual disk size in GiB.
	byDigest map[string]map[string]int64
	// maxUsable maps image name -> max known virtual disk size in GiB among
	// builds agents may legitimately hold (active, retired rollback, or built;
	// excludes unactivated manual imports).
	maxUsable map[string]int64
}

type agent struct {
	row         *store.Agent
	session     string
	seq         uint64
	oldSessions map[string]struct{} // recently superseded session IDs
	oldOrder    []string            // ring buffer backing oldSessions
	oldNext     int                 // next slot to overwrite in oldOrder
	polls       int                 // requests being held right now
	seen        time.Time           // last request
	saved       time.Time           // last write of LastSeen
	wake        chan struct{}
	unsynced    bool // restored from DB; has not sent a complete report in this process yet
	heard       bool // received at least one accepted report in this process
	incomplete  bool // last accepted report had an incomplete inventory

	failures     int       // since a job started here
	failedAt     time.Time // the last of them
	failure      string    // and its reason
	restUntil    time.Time
	restRestored bool              // rest state restored from DB; cap against f.opened on clock jump
	restDirty    bool              // in-memory rest clear has not been persisted yet
	noGitHub     time.Time         // since when runners here do not get through to GitHub
	messages     map[string]string // last message per instance, for people
}

func (a *agent) isStale(req api.SyncRequest) bool {
	session, seq := req.Session, req.Seq
	if a.row.SyncGeneration != 0 || req.Generation != 0 {
		if req.Generation != a.row.SyncGeneration {
			return req.Generation < a.row.SyncGeneration
		}
		return session != a.row.SyncSession || seq <= a.row.SyncSeq || (session == a.session && seq <= a.seq)
	}
	if session == a.session {
		return seq <= a.seq
	}
	_, superseded := a.oldSessions[session]
	return superseded
}

func (a *agent) advanceSession(session string, seq uint64) {
	if session != a.session {
		if a.session != "" {
			if a.oldSessions == nil {
				a.oldSessions = make(map[string]struct{})
			}
			if len(a.oldOrder) < maxOldSessions {
				a.oldOrder = append(a.oldOrder, a.session)
			} else {
				delete(a.oldSessions, a.oldOrder[a.oldNext])
				a.oldOrder[a.oldNext] = a.session
				a.oldNext = (a.oldNext + 1) % maxOldSessions
			}
			a.oldSessions[a.session] = struct{}{}
		}
		a.session = session
	}
	a.seq = seq
}

func (a *agent) online(now time.Time) bool {
	return a.polls > 0 || now.Sub(a.seen) < offlineAfter
}

// lastSeen returns the last verified contact timestamp for display and
// diagnostics: a.seen once this process has accepted a report, otherwise the
// persisted row.LastSeen rather than the restart grace timestamp.
func (a *agent) lastSeen() time.Time {
	if a.heard {
		return a.seen
	}
	return a.row.LastSeen
}

func restDuration(failures int) time.Duration {
	if failures <= 0 {
		return maxRest
	}
	return min(time.Minute<<min(failures-1, 4), maxRest)
}

// restUntilFor returns the machine's effective rest deadline. For state
// restored from the database, it bounds the deadline to f.opened plus the
// maximum backoff for the failure count so a backward clock jump cannot keep a
// machine resting indefinitely.
func (f *Fleet) restUntilFor(a *agent) time.Time {
	if a.restUntil.IsZero() {
		return time.Time{}
	}
	if a.restRestored {
		if limit := f.opened.Add(restDuration(a.failures)); a.restUntil.After(limit) {
			return limit
		}
	}
	return a.restUntil
}

func (f *Fleet) clampRestLocked(a *agent) {
	if !a.restRestored {
		return
	}
	if limit := f.opened.Add(restDuration(a.failures)); !a.restUntil.IsZero() && a.restUntil.After(limit) {
		a.restUntil = limit
		a.restDirty = true
	}
	if !a.failedAt.IsZero() && a.failedAt.After(f.opened) {
		a.failedAt = f.opened
		a.restDirty = true
	}
}

func (f *Fleet) restingSinceFor(a *agent) time.Time {
	if a.restRestored && a.failedAt.After(f.opened) {
		return f.opened
	}
	return a.failedAt
}

// countsAsNewFailure reports whether a pre-job failure on i happened after the
// machine's last recorded failure. When a restored failure timestamp is ahead
// of f.opened (backward clock jump), VMs placed in this process still count
// while pre-restart siblings placed at or before a.failedAt do not double-count.
func (f *Fleet) countsAsNewFailure(a *agent, i *store.Instance, now time.Time) bool {
	if i.PlacedAt.After(a.failedAt) {
		return a.failedAt.IsZero() || !i.PlacedAt.After(now)
	}
	return a.restRestored && a.failedAt.After(f.opened) &&
		!i.PlacedAt.Before(f.opened) && !i.PlacedAt.After(now)
}

// free reports whether the machine takes jobs at the moment, room or not.
func (a *agent) free(now time.Time) bool {
	return !a.incomplete && !a.unsynced && a.online(now) && !a.row.Drained && a.row.State.Accepting
}

// Open loads the fleet from the database.
func Open(ctx context.Context, db *store.Store, box *secrets.Box, cfg Config, log *slog.Logger) (*Fleet, error) {
	cfg.MinJobs = maps.Clone(cfg.MinJobs)
	f := &Fleet{
		db: db, box: box, cfg: cfg, log: log, now: time.Now, opened: time.Now(),
		agents: map[string]*agent{}, live: map[string]*store.Instance{},
		byAgent: map[string]map[string]*store.Instance{},
		wakes:   map[string]chan struct{}{}, tunnels: map[string]*tunnel{},
	}
	rows, err := db.Agents(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		a := newAgent(r)
		a.unsynced = true
		f.agents[r.ID] = a
	}
	if err := f.loadImageDisks(ctx); err != nil {
		return nil, err
	}
	live, err := db.LiveInstances(ctx)
	if err != nil {
		return nil, err
	}
	for _, i := range live {
		if a := f.agents[i.AgentID]; a != nil && i.HadJob() && !i.StartedAt.IsZero() && !a.failedAt.IsZero() &&
			i.StartedAt.After(a.failedAt) {
			// Recover a rest reset whose instance start committed just before a crash.
			a.failures, a.failedAt, a.restUntil, a.failure = 0, time.Time{}, time.Time{}, ""
			a.restRestored = false
			a.restDirty = true
		}
		f.addLive(i)
		if i.State == api.InstancePending {
			// It has the image, size and labels of an earlier configuration.
			// Whoever wants it asks again.
			if err := f.end(ctx, i, "the server started anew before a machine had room"); err != nil {
				return nil, err
			}
		} else if reason, stale := f.staleWarm(i); stale {
			if err := f.end(ctx, i, reason); err != nil {
				return nil, err
			}
		}
	}
	for _, a := range f.agents {
		if a.restDirty {
			if err := f.flushRest(ctx, a); err != nil {
				if errors.Is(err, store.ErrCommitUncertain) {
					return nil, err
				}
				f.log.Warn("could not persist rest update; will retry", "machine", a.row.Name, "error", err)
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
	a := &agent{row: row, seen: time.Now(), wake: make(chan struct{}), messages: map[string]string{}}
	if row.RestFailures > 0 || !row.RestFailedAt.IsZero() || !row.RestUntil.IsZero() || row.RestReason != "" {
		a.failures = max(0, row.RestFailures)
		a.failedAt = row.RestFailedAt
		a.restUntil = row.RestUntil
		a.failure = row.RestReason
		a.restRestored = true
	}
	return a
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
	f.imagesDirty = true
	f.unknownDigests = nil
	for _, a := range f.agents {
		a.poke()
	}
}

func (a *agent) poke() {
	close(a.wake)
	a.wake = make(chan struct{})
}

func (f *Fleet) addLive(i *store.Instance) {
	f.live[i.ID] = i
	f.indexInstance(i)
}

func (f *Fleet) indexInstance(i *store.Instance) {
	if i.AgentID == "" || i.State == api.InstanceGone {
		return
	}
	if f.byAgent == nil {
		f.byAgent = map[string]map[string]*store.Instance{}
	}
	m := f.byAgent[i.AgentID]
	if m == nil {
		m = map[string]*store.Instance{}
		f.byAgent[i.AgentID] = m
	}
	m[i.ID] = i
}

func (f *Fleet) unindexAgent(agentID, instanceID string) {
	if agentID == "" {
		return
	}
	m := f.byAgent[agentID]
	if m == nil {
		return
	}
	delete(m, instanceID)
	if len(m) == 0 {
		delete(f.byAgent, agentID)
	}
}

// noteWriteError fences the fleet after an uncertain commit so subsequent
// operations fail closed instead of acting on potentially stale memory.
func (f *Fleet) noteWriteError(err error) error {
	if err != nil && errors.Is(err, store.ErrCommitUncertain) {
		if f.uncertain == nil {
			f.uncertain = err
			f.touch()
			for _, a := range f.agents {
				a.poke()
			}
			for _, t := range f.tunnels {
				if t.cancel != nil {
					t.cancel()
				}
			}
		}
	}
	return err
}

type uncertainError struct {
	err error
}

func (e uncertainError) Error() string {
	return "fleet stopped after an uncertain commit: " + e.err.Error()
}

func (e uncertainError) Unwrap() error { return e.err }

func (e uncertainError) Uncertain() bool { return true }

func (f *Fleet) uncertainErr() error {
	if f.uncertain == nil {
		return nil
	}
	if f.db.Postgres() {
		return fmt.Errorf("fleet stopped after an uncertain commit: %w", store.ErrNotLeader)
	}
	return uncertainError{err: store.ErrCommitUncertain}
}

// save writes an instance and keeps the copy in memory in step. A failed write
// leaves both as they were.
func (f *Fleet) save(ctx context.Context, i *store.Instance, change func(*store.Instance)) error {
	c := *i
	change(&c)
	if c.State == api.InstanceGone {
		// This comes first, because nobody looks after a VM that is gone. ctx can end in
		// between: agents break off their request when they have news.
		if err := f.noteWriteError(f.db.AbortUploads(ctx, i.ID)); err != nil {
			return err
		}
	}
	if err := f.noteWriteError(f.db.PutInstance(ctx, &c)); err != nil {
		return err
	}
	if resetAgent := f.applySaved(i, c); resetAgent != nil {
		if err := f.flushRest(ctx, resetAgent); err != nil {
			if errors.Is(err, store.ErrCommitUncertain) {
				return err
			}
			f.log.Warn("could not persist rest reset after job start; will retry", "machine", resetAgent.row.Name, "error", err)
		}
	}
	return nil
}

// applySaved updates in-memory state, indexes, Saved observers, and waiters
// after c has been persisted for i. It returns the agent whose rest reset must
// be persisted, or nil.
func (f *Fleet) applySaved(i *store.Instance, c store.Instance) *agent {
	var resetAgent *agent
	a := f.agents[i.AgentID]
	if a != nil && c.HadJob() && !i.HadJob() {
		if a.failures != 0 || !a.failedAt.IsZero() || !a.restUntil.IsZero() || a.failure != "" ||
			a.row.RestFailures != 0 || !a.row.RestFailedAt.IsZero() || !a.row.RestUntil.IsZero() || a.row.RestReason != "" {
			a.failures, a.failedAt, a.restUntil, a.failure = 0, time.Time{}, time.Time{}, ""
			a.restRestored = false
			a.restDirty = true
			resetAgent = a
		}
	}
	if a != nil && reached(&c) && !reached(i) {
		a.noGitHub = time.Time{}
	}
	saved := f.cfg.Saved
	var prev store.Instance
	if saved != nil {
		prev = *i
	}
	prevAgent := i.AgentID
	*i = c
	if c.State == api.InstanceGone {
		delete(f.live, i.ID)
		f.unindexAgent(prevAgent, i.ID)
		if a != nil {
			delete(a.messages, i.ID)
		}
	} else if c.AgentID != prevAgent {
		f.unindexAgent(prevAgent, i.ID)
		f.indexInstance(i)
	}
	if saved != nil {
		saved(prev, c)
	}
	f.touched(i)
	return resetAgent
}

func (f *Fleet) flushRest(ctx context.Context, a *agent) error {
	if !a.restDirty {
		return nil
	}
	row, err := f.db.UpdateAgent(ctx, a.row.ID, func(r *store.Agent) error {
		r.RestFailures = a.failures
		r.RestFailedAt = a.failedAt.UTC()
		r.RestUntil = a.restUntil.UTC()
		r.RestReason = a.failure
		return nil
	})
	if err != nil {
		return f.noteWriteError(err)
	}
	row.Facts, row.State = a.row.Facts, a.row.State
	a.row = row
	a.restDirty = false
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
	mergedLabels, err := config.MergeLabels(size.Machines, l.Machines)
	if err != nil {
		return store.Instance{}, fmt.Errorf("size %q: %w", l.Size, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uncertain != nil {
		return store.Instance{}, f.uncertainErr()
	}
	if f.imagesDirty {
		if err := f.loadImageDisks(ctx); err != nil {
			if ctx.Err() != nil {
				return store.Instance{}, err
			}
			f.log.Warn("could not refresh image disk sizes; keeping cached values", "error", err)
		}
	}
	i := &store.Instance{
		ID: id.New("ins"), Purpose: l.Purpose, Size: l.Size,
		Platform: size.Platform(), Resources: f.sizeResources(size), GPU: size.GPURequest(), Image: size.Image,
		Machines: mergedLabels, TargetID: l.TargetID, ScaleSetID: l.ScaleSetID, App: l.App, Group: l.Group,
		SSHKey: l.SSHKey, Max: l.Max, State: api.InstancePending, CreatedAt: f.now(),
	}
	if f.paused == nil && i.GPU.Count == 0 {
		if w := f.warm(i); w != nil {
			if has := f.placed(); !has.full(i) && !f.warmContended(w, has) {
				err := f.claim(ctx, w, i)
				if err == nil {
					if _, ok := f.adaptiveWarm(w, i.CreatedAt); ok {
						f.recordDemand(i.CreatedAt, w.Size)
					}
				}
				return cloneInstance(*w), err
			}
		}
	}
	if err := f.save(ctx, i, func(*store.Instance) {}); err != nil {
		return store.Instance{}, err
	}
	f.addLive(i)
	claimed, err := f.placeWith(ctx, i, l.Prefer)
	if claimed != nil {
		return cloneInstance(*claimed), err
	}
	return cloneInstance(*i), err
}

// sameSpecFor reports whether warm VM w matches pending request b on agent a.
func (f *Fleet) sameSpecFor(w *store.Instance, a *agent, b *store.Instance) bool {
	return w.Size == b.Size && w.Platform == b.Platform &&
		f.floorResources(w.Resources, w.Image) == f.floorResourcesFor(a, b.Resources, b.Image) &&
		w.GPU == b.GPU && w.Image == b.Image
}

// staleWarm reports whether an idle warm VM no longer matches the configured
// size it was started for.
func (f *Fleet) staleWarm(i *store.Instance) (string, bool) {
	if i.Purpose != api.PurposeWarm || i.HadJob() || i.Runner != "" {
		return "", false
	}
	if i.State != api.InstancePending && i.State != api.InstanceBooting && i.State != api.InstanceReady {
		return "", false
	}
	size, ok := f.cfg.Sizes[i.Size]
	if !ok {
		return "its size is no longer configured", true
	}
	if size.GPU.Count > 0 || i.GPU.Count > 0 {
		return "GPU sizes cannot be kept warm", true
	}
	expected := f.sizeResources(size)
	if i.AgentID != "" {
		if a := f.agents[i.AgentID]; a != nil {
			expected = f.floorResourcesFor(a, size.Resources(), size.Image)
		}
	}
	if i.Platform != size.Platform() || i.Resources != expected || i.Image != size.Image {
		return "its size changed", true
	}
	if w, ok := f.cfg.Warm[i.Size]; ok {
		wantMachines, err := config.MergeLabels(size.Machines, w.Machines)
		if err != nil || !maps.Equal(i.Machines, wantMachines) {
			return "its machine labels changed", true
		}
		if i.AgentID != "" {
			if a := f.agents[i.AgentID]; a != nil && !hasLabels(a.row.Labels, wantMachines) {
				return "its machine no longer matches its labels", true
			}
		}
	} else if !maps.Equal(i.Machines, size.Machines) {
		return "its machine labels changed", true
	}
	return "", false
}

// warm finds a VM that may stand in for one that has yet to start: ready ones
// first, then the oldest.
func (f *Fleet) warm(pending *store.Instance) *store.Instance {
	return f.warmExcluding(pending, nil)
}

func (f *Fleet) warmExcluding(pending *store.Instance, skip map[string]bool) *store.Instance {
	now := f.now()
	var best *store.Instance
	for _, i := range f.live {
		if i.Purpose != api.PurposeWarm || i.HadJob() || i.Runner != "" || (i.State != api.InstanceReady && i.State != api.InstanceBooting) {
			continue
		}
		if skip[i.AgentID] {
			continue
		}
		a := f.agents[i.AgentID]
		if a == nil || a.unsynced || !a.free(now) || now.Before(f.restUntilFor(a)) || !hasLabels(a.row.Labels, pending.Machines) || !hasLabels(a.row.Labels, i.Machines) {
			continue
		}
		if !f.sameSpecFor(i, a, pending) {
			continue
		}
		if _, stale := f.staleWarm(i); stale {
			continue
		}
		if best == nil ||
			(i.State == api.InstanceReady) != (best.State == api.InstanceReady) && i.State == api.InstanceReady ||
			i.State == best.State && (i.CreatedAt.Before(best.CreatedAt) || i.CreatedAt.Equal(best.CreatedAt) && i.ID < best.ID) {
			best = i
		}
	}
	return best
}

func claimFields(i, pending *store.Instance) {
	i.Purpose, i.TargetID, i.ScaleSetID, i.App = pending.Purpose, pending.TargetID, pending.ScaleSetID, pending.App
	i.Group, i.SSHKey, i.Max = pending.Group, pending.SSHKey, pending.Max
	i.Machines = maps.Clone(pending.Machines)
}

func endPendingFields(i *store.Instance, reason string, now time.Time) {
	i.State, i.Assignment = api.InstanceEnding, nil
	if i.AgentID == "" {
		i.State, i.GoneAt = api.InstanceGone, now.UTC()
	}
	if i.Reason == "" {
		i.Reason = reason
	}
	if i.FinishedAt.IsZero() {
		i.FinishedAt = now
	}
}

// claim gives a warm VM to whoever waits for the pending one.
func (f *Fleet) claim(ctx context.Context, warm, pending *store.Instance) error {
	return f.save(ctx, warm, func(i *store.Instance) { claimFields(i, pending) })
}

// claimPending atomically assigns a warm VM to a persisted pending request and
// closes the pending record in one database transaction.
func (f *Fleet) claimPending(ctx context.Context, warm, pending *store.Instance, reason string) error {
	nextWarm := *warm
	claimFields(&nextWarm, pending)
	nextPending := *pending
	endPendingFields(&nextPending, reason, f.now())
	if err := f.noteWriteError(f.db.ClaimInstance(ctx, &nextWarm, &nextPending)); err != nil {
		return err
	}
	f.applySaved(warm, nextWarm)
	f.applySaved(pending, nextPending)
	return nil
}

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

func shareKey(i *store.Instance) [2]string { return [2]string{string(i.Purpose), i.App} }

func (s share) add(i *store.Instance) { s[shareKey(i)]++ }

func (s share) full(i *store.Instance) bool {
	return i.Max > 0 && s[shareKey(i)] >= i.Max
}

func (f *Fleet) hasFloors() bool {
	if f.cfg.MinVMs > 0 {
		return true
	}
	for _, n := range f.cfg.MinJobs {
		if n > 0 {
			return true
		}
	}
	return false
}

func (f *Fleet) floor(i *store.Instance) int {
	switch i.Purpose {
	case api.PurposeGitHub:
		if i.App == "" {
			return 0
		}
		return max(0, f.cfg.MinJobs[i.App])
	case api.PurposeGitLab:
		return max(0, f.cfg.MinVMs)
	default:
		return 0
	}
}

func (f *Fleet) belowFloor(i *store.Instance, has share) bool {
	floor := f.floor(i)
	return floor > 0 && has[shareKey(i)] < floor
}

// warmContended reports whether an eligible pending job could use w's machine,
// so Launch should let placeWith order floors, holds, and room-making first.
func (f *Fleet) warmContended(w *store.Instance, has share) bool {
	a := f.agents[w.AgentID]
	if a == nil {
		return false
	}
	now := f.now()
	var m *scheduler.Machine
	for _, p := range f.live {
		if p.State != api.InstancePending || p.Purpose == api.PurposeWarm || has.full(p) {
			continue
		}
		if !hasLabels(a.row.Labels, p.Machines) {
			continue
		}
		if m == nil {
			m = f.machineFor(now, a, false)
		}
		if m.Could(now, f.request(p)) {
			return true
		}
	}
	return false
}

// alike reports whether two VMs need the same of a machine.
func (f *Fleet) alike(a, b *store.Instance) bool {
	return a.Purpose == b.Purpose && a.Size == b.Size && a.Platform == b.Platform &&
		f.floorResources(a.Resources, a.Image) == f.floorResources(b.Resources, b.Image) &&
		a.GPU == b.GPU && a.Image == b.Image && maps.Equal(a.Machines, b.Machines)
}

func hasLabels(have, want map[string]string) bool {
	for k, v := range want {
		if got, ok := have[k]; !ok || got != v {
			return false
		}
	}
	return true
}

func manifestDiskGiB(b *store.Image) int64 {
	if b == nil || b.Manifest == "" {
		return 0
	}
	var m api.ImageManifest
	if err := json.Unmarshal([]byte(b.Manifest), &m); err != nil || m.DiskGiB <= 0 {
		return 0
	}
	return m.DiskGiB
}

func buildImageDiskMap(rows []*store.Image) imageDiskMap {
	out := imageDiskMap{
		byDigest:  map[string]map[string]int64{},
		maxUsable: map[string]int64{},
	}
	for _, b := range rows {
		d := manifestDiskGiB(b)
		if d <= 0 {
			continue
		}
		if b.Digest != "" {
			if out.byDigest[b.Name] == nil {
				out.byDigest[b.Name] = map[string]int64{}
			}
			if d > out.byDigest[b.Name][b.Digest] {
				out.byDigest[b.Name][b.Digest] = d
			}
		}
		if (b.Active || b.Retired() || b.Recipe != "") && d > out.maxUsable[b.Name] {
			out.maxUsable[b.Name] = d
		}
	}
	return out
}

func (f *Fleet) loadImageDisks(ctx context.Context) error {
	rows, err := f.db.Images(ctx)
	if err != nil {
		return err
	}
	f.imageDisks = buildImageDiskMap(rows)
	f.imagesDirty = false
	f.rebuildUnknownDigests()
	return nil
}

func (f *Fleet) rebuildUnknownDigests() {
	if len(f.unknownDigests) == 0 {
		return
	}
	kept := map[[2]string]bool{}
	for _, a := range f.agents {
		for _, img := range a.row.State.Images {
			if img.Phase != "ready" || img.Digest == "" {
				continue
			}
			if f.imageDisks.byDigest[img.Name][img.Digest] > 0 {
				continue
			}
			kept[[2]string{img.Name, img.Digest}] = true
			if len(kept) >= maxUnknownDigests {
				f.unknownDigests = kept
				return
			}
		}
	}
	if len(kept) == 0 {
		f.unknownDigests = nil
		return
	}
	f.unknownDigests = kept
}

func (f *Fleet) hasUnseenReadyDigest(images []api.ImageState) bool {
	for _, img := range images {
		if img.Phase != "ready" || img.Digest == "" {
			continue
		}
		if f.imageDisks.byDigest[img.Name][img.Digest] > 0 {
			continue
		}
		if !f.unknownDigests[[2]string{img.Name, img.Digest}] {
			return true
		}
	}
	return false
}

func (f *Fleet) markUnknownReadyDigests(images []api.ImageState) {
	for _, img := range images {
		if img.Phase != "ready" || img.Digest == "" {
			continue
		}
		if f.imageDisks.byDigest[img.Name][img.Digest] > 0 {
			continue
		}
		key := [2]string{img.Name, img.Digest}
		if f.unknownDigests[key] {
			continue
		}
		if len(f.unknownDigests) >= maxUnknownDigests {
			f.rebuildUnknownDigests()
			if len(f.unknownDigests) >= maxUnknownDigests {
				f.unknownDigests = map[[2]string]bool{}
			}
		}
		if f.unknownDigests == nil {
			f.unknownDigests = map[[2]string]bool{}
		}
		f.unknownDigests[key] = true
	}
}

func (f *Fleet) imageDiskGiB(name string) int64 {
	if name == "" || f.cfg.ImageDiskGiB == nil {
		return 0
	}
	return max(0, f.cfg.ImageDiskGiB(name))
}

// agentImageDiskGiB returns the conservative virtual disk floor (in GiB) for
// starting image name on agent a: the max of the active build floor and the
// virtual disk size of every ready digest a reports (or maxUsable when a ready
// digest is absent or unknown).
func (f *Fleet) agentImageDiskGiB(a *agent, name string) int64 {
	best := f.imageDiskGiB(name)
	if name == "" || a == nil {
		return best
	}
	for _, img := range a.row.State.Images {
		if img.Name != name || img.Phase != "ready" {
			continue
		}
		if img.Digest != "" {
			if d := f.imageDisks.byDigest[name][img.Digest]; d > 0 {
				best = max(best, d)
				continue
			}
		}
		best = max(best, f.imageDisks.maxUsable[name])
	}
	return best
}

func (f *Fleet) floorResources(r api.Resources, image string) api.Resources {
	if floor := f.imageDiskGiB(image); floor > r.DiskGiB {
		r.DiskGiB = floor
	}
	return r
}

func (f *Fleet) floorResourcesFor(a *agent, r api.Resources, image string) api.Resources {
	if floor := f.agentImageDiskGiB(a, image); floor > r.DiskGiB {
		r.DiskGiB = floor
	}
	return r
}

func (f *Fleet) sizeResources(s config.Size) api.Resources {
	return f.floorResources(s.Resources(), s.Image)
}

// EffectiveResources returns s's resources with DiskGiB floored to the active
// virtual disk size of s.Image, preserving larger configured values.
func (f *Fleet) EffectiveResources(s config.Size) api.Resources {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sizeResources(s)
}

func (f *Fleet) request(i *store.Instance) scheduler.Request {
	return scheduler.Request{
		Platform:  i.Platform,
		Resources: f.floorResources(i.Resources, i.Image),
		GPU:       i.GPU,
		Image:     i.Image,
		Labels:    i.Machines,
	}
}

func (f *Fleet) requestFor(a *agent, i *store.Instance) scheduler.Request {
	return scheduler.Request{
		Platform:  i.Platform,
		Resources: f.floorResourcesFor(a, i.Resources, i.Image),
		GPU:       i.GPU,
		Image:     i.Image,
		Labels:    i.Machines,
	}
}

func (f *Fleet) machineFor(now time.Time, a *agent, withUsed bool) *scheduler.Machine {
	m := &scheduler.Machine{
		ID: a.row.ID, Name: a.row.Name, Labels: a.row.Labels,
		Accepting: true, RestUntil: f.restUntilFor(a),
		Room: a.row.State.Room, CPURatio: a.row.State.CPURatio, MaxVCPUs: a.row.State.MaxVCPUs, MaxVMs: a.row.State.MaxVMs,
		GPUs: maps.Clone(a.row.State.GPUs),
	}
	switch {
	case !a.online(now):
		m.Accepting, m.Reason = false, "is offline"
	case a.incomplete:
		m.Accepting, m.Reason = false, "has not reported a complete VM inventory"
	case a.unsynced:
		m.Accepting, m.Reason = false, "has not reported since the server started"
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
			if d := f.agentImageDiskGiB(a, img.Name); d > 0 {
				if m.ImageDiskGiB == nil {
					m.ImageDiskGiB = map[string]int64{}
				}
				m.ImageDiskGiB[img.Name] = max(m.ImageDiskGiB[img.Name], d)
			}
		}
	}
	if withUsed {
		if b := a.row.State.Building; b.CPU > 0 { // a VM as well, but not one of ours
			m.ReserveBuild(b)
		}
		for _, i := range f.byAgent[a.row.ID] {
			m.Reserve(f.requestFor(a, i))
		}
	}
	return m
}

// machines is the scheduler's view of all agents.
func (f *Fleet) machines() []*scheduler.Machine {
	now := f.now()
	out := make([]*scheduler.Machine, 0, len(f.agents))
	for _, a := range f.agents {
		out = append(out, f.machineFor(now, a, true))
	}
	slices.SortFunc(out, func(a, b *scheduler.Machine) int { return cmp.Compare(a.ID, b.ID) })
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
func (f *Fleet) place(ctx context.Context) error {
	_, err := f.placeWith(ctx, nil, nil)
	return err
}

func (f *Fleet) placeWith(ctx context.Context, requested *store.Instance, prefer []string) (*store.Instance, error) {
	if f.uncertain != nil {
		return nil, f.uncertainErr()
	}
	if f.paused != nil {
		return nil, nil
	}
	var pending []*store.Instance
	for _, i := range f.live {
		if i.State == api.InstancePending {
			pending = append(pending, i)
		}
	}
	if len(pending) == 0 {
		return nil, nil
	}
	now, machines := f.now(), f.machines()
	var demandSizes []string
	noteDemand := func(i *store.Instance) {
		if _, ok := f.adaptiveWarm(i, now); ok && !slices.Contains(demandSizes, i.Size) {
			demandSizes = append(demandSizes, i.Size)
		}
	}
	defer func() { f.recordDemand(now, demandSizes...) }()
	helped := map[string]bool{} // machines already held or cleared for a waiting job
	wanted := map[string]bool{} // machines that a job waits for
	has := f.placed()
	floorHeld := share{} // below-floor jobs that already have a machine held or cleared in pass 0
	type miss struct {
		sample        *store.Instance
		possible      bool
		warmTried     bool // warmExcluding ran for this kind and found no claimable warm VM
		roomTried     bool // makeRoom ran for this kind and found no unhelped machine to clear
		heldTried     bool // an aged job already ran ensureRoom for this kind
		holdExhausted bool // an age-eligible Hold ran for this kind and found no unhelped machine to hold
	}
	var nowhere []*miss // one of each kind that fits nowhere, for then no other does
	var ending, idle map[string][]*store.Instance
	ensureRoom := func(i *store.Instance, r scheduler.Request) (bool, *scheduler.Machine, error) {
		possible := false
		var avail []*scheduler.Machine
		if len(helped) == 0 {
			for _, m := range machines {
				if m.Could(now, r) {
					wanted[m.ID], possible = true, true
				}
			}
			avail = machines
		} else {
			for _, m := range machines {
				if m.Could(now, r) {
					wanted[m.ID], possible = true, true
					if !helped[m.ID] {
						avail = append(avail, m)
					}
				}
			}
		}
		if !possible || len(avail) == 0 {
			return possible, nil, nil
		}
		if ending == nil {
			ending, idle = map[string][]*store.Instance{}, map[string][]*store.Instance{}
			for _, v := range f.live {
				switch {
				case v.State == api.InstanceEnding:
					ending[v.AgentID] = append(ending[v.AgentID], v)
				case v.Purpose == api.PurposeWarm && v.AssignedAt.IsZero() && !v.HadJob() && v.Runner == "":
					idle[v.AgentID] = append(idle[v.AgentID], v)
				}
			}
		}
		hold, err := f.makeRoom(ctx, now, avail, i, ending, idle)
		if err != nil {
			return false, nil, err
		}
		if hold != nil {
			helped[hold.ID] = true
		}
		return possible, hold, nil
	}
	queued := f.queue(pending)
	// First satisfy floors on available matching capacity without letting an
	// unplaceable item consume an owner's floor turn, then place the rest.
	passes := 1
	if f.hasFloors() && slices.ContainsFunc(pending, func(i *store.Instance) bool {
		return f.belowFloor(i, has) && !has.full(i)
	}) {
		passes = 2
	}
	needFloorRoom := func(i *store.Instance) bool {
		floor := f.floor(i)
		key := shareKey(i)
		return floor > 0 && has[key]+floorHeld[key] < floor
	}
	var claimed *store.Instance
	tryWarm := func(i *store.Instance) (bool, error) {
		w := f.warmExcluding(i, helped)
		if w == nil {
			return false, nil
		}
		if err := f.claimPending(ctx, w, i, "a VM that was ready took its place"); err != nil {
			return false, err
		}
		if i == requested {
			claimed = w
		}
		noteDemand(w)
		has.add(w)
		return true, nil
	}
	for pass := range passes {
		inFloorPass := passes == 2 && pass == 0
		for _, i := range queued {
			if i.State != api.InstancePending || inFloorPass && !f.belowFloor(i, has) {
				continue
			}
			if has.full(i) {
				continue
			}
			// Existing gitlab-runner VMs already have their ID and cannot use another.
			canWarm := i.GPU.Count == 0 && (i.Purpose == api.PurposeGitHub || (i == requested && i.Purpose != api.PurposeWarm))
			aged := now.Sub(i.CreatedAt) > holdAfter
			if idx := slices.IndexFunc(nowhere, func(v *miss) bool { return f.alike(v.sample, i) }); idx >= 0 {
				v := nowhere[idx]
				if canWarm && !v.warmTried {
					ok, err := tryWarm(i)
					if err != nil {
						return claimed, err
					}
					if ok {
						continue
					}
					v.warmTried = true
				}
				if i.Purpose == api.PurposeWarm || !v.possible {
					continue
				}
				wantHold := !inFloorPass && !v.heldTried && aged
				wantFloorRoom := inFloorPass && needFloorRoom(i) && (!v.roomTried || aged && !v.holdExhausted)
				if wantHold || wantFloorRoom {
					possible, hold, err := ensureRoom(i, f.request(i))
					if err != nil {
						return claimed, err
					}
					v.possible = possible
					if hold != nil && inFloorPass {
						floorHeld.add(i)
					}
					if !possible || hold == nil {
						v.roomTried = true
						if !possible || aged {
							v.holdExhausted = true
						}
					}
					if !possible || aged {
						v.heldTried = true
					}
				}
				continue
			}
			// It had to wait for its turn, so there may be a warm one by now.
			if canWarm {
				ok, err := tryWarm(i)
				if err != nil {
					return claimed, err
				}
				if ok {
					continue
				}
			}
			r, from := f.request(i), machines
			if i.Purpose == api.PurposeWarm && len(wanted) > 0 {
				from = slices.DeleteFunc(slices.Clone(machines), func(m *scheduler.Machine) bool { return wanted[m.ID] })
			}
			picked, _ := scheduler.Pick(now, from, r, f.preferFor(now, i, requested, prefer)...)
			if picked == nil {
				if i.Purpose != api.PurposeWarm && inFloorPass && !needFloorRoom(i) {
					continue
				}
				v := &miss{sample: i, warmTried: canWarm}
				if i.Purpose != api.PurposeWarm {
					possible, hold, err := ensureRoom(i, r)
					if err != nil {
						return claimed, err
					}
					v.possible = possible
					if hold != nil && inFloorPass {
						floorHeld.add(i)
					}
					v.roomTried = !possible || hold == nil
					v.heldTried = !possible || aged
					v.holdExhausted = !possible || (aged && hold == nil)
				}
				nowhere = append(nowhere, v)
				continue
			}
			m := picked
			actual := f.requestFor(f.agents[m.ID], i)
			m.Reserve(actual)
			if err := f.save(ctx, i, func(i *store.Instance) {
				i.AgentID, i.State, i.PlacedAt = m.ID, api.InstanceBooting, f.now()
				i.Resources = actual.Resources
			}); err != nil {
				return claimed, err
			}
			noteDemand(i)
			has.add(i)
			f.log.Info("placed VM", "instance", i.ID, "size", i.Size, "machine", m.Name)
		}
	}
	return claimed, nil
}

// makeRoom helps the job whose turn it is when it fits nowhere. VMs that wait for
// a job of another size give way. If that is not enough, a machine is kept free
// for it after a while. Otherwise smaller jobs could go on filling every gap.
func (f *Fleet) makeRoom(ctx context.Context, now time.Time, machines []*scheduler.Machine, i *store.Instance, ending, idle map[string][]*store.Instance) (*scheduler.Machine, error) {
	r := f.request(i)
	var hold *scheduler.Machine
	var give []*store.Instance // the fewest that are enough
	readyCount := func(list []*store.Instance) int {
		n := 0
		for _, v := range list {
			if v.State == api.InstanceReady {
				n++
			}
		}
		return n
	}
	for _, m := range machines {
		// Pick already tried the machine with its current reservations.
		if len(ending[m.ID]) == 0 && len(idle[m.ID]) == 0 {
			continue
		}
		plan := m.Clone()
		a := f.agents[m.ID]
		for _, v := range ending[m.ID] {
			plan.Release(f.requestFor(a, v))
		}
		idleOn := slices.Clone(idle[m.ID])
		slices.SortFunc(idleOn, warmEvictOrder)
		var cand []*store.Instance
		for _, v := range idleOn {
			if plan.Fits(now, r) {
				break
			}
			if v.Purpose != api.PurposeWarm || v.State == api.InstanceEnding || v.HadJob() || v.Runner != "" || !v.AssignedAt.IsZero() {
				continue
			}
			plan.Release(f.requestFor(a, v))
			cand = append(cand, v)
		}
		if plan.Fits(now, r) && (hold == nil || cmp.Or(
			cmp.Compare(len(cand), len(give)),
			cmp.Compare(readyCount(cand), readyCount(give)),
			cmp.Compare(m.ID, hold.ID),
		) < 0) {
			hold, give = m, cand
		}
	}
	for _, v := range give {
		if err := f.end(ctx, v, "it made room for a job"); err != nil {
			return nil, err
		}
		ending[v.AgentID] = append(ending[v.AgentID], v)
	}
	if hold == nil && now.Sub(i.CreatedAt) > holdAfter {
		hold = scheduler.Hold(now, machines, r)
	}
	if hold != nil {
		hold.Reserve(f.requestFor(f.agents[hold.ID], i)) // or others would be faster
	}
	return hold, nil
}

// warmEvictOrder orders idle warm VMs least useful first, deterministically:
// pending before booting before ready, newest first, then ID ascending.
func warmEvictOrder(a, b *store.Instance) int {
	rank := func(s api.InstanceState) int {
		switch s {
		case api.InstancePending:
			return 0
		case api.InstanceBooting:
			return 1
		case api.InstanceReady:
			return 2
		default:
			return 3
		}
	}
	return cmp.Or(
		cmp.Compare(rank(a.State), rank(b.State)),
		b.CreatedAt.Compare(a.CreatedAt),
		cmp.Compare(a.ID, b.ID),
	)
}

// Offered reports whether at least one enrolled machine could ever run a size.
// Its disk does not matter here, because free space comes and goes.
func (f *Fleet) Offered(size string, labels map[string]string) bool {
	s, ok := f.cfg.Sizes[size]
	if !ok {
		return false
	}
	merged, err := config.MergeLabels(s.Machines, labels)
	if err != nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	need := s.Resources()
	need.DiskGiB = 0
	impossible, _ := scheduler.Impossible(f.now(), f.machines(), scheduler.Request{Platform: s.Platform(), Resources: need, GPU: s.GPURequest(), Labels: merged})
	return !impossible
}

// Instances returns copies of the live instances that match, oldest first.
func (f *Fleet) Instances(match func(*store.Instance) bool) []store.Instance {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.Instance
	for _, i := range f.live {
		if match == nil || match(i) {
			out = append(out, cloneInstance(*i))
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
	return cloneInstance(*i), true
}

// Update changes the fields of a live instance that belong to its owner, such as
// Runner. State changes have their own methods.
func (f *Fleet) Update(ctx context.Context, id string, change func(*store.Instance)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uncertain != nil {
		return f.uncertainErr()
	}
	i, ok := f.live[id]
	if !ok {
		return store.ErrNotFound
	}
	return f.save(ctx, i, change)
}

// ErrState means the instance is no longer in a state that allows the operation.
var ErrState = errors.New("the VM is not in the right state")

// ErrDrained means the instance's machine is drained and must not receive new work.
var ErrDrained = fmt.Errorf("the machine is drained: %w", ErrState)

// Assign gives a ready VM its work.
func (f *Fleet) Assign(ctx context.Context, instanceID string, a api.Assignment) error {
	a.ID = id.New("asg")
	plain, err := json.Marshal(a)
	if err != nil {
		return err
	}
	sealed, err := f.box.Seal("assignment/"+instanceID, plain)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uncertain != nil {
		return f.uncertainErr()
	}
	i, ok := f.live[instanceID]
	if !ok || i.State != api.InstanceReady {
		return ErrState
	}
	if ag := f.agents[i.AgentID]; ag == nil {
		return ErrState
	} else if ag.row.Drained {
		return ErrDrained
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
	if f.uncertain != nil {
		return f.uncertainErr()
	}
	i, ok := f.live[id]
	if !ok {
		return store.ErrNotFound
	}
	return f.save(ctx, i, func(i *store.Instance) {
		i.JobID = jobID
		if i.Silent && i.Leftover() {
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
	if f.uncertain != nil {
		return f.uncertainErr()
	}
	if i, ok := f.live[id]; ok {
		return f.save(ctx, i, change)
	}
	_, err := f.db.UpdateInstance(ctx, id, func(i *store.Instance) error { change(i); return nil })
	return f.noteWriteError(err)
}

// End lets go of a VM, whatever it does. Its agent destroys it.
func (f *Fleet) End(ctx context.Context, id, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.uncertain != nil {
		return f.uncertainErr()
	}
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
	if f.uncertain != nil {
		return f.uncertainErr()
	}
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
	if f.uncertain != nil {
		return f.uncertainErr()
	}
	if err := f.noteWriteError(f.db.Set(ctx, keyPaused, b)); err != nil {
		return err
	}
	var cp *api.Pause
	if p != nil {
		v := *p
		cp = &v
	}
	f.paused = cp
	f.touch()
	return nil
}

// Paused returns why nothing starts, or nil.
func (f *Fleet) Paused() *api.Pause {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.paused == nil {
		return nil
	}
	cp := *f.paused
	return &cp
}

var errIgnoredProbe = errors.New("legacy probe while the agent is still online")

// Sync takes an agent's state and returns the one it should have. It waits for a
// difference for as long as the agent allows.
func (f *Fleet) Sync(ctx context.Context, agentID string, req api.SyncRequest) (api.SyncResponse, error) {
	if err := f.observe(ctx, agentID, req); err != nil {
		if err == errIgnoredProbe {
			// Do not count an old probe as contact from the current session.
			resp, _, err := f.desired(agentID)
			return resp, err
		}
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
			// A write failure may have woken us just as the timer expired.
			resp, _, err := f.desired(agentID)
			return resp, err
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
	if f.uncertain != nil {
		return api.SyncResponse{}, nil, f.uncertainErr()
	}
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
	for _, i := range f.byAgent[a.row.ID] {
		// Until GitHub has let go of its runner, a job may start in a VM that was
		// given up because its machine was silent.
		if i.State == api.InstanceEnding && !(i.Silent && i.Leftover()) {
			continue
		}
		spec := api.InstanceSpec{
			ID: i.ID, Purpose: i.Purpose, Size: i.Size, Platform: i.Platform, Resources: i.Resources, GPU: i.GPU,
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
		if t.agent == a.row.ID && !t.taken && !t.opening {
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
	if f.uncertain != nil {
		return f.uncertainErr()
	}
	a := f.agents[agentID]
	if a == nil {
		return store.ErrNotFound
	}
	if a.isStale(req) {
		return ErrStale
	}
	current, err := f.desiredLocked(a)
	if err != nil {
		return err
	}
	incomplete := req.IncompleteInventory()
	if incomplete {
		req.State.Accepting = false
	}
	// A delayed legacy probe (Generation == 0) uses a separate session and must
	// not fence a live agent or temporarily flip it to incomplete.
	if incomplete && req.Generation == 0 && !a.unsynced && !a.incomplete && a.session != "" && req.Session != a.session && a.online(f.now()) {
		return errIgnoredProbe
	}
	refreshedImages := false
	if f.imagesDirty || f.hasUnseenReadyDigest(req.State.Images) {
		if err := f.loadImageDisks(ctx); err != nil {
			if ctx.Err() != nil {
				return err
			}
			f.log.Warn("could not refresh image disk sizes; keeping cached values", "error", err)
		} else {
			refreshedImages = true
		}
	}
	now := f.now()
	prevReady := !a.unsynced && !a.incomplete && a.row.State.Accepting && a.online(now)
	prevSeen, prevHeard, prevIncomplete := a.seen, a.heard, a.incomplete
	prevFacts, prevState := a.row.Facts, a.row.State
	a.seen, a.heard, a.incomplete = now, true, incomplete
	a.row.Facts, a.row.State = req.Facts, req.State
	f.clampRestLocked(a)
	// A report can keep a VM alive even when none of its fields change.
	// Persist its sequence before following the inventory so an older empty
	// report cannot erase it after failover. Leave unchanged idle polls cheap.
	checkpoint := req.Generation != a.row.SyncGeneration || req.Generation != 0 &&
		(incomplete != prevIncomplete || req.State.Accepting != prevState.Accepting ||
			!incomplete && (a.unsynced || len(f.byAgent[agentID]) != 0))
	savedAgent := checkpoint || a.restDirty || f.now().Sub(a.saved) >= lastSeenEvery
	restore := func() {
		a.seen, a.heard, a.incomplete = prevSeen, prevHeard, prevIncomplete
		a.row.Facts, a.row.State = prevFacts, prevState
	}
	if savedAgent {
		if err := f.saveAgent(ctx, a, req); err != nil {
			restore()
			return err
		}
	}

	if !incomplete {
		status := make(map[string]*api.InstanceStatus, len(req.Instances))
		for n := range req.Instances {
			status[req.Instances[n].ID] = &req.Instances[n]
		}
		// The agent reports everything it knows, so what it does not report does not
		// exist, unless it has yet to hear of it.
		upToDate := req.Revision == current.Revision
		for _, i := range f.byAgent[agentID] {
			if err := f.follow(ctx, a, i, status[i.ID], upToDate); err != nil {
				restore()
				if savedAgent {
					// Retain the durable sequence fence, but wait for a complete
					// inventory before scheduling anything on this machine.
					a.incomplete = true
				}
				return err
			}
		}
		a.unsynced = false
	}
	if refreshedImages {
		f.rebuildUnknownDigests()
		f.markUnknownReadyDigests(req.State.Images)
	}
	if req.Generation != 0 {
		a.session, a.seq = req.Session, req.Seq
	} else if !incomplete || req.Session == a.session {
		// A legacy probe used a separate session and may arrive after adoption.
		a.advanceSession(req.Session, req.Seq)
	}
	newReady := !a.unsynced && !a.incomplete && a.row.State.Accepting
	if prevReady != newReady || prevState.Room != a.row.State.Room || !reflect.DeepEqual(prevFacts.Backends, a.row.Facts.Backends) || !maps.Equal(prevState.GPUs, a.row.State.GPUs) {
		f.touch()
	}
	if err := f.place(ctx); err != nil {
		if errors.Is(err, store.ErrCommitUncertain) || errors.Is(err, ctx.Err()) {
			return err
		}
		f.log.Error("could not place VMs", "error", err)
	}
	a.polls++ // Sync undoes this in pollEnds; no error may follow
	return nil
}

func (f *Fleet) saveAgent(ctx context.Context, a *agent, req api.SyncRequest) error {
	dirty := a.restDirty
	row, err := f.db.UpdateAgent(ctx, a.row.ID, func(r *store.Agent) error {
		r.Facts, r.State, r.LastSeen = a.row.Facts, a.row.State, a.seen.UTC()
		if req.Generation != 0 {
			r.SyncGeneration, r.SyncSession, r.SyncSeq = req.Generation, req.Session, req.Seq
		}
		if dirty {
			r.RestFailures = a.failures
			r.RestFailedAt = a.failedAt.UTC()
			r.RestUntil = a.restUntil.UTC()
			r.RestReason = a.failure
		}
		return nil
	})
	if err == nil {
		a.row = row
		a.saved = a.seen
		if dirty {
			a.restDirty = false
		}
	}
	return f.noteWriteError(err)
}

// wasObserved reports whether the agent has already reported this VM. The
// fallback checks keep older database rows created before Observed existed safe.
func wasObserved(i *store.Instance) bool {
	return i.Observed ||
		i.State == api.InstanceReady || i.State == api.InstanceAssigned || i.State == api.InstanceRunning ||
		!i.ReadyAt.IsZero() || !i.AssignedAt.IsZero() || !i.StartedAt.IsZero() ||
		i.Report != nil || i.Result != nil || i.Listening
}

// follow applies what an agent sees of one VM.
func (f *Fleet) follow(ctx context.Context, a *agent, i *store.Instance, s *api.InstanceStatus, upToDate bool) error {
	if s == nil {
		switch {
		case i.State == api.InstanceEnding:
			return f.save(ctx, i, func(i *store.Instance) { i.State, i.GoneAt = api.InstanceGone, f.now().UTC() })
		case upToDate || wasObserved(i):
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
		case !i.Silent:
			return nil
		case s.Job == nil && i.Leftover() && !s.Phase.Ended() && s.Result == nil:
			return nil
		case s.Job != nil && i.Leftover() && !s.Phase.Ended() && s.Result == nil:
			if err := f.save(ctx, i, func(i *store.Instance) {
				revive(i)
				i.Observed = true
			}); err != nil {
				return err
			}
		default:
			return f.end(ctx, i, "") // the machine hears of it now, or it already ended
		}
	}
	if s.Job != nil && i.Report == nil {
		if err := f.save(ctx, i, func(i *store.Instance) {
			i.Observed = true
			i.Report = s.Job
			if s.Job.Refused == "" && i.Purpose == api.PurposeGitHub && i.StartedAt.IsZero() {
				i.StartedAt = f.now()
			}
		}); err != nil {
			return err
		}
	}
	switch s.Phase {
	case api.PhaseReady, api.PhaseRunning:
		// A restored database may predate the assignment. Keep the VM alive
		// for its existing job, but take it out of the pool of idle VMs.
		if (i.State == api.InstanceBooting || i.State == api.InstanceReady) && i.AssignedAt.IsZero() &&
			(s.AssignmentReceived || s.Phase == api.PhaseRunning || s.Job != nil) {
			return f.save(ctx, i, func(i *store.Instance) {
				i.Observed, i.Listening = true, s.Listening
				i.State, i.AssignedAt = api.InstanceAssigned, f.now()
				if i.HadJob() {
					i.State = api.InstanceRunning
				}
			})
		}
		if i.State == api.InstanceBooting || s.Listening && !i.Listening || !i.Observed {
			return f.save(ctx, i, func(i *store.Instance) {
				i.Observed = true
				if i.State == api.InstanceBooting {
					i.State, i.ReadyAt = api.InstanceReady, f.now()
				}
				if s.Listening {
					i.Listening = true
				}
			})
		}
	case api.PhaseExited:
		if err := f.save(ctx, i, func(i *store.Instance) {
			i.Observed = true
			i.Result = s.Result
		}); err != nil {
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
	default:
		if !i.Observed {
			return f.save(ctx, i, func(i *store.Instance) { i.Observed = true })
		}
	}
	return nil
}

// broken ends a VM that failed by itself. When no job had started in it, the
// machine rests a little so that the replacement goes elsewhere, and longer each
// time until a job starts there. VMs that were there at the last failure may have
// failed for the same reason, so they do not count.
func (f *Fleet) broken(ctx context.Context, a *agent, i *store.Instance, why string) error {
	now, early := f.now(), !i.HadJob()
	if early && f.countsAsNewFailure(a, i, now) {
		failures := a.failures + 1
		restUntil := now.Add(restDuration(failures))
		// Persist the new cooldown before marking the instance failed so a
		// restart or write error cannot lose the cooldown or double-count it.
		row, err := f.db.UpdateAgent(ctx, a.row.ID, func(r *store.Agent) error {
			r.RestFailures = failures
			r.RestFailedAt = now.UTC()
			r.RestUntil = restUntil.UTC()
			r.RestReason = why
			return nil
		})
		if err != nil {
			return f.noteWriteError(err)
		}
		row.Facts, row.State = a.row.Facts, a.row.State
		a.row = row
		a.failures = failures
		a.failedAt, a.failure = now, why
		a.restUntil = restUntil
		a.restRestored = false
		a.restDirty = false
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
	if f.uncertain != nil {
		return f.uncertainErr()
	}
	if f.imagesDirty {
		if err := f.loadImageDisks(ctx); err != nil {
			if ctx.Err() != nil {
				return err
			}
			f.log.Warn("could not refresh image disk sizes; keeping cached values", "error", err)
		}
	}
	for _, a := range f.agents {
		f.clampRestLocked(a)
		if a.restDirty {
			if err := f.flushRest(ctx, a); err != nil {
				if errors.Is(err, store.ErrCommitUncertain) {
					return err
				}
				f.log.Warn("could not persist rest reset; will retry", "machine", a.row.Name, "error", err)
			}
		}
	}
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
		case i.State == api.InstanceBooting && !a.unsynced && !a.incomplete && a.session != "" && f.Since(i.PlacedAt) > f.cfg.Jobs.BootTimeout.D()+30*time.Second:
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

// adaptiveWarm reports whether i counts toward an active adaptive warm pool.
func (f *Fleet) adaptiveWarm(i *store.Instance, now time.Time) (config.Warm, bool) {
	if i.Purpose == api.PurposeWarm || f.paused != nil {
		return config.Warm{}, false
	}
	w, ok := f.cfg.Warm[i.Size]
	if !ok || !w.Adaptive() || !w.Hours.Contains(now) {
		return config.Warm{}, false
	}
	size, ok := f.cfg.Sizes[i.Size]
	if !ok || size.GPU.Count > 0 || i.GPU.Count > 0 {
		return config.Warm{}, false
	}
	wantMachines, err := config.MergeLabels(size.Machines, w.Machines)
	if err != nil {
		return config.Warm{}, false
	}
	a := f.agents[i.AgentID]
	expected := f.sizeResources(size)
	if a != nil {
		expected = f.floorResourcesFor(a, size.Resources(), size.Image)
	}
	if i.Platform != size.Platform() || i.Resources != expected || i.Image != size.Image {
		return config.Warm{}, false
	}
	if a == nil || !hasLabels(a.row.Labels, wantMachines) {
		return config.Warm{}, false
	}
	return w, true
}

// recordDemand updates adaptive warm demand levels for the given sizes from
// currently placed eligible real jobs, scanning f.live once.
func (f *Fleet) recordDemand(now time.Time, sizes ...string) {
	if len(sizes) == 0 || f.paused != nil {
		return
	}
	active := make(map[string]config.Warm, len(sizes))
	for _, name := range sizes {
		if w, ok := f.cfg.Warm[name]; ok && w.Adaptive() && w.Hours.Contains(now) {
			active[name] = w
		}
	}
	if len(active) == 0 {
		return
	}
	depths := make(map[string]int, len(active))
	for _, v := range f.live {
		if !v.Placed() {
			continue
		}
		if _, ok := active[v.Size]; !ok {
			continue
		}
		if _, ok := f.adaptiveWarm(v, now); ok {
			depths[v.Size]++
		}
	}
	for name, depth := range depths {
		w := active[name]
		if depth <= w.Count {
			continue
		}
		depth = min(depth, w.Max)
		levels := f.demand[name]
		if len(levels) != w.Max {
			grown := make([]time.Time, w.Max)
			copy(grown, levels)
			levels = grown
			if f.demand == nil {
				f.demand = map[string][]time.Time{}
			}
			f.demand[name] = levels
		}
		for level := w.Count; level < depth; level++ {
			levels[level] = now
		}
	}
}

// warmTarget returns the desired idle VM count for name, expiring old demand
// levels on adaptive pools.
func (f *Fleet) warmTarget(name string, w config.Warm, now time.Time) int {
	if !w.Adaptive() {
		return w.Count
	}
	levels := f.demand[name]
	if len(levels) == 0 {
		return w.Count
	}
	if len(levels) > w.Max {
		levels = levels[:w.Max]
		f.demand[name] = levels
	}
	want := w.Count
	for level := len(levels); level > w.Count; level-- {
		t := levels[level-1]
		if t.IsZero() {
			continue
		}
		if age := now.Sub(t); age >= 0 && age < w.IdleTimeout.D() {
			want = max(want, level)
			continue
		}
		levels[level-1] = time.Time{}
	}
	if want == w.Count {
		delete(f.demand, name)
	}
	return want
}

// keepWarm starts and ends waiting VMs to match the configuration.
func (f *Fleet) keepWarm(ctx context.Context) error {
	now := f.now()
	for s := range f.demand {
		if w, ok := f.cfg.Warm[s]; !ok || !w.Adaptive() {
			delete(f.demand, s)
		}
	}
	have := map[string][]*store.Instance{}
	for _, i := range slices.Collect(maps.Values(f.live)) {
		if i.Purpose != api.PurposeWarm || i.State == api.InstanceEnding || !i.AssignedAt.IsZero() || i.HadJob() || i.Runner != "" {
			continue
		}
		if reason, stale := f.staleWarm(i); stale {
			if err := f.end(ctx, i, reason); err != nil {
				return err
			}
			continue
		}
		if a := f.agents[i.AgentID]; a != nil && !a.unsynced && !a.incomplete && a.online(now) && !a.free(now) {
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
	slices.Sort(sizes)
	for _, name := range sizes {
		w := f.cfg.Warm[name]
		size, ok := f.cfg.Sizes[name]
		want := 0
		if !ok || size.GPU.Count > 0 {
			delete(f.demand, name)
		} else if w.Hours.Contains(now) && f.paused == nil {
			want = f.warmTarget(name, w, now)
		}
		// The most useful ones first.
		waiting := have[name]
		order := []api.InstanceState{api.InstanceReady, api.InstanceBooting, api.InstancePending}
		slices.SortFunc(waiting, func(a, b *store.Instance) int {
			return cmp.Or(
				cmp.Compare(slices.Index(order, a.State), slices.Index(order, b.State)),
				a.CreatedAt.Compare(b.CreatedAt),
				cmp.Compare(a.ID, b.ID),
			)
		})
		// One at a time, so that there is always one.
		if n := len(waiting); n > 0 && n == want && waiting[n-1].State == api.InstanceReady && now.Sub(waiting[0].ReadyAt) > warmFor {
			if err := f.end(ctx, waiting[0], "a fresh one replaces it"); err != nil {
				return err
			}
			waiting = waiting[1:]
		}
		if len(waiting) < want {
			wantMachines, err := config.MergeLabels(size.Machines, w.Machines)
			if err != nil {
				continue
			}
			for n := len(waiting); n < want; n++ {
				i := &store.Instance{
					ID: id.New("ins"), Purpose: api.PurposeWarm, Size: name,
					Platform: size.Platform(), Resources: f.sizeResources(size), Image: size.Image,
					Machines: wantMachines,
					State:    api.InstancePending, CreatedAt: now,
				}
				if err := f.save(ctx, i, func(*store.Instance) {}); err != nil {
					return err
				}
				f.addLive(i)
			}
		}
		for n := len(waiting); n > want; n-- {
			if err := f.end(ctx, waiting[n-1], "no longer needed"); err != nil {
				return err
			}
		}
	}
	return nil
}
