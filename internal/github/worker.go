package github

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
	"golang.org/x/sync/errgroup"

	"runherd/internal/api"
	"runherd/internal/fleet"
	"runherd/internal/id"
	"runherd/internal/store"
)

const (
	// surplusFor is how long more VMs than jobs are tolerated. A push that
	// cancels a running workflow starts a new one a moment later, which then
	// finds its VMs ready.
	surplusFor = time.Minute
	// settleFor is how long GitHub may take to notice by itself that a job is
	// over after its VM has ended.
	settleFor = 2 * time.Minute
	// cleanEvery limits how often leftover runners are looked at.
	cleanEvery = 20 * time.Second
	// maxWaiting bounds how many VMs of one scale set wait for a place.
	maxWaiting = 100
	// driftFor is how long GitHub may count open offers that never reached us
	// before the session is reopened.
	driftFor = 5 * time.Minute
)

// remote is what a worker needs from GitHub for one scale set.
type remote interface {
	GenerateJitRunnerConfig(ctx context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
	GetRunnerByName(ctx context.Context, name string) (*scaleset.RunnerReference, error)
	RemoveRunner(ctx context.Context, runnerID int64) error
}

// worker serves one scale set: all jobs of a target that ask for one label.
//
// It holds no state that matters. What GitHub said is in the database before the
// message is acknowledged, and reconcile derives everything else from it.
type worker struct {
	db     *store.Store
	fleet  *fleet.Fleet
	log    *slog.Logger
	now    func() time.Time
	target store.Target
	label  string
	policy Policy
	remote remote

	// mu keeps message handling and reconcile apart.
	mu           sync.Mutex
	set          *store.ScaleSet
	client       listener.Client
	surplusSince time.Time
	cleanedAt    time.Time
	driftSince   time.Time
	reopen       context.CancelCauseFunc
}

// Policy is what a target may use.
type Policy struct {
	AllowForks  bool
	Machines    map[string]string
	MaxDuration time.Duration
	ServerURL   string
	// Room returns how many more VMs the App may start, and reserves them until
	// release is called. Nil means no limit.
	Room func(want int) (n int, release func())
}

var errReopen = errors.New("GitHub counts jobs that never arrived here")

// listen handles messages until ctx ends or the session breaks.
func (w *worker) listen(ctx context.Context, client listener.Client) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	w.mu.Lock()
	w.client, w.reopen = client, cancel
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		w.client = nil
		w.mu.Unlock()
	}()
	l, err := listener.New(client, listener.Config{
		ScaleSetID: w.set.RemoteID, MaxRunners: math.MaxInt32,
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		return err
	}
	err = l.Run(ctx, w)
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}

// Scale implements listener.Scaler. GitHub delivers a message again unless this
// returns nil, so everything here may happen twice.
func (w *worker) Scale(ctx context.Context, m *scaleset.RunnerScaleSetMessage) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if m != nil {
		if err := w.record(ctx, m); err != nil {
			return err
		}
	}
	// The message is safe. A failure from here on is retried by the next
	// reconcile, not by delivering the message again.
	if err := w.reconcile(ctx); err != nil && ctx.Err() == nil {
		w.log.Warn("could not act on GitHub's message yet", "error", err)
	}
	return nil
}

func (w *worker) record(ctx context.Context, m *scaleset.RunnerScaleSetMessage) error {
	for _, j := range m.JobAvailableMessages {
		if err := w.job(ctx, j.JobMessageBase, func(r *store.Job) {}); err != nil {
			return err
		}
	}
	for _, j := range m.JobAssignedMessages {
		if err := w.job(ctx, j.JobMessageBase, func(r *store.Job) { w.advance(r, api.JobAssigned) }); err != nil {
			return err
		}
	}
	for _, j := range m.JobStartedMessages {
		instance, err := w.instance(ctx, j.RunnerName)
		if err != nil {
			return err
		}
		var jobID string
		if err := w.job(ctx, j.JobMessageBase, func(r *store.Job) {
			w.advance(r, api.JobRunning)
			r.InstanceID, jobID = instance, r.ID
		}); err != nil {
			return err
		}
		if instance != "" {
			if err := w.fleet.Started(ctx, instance, jobID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
	}
	for _, j := range m.JobCompletedMessages {
		instance, err := w.instance(ctx, j.RunnerName)
		if err != nil {
			return err
		}
		if err := w.job(ctx, j.JobMessageBase, func(r *store.Job) {
			w.advance(r, api.JobCompleted)
			r.Result = strings.ToLower(j.Result)
			if instance != "" {
				r.InstanceID = instance
			}
		}); err != nil {
			return err
		}
		if instance != "" {
			if err := w.fleet.Finished(ctx, instance); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
	}
	if s := m.Statistics; s != nil {
		w.set.Assigned, w.set.Available = s.TotalAssignedJobs, s.TotalAvailableJobs
	}
	w.set.SeenAt, w.set.Error = w.now().UTC(), ""
	return w.db.PutScaleSet(ctx, w.set)
}

// job creates or changes the record of one job.
func (w *worker) job(ctx context.Context, m scaleset.JobMessageBase, change func(*store.Job)) error {
	r, err := w.db.JobByRequest(ctx, w.set.ID, m.RunnerRequestID)
	if errors.Is(err, store.ErrNotFound) {
		r, err = &store.Job{
			ID: id.New("job"), ScaleSetID: w.set.ID, TargetID: w.target.ID, RequestID: m.RunnerRequestID,
			Label: w.label, Repo: m.OwnerName + "/" + m.RepositoryName, Name: m.JobDisplayName,
			Workflow: m.JobWorkflowRef, Event: m.EventName, RunID: m.WorkflowRunID,
			State: api.JobQueued, QueuedAt: cmp.Or(m.QueueTime, w.now()).UTC(),
		}, nil
	}
	if err != nil {
		return err
	}
	change(r)
	return w.db.PutJob(ctx, r)
}

var jobOrder = map[api.JobState]int{api.JobQueued: 0, api.JobAssigned: 1, api.JobRunning: 2, api.JobCompleted: 3}

// advance moves a job on. Messages may repeat or arrive late, so it never moves
// back.
func (w *worker) advance(r *store.Job, to api.JobState) {
	if jobOrder[to] <= jobOrder[r.State] {
		return
	}
	r.State = to
	now := w.now().UTC()
	switch to {
	case api.JobAssigned:
		r.AssignedAt = now
	case api.JobRunning:
		r.StartedAt = now
	case api.JobCompleted:
		r.FinishedAt = now
	}
}

func (w *worker) instance(ctx context.Context, runner string) (string, error) {
	if runner == "" {
		return "", nil // canceled before it started
	}
	i, err := w.db.InstanceByRunner(ctx, runner)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return i.ID, nil
}

// Reconcile brings VMs in line with jobs.
func (w *worker) Reconcile(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reconcile(ctx)
}

func (w *worker) reconcile(ctx context.Context) error {
	// Live VMs first, ended ones second: a VM that ends in between then shows up
	// twice, which counting by ID sorts out, instead of not at all.
	live := w.fleet.Instances(func(i *store.Instance) bool { return i.ScaleSetID == w.set.ID })
	left, err := w.db.Leftovers(ctx, w.set.ID)
	if err != nil {
		return err
	}
	var waiting, idle, ready []store.Instance // idle: a runner without a job
	busy := map[string]bool{}                 // jobs GitHub still counts, by VM
	for _, i := range live {
		switch {
		case i.RunnerDone: // off GitHub's books, only the VM is still there
		case i.HadJob():
			busy[i.ID] = true
		case i.State == api.InstancePending || i.State == api.InstanceBooting:
			waiting = append(waiting, i)
		case i.State == api.InstanceReady:
			ready = append(ready, i)
		case i.State == api.InstanceAssigned:
			idle = append(idle, i)
		}
	}
	var stale []*store.Instance
	for _, i := range left {
		if i.HadJob() {
			busy[i.ID] = true
		}
		if !i.HadJob() || w.now().Sub(i.FinishedAt) > settleFor {
			stale = append(stale, i)
		}
	}
	var errs []error
	if len(stale) > 0 && w.now().Sub(w.cleanedAt) > cleanEvery {
		w.cleanedAt = w.now()
		errs = append(errs, w.clean(ctx, stale))
	}

	if w.fleet.Paused() == nil && !w.target.Paused {
		errs = append(errs, w.acquire(ctx))
	}

	// GitHub counts a job until it knows the result, which it may learn later
	// than we do.
	want := w.set.Assigned - len(busy)
	have := len(idle) + len(ready) + len(waiting)

	register := min(want-len(idle), len(ready))
	if register > 0 {
		errs = append(errs, w.register(ctx, ready[:register]))
	}
	switch {
	case have < want:
		w.surplusSince = time.Time{}
		if w.fleet.Paused() == nil && !w.target.Paused {
			errs = append(errs, w.launch(ctx, min(want-have, maxWaiting-len(waiting))))
		}
	case have == want:
		w.surplusSince = time.Time{}
	case w.surplusSince.IsZero():
		w.surplusSince = w.now()
	case w.now().Sub(w.surplusSince) >= surplusFor:
		errs = append(errs, w.shrink(ctx, have-max(want, 0), waiting, ready, idle))
	}
	return errors.Join(errs...)
}

// acquire takes the jobs GitHub offers. This is the only place that decides
// about it, and like GitHub's own controller it takes everything at once: a
// job waits just as well here as there, and it needs no second look when room
// appears. Offers that were not taken while paused are taken here later.
func (w *worker) acquire(ctx context.Context) error {
	if w.client == nil {
		return nil
	}
	queued, err := w.db.Jobs(ctx, store.JobFilter{ScaleSetID: w.set.ID, States: []api.JobState{api.JobQueued}, Oldest: true, Limit: 500})
	if err != nil {
		return err
	}
	if len(queued) == 0 {
		w.checkDrift()
		return nil
	}
	ids := make([]int64, len(queued))
	for n, j := range queued {
		ids[n] = j.RequestID
	}
	got, err := w.client.AcquireJobs(ctx, ids)
	if err != nil {
		return fmt.Errorf("take jobs: %w", err)
	}
	for _, j := range queued {
		if slices.Contains(got, j.RequestID) {
			w.advance(j, api.JobAssigned)
			w.set.Assigned++ // the next message carries the real number
		} else {
			// Canceled, or another runner was faster.
			w.advance(j, api.JobCompleted)
			j.Result = "gone"
		}
		if err := w.db.PutJob(ctx, j); err != nil {
			return err
		}
	}
	w.set.Available = max(w.set.Available-len(queued), 0)
	return w.db.PutScaleSet(ctx, w.set)
}

// checkDrift reopens the session when GitHub counts open offers that we do not
// know, for example after the database was restored from a backup.
func (w *worker) checkDrift() {
	switch {
	case w.set.Available == 0:
		w.driftSince = time.Time{}
	case w.driftSince.IsZero():
		w.driftSince = w.now() // the offers may still be on their way
	case w.now().Sub(w.driftSince) > driftFor:
		w.driftSince = time.Time{}
		w.reopen(errReopen)
	}
}

func (w *worker) launch(ctx context.Context, n int) error {
	if w.policy.Room != nil {
		var release func()
		n, release = w.policy.Room(n)
		defer release()
	}
	for range n {
		_, err := w.fleet.Launch(ctx, fleet.Launch{
			Purpose: api.PurposeGitHub, Size: w.label, TargetID: w.target.ID, ScaleSetID: w.set.ID, Machines: w.policy.Machines,
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// register makes runners out of ready VMs.
func (w *worker) register(ctx context.Context, ready []store.Instance) error {
	assigned, err := w.db.Jobs(ctx, store.JobFilter{ScaleSetID: w.set.ID, States: []api.JobState{api.JobAssigned}, Oldest: true, Limit: len(ready)})
	if err != nil {
		return err
	}
	var g errgroup.Group
	g.SetLimit(8)
	for n, i := range ready {
		waited := time.Duration(0)
		if n < len(assigned) {
			waited = w.now().Sub(assigned[n].QueuedAt)
		}
		g.Go(func() error {
			if err := w.registerOne(ctx, i, waited); err != nil {
				return fmt.Errorf("register %s: %w", i.ID, err)
			}
			return nil
		})
	}
	return g.Wait()
}

func (w *worker) registerOne(ctx context.Context, i store.Instance, waited time.Duration) error {
	name := w.label + "-" + strings.TrimPrefix(i.ID, "ins-")
	if i.Runner == "" {
		if err := w.fleet.Update(ctx, i.ID, func(i *store.Instance) { i.Runner = name }); err != nil {
			return err
		}
	} else if err := w.removeRunner(ctx, &i); err != nil {
		// An earlier attempt may have got through to GitHub.
		return err
	}
	jit, err := w.remote.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: name, WorkFolder: "_work"}, w.set.RemoteID)
	if err != nil {
		return err
	}
	if jit.Runner != nil {
		if err := w.fleet.Update(ctx, i.ID, func(i *store.Instance) { i.RunnerID = int64(jit.Runner.ID) }); err != nil {
			return err
		}
	}
	return w.fleet.Assign(ctx, i.ID, api.Assignment{
		GitHub: &api.GitHubAssignment{
			JITConfig: api.Secret(jit.EncodedJITConfig), ServerURL: w.policy.ServerURL,
			AllowForks: w.policy.AllowForks, WaitedSeconds: int64(max(waited, 0) / time.Second),
		},
		MaxSeconds: int64(w.policy.MaxDuration / time.Second),
	})
}

// shrink ends n VMs that no job needs, the least useful first. Registered
// runners go last, and only when GitHub confirms that they have no job.
func (w *worker) shrink(ctx context.Context, n int, waiting, ready, idle []store.Instance) error {
	slices.Reverse(waiting) // newest first
	slices.SortStableFunc(waiting, func(a, b store.Instance) int {
		return cmp.Compare(boolInt(a.State == api.InstanceBooting), boolInt(b.State == api.InstanceBooting))
	})
	for _, i := range slices.Concat(waiting, ready) {
		if n <= 0 {
			return nil
		}
		if err := w.fleet.End(ctx, i.ID, "no job needs it"); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		n--
	}
	for _, i := range idle {
		if n <= 0 {
			return nil
		}
		err := w.removeRunner(ctx, &i)
		if errors.Is(err, scaleset.JobStillRunningError) {
			continue
		}
		if err != nil {
			return err
		}
		if err := w.fleet.End(ctx, i.ID, "no job needs it"); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err := w.fleet.RunnerRemoved(ctx, i.ID); err != nil {
			return err
		}
		n--
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// clean removes the runners of VMs that are gone.
func (w *worker) clean(ctx context.Context, left []*store.Instance) error {
	var errs []error
	for _, i := range left {
		err := w.removeRunner(ctx, i)
		if errors.Is(err, scaleset.JobStillRunningError) {
			continue // GitHub gives the job up by itself in a few minutes
		}
		if err == nil {
			err = w.fleet.RunnerRemoved(ctx, i.ID)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("remove runner %s: %w", i.Runner, err))
		}
	}
	return errors.Join(errs...)
}

// removeRunner makes GitHub forget a runner. It succeeds when there is none.
func (w *worker) removeRunner(ctx context.Context, i *store.Instance) error {
	runner := i.RunnerID
	if runner == 0 {
		ref, err := w.remote.GetRunnerByName(ctx, i.Runner)
		if err != nil {
			return err
		}
		if ref == nil {
			return nil
		}
		runner = int64(ref.ID)
	}
	err := w.remote.RemoveRunner(ctx, runner)
	if errors.Is(err, scaleset.RunnerNotFoundError) || errors.Is(err, scaleset.NotFoundError) {
		return nil
	}
	return err
}
