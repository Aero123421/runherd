package github

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"golang.org/x/sync/errgroup"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/store"
)

const (
	upkeepEvery = 10 * time.Second
	// setupFor bounds each step on the way to a session, and upkeepFor one round
	// of upkeep, however slowly GitHub answers.
	setupFor  = 2 * time.Minute
	upkeepFor = time.Minute
	// surplusFor is how long more VMs than jobs are tolerated. A push that
	// cancels a running workflow starts a new one a moment later, which then
	// finds its VMs ready.
	surplusFor = time.Minute
	// settleFor is how long GitHub may take to notice by itself that a job is
	// over after its VM has ended.
	settleFor = 2 * time.Minute
	// joblessFor is how long a runner may be without a job while some wait. One
	// that works gets a job within seconds.
	joblessFor = 10 * time.Minute
	// cleanEvery limits how often leftover runners are looked at.
	cleanEvery = 20 * time.Second
	// maxWaiting bounds how many VMs of one scale set wait for a place.
	maxWaiting = 100
	// driftFor is how long GitHub's numbers may contradict our records before
	// something is done about it.
	driftFor = 5 * time.Minute
	// checkEvery is how often a worker makes sure that nobody has changed its
	// scale set at GitHub, or deleted its runner group.
	checkEvery = 10 * time.Minute
	// creating stands in for a scale set's number from just before it is made at
	// GitHub until GitHub's answer is safe. If a crash comes in between, a scale
	// set of our name is ours.
	creating = -1
)

var (
	errReopen = errors.New("GitHub counts jobs that never arrived here")
	errLeft   = errors.New("nothing is left to do")
	errHeld   = problem("Another connection already listens for these jobs. After a crash of this server it is its own former one, which GitHub drops within minutes. If this message stays, another server runs with a copy of this server's database: stop one of them.")
)

// worker serves one scale set: all jobs of a target that ask for one label.
//
// It holds no state that matters. What GitHub said is in the database before the
// message is deleted there, and reconcile derives everything else from it.
type worker struct {
	c *Controller
	duty
	target store.Target // as of the start
	client *scaleset.Client
	limit  *limit
	log    *slog.Logger
	news   chan struct{} // GitHub said something

	// lock keeps message handling and reconcile apart. It is a channel so that
	// waiting for it ends with the context.
	lock         chan struct{}
	set          *store.ScaleSet
	gone         bool // the record was deleted
	session      *scaleset.MessageSessionClient
	end          context.CancelCauseFunc // ends the session
	counted      bool                    // whether set has the numbers of this session
	surplusSince time.Time
	cleanedAt    time.Time
	driftSince   time.Time
	idleSince    time.Time
	askAgain     time.Time // GitHub is left alone until then
	retry        backoff
	troubles     [2]string // of the connection and of the upkeep
}

// run keeps the scale set going until ctx ends or, when it is to be left, until
// it is deleted.
func (w *worker) run(ctx context.Context) {
	// GitHub's client may repeat a request once. More would only delay our own
	// repetitions, which know what the request was for.
	ctx, cancel := context.WithCancel(scaleset.WithRequestRetry(ctx, func(c *scaleset.RetryConfig) { c.Max = 1 }))
	var upkeep sync.WaitGroup
	defer upkeep.Wait()
	defer cancel()
	upkeep.Go(func() { w.upkeep(ctx) })
	var retry backoff
	for {
		err := w.connect(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			w.log.Info("the scale set is no longer needed and was deleted")
			w.c.Refresh()
			return
		}
		w.limit.hit(err)
		wait := retry.after(err)
		if errors.Is(err, errHeld) {
			wait = 20*time.Second + rand.N(20*time.Second)
		}
		w.trouble(ctx, 0, err)
		if sleep(ctx, wait) != nil {
			return
		}
	}
}

func (w *worker) enter(ctx context.Context) error {
	select {
	case w.lock <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *worker) exit() { <-w.lock }

// save changes the record of the scale set.
func (w *worker) save(ctx context.Context, change func(*store.ScaleSet)) error {
	if err := w.enter(ctx); err != nil {
		return err
	}
	defer w.exit()
	change(w.set)
	return w.put(ctx)
}

func (w *worker) put(ctx context.Context) error {
	if w.gone {
		return nil
	}
	return w.c.DB.PutScaleSet(ctx, w.set)
}

// trouble keeps what is wrong for people to see. The connection (0) and the
// upkeep (1) each have a say, and take it back with nil.
func (w *worker) trouble(ctx context.Context, who int, cause error) {
	text := ""
	if cause != nil {
		text = explain(cause, &w.target)
	}
	if w.enter(ctx) != nil {
		return
	}
	if text != w.troubles[who] && text != "" {
		w.log.Warn("trouble with GitHub", "problem", text, "error", cause)
	}
	w.troubles[who] = text
	text = cmp.Or(w.troubles[0], w.troubles[1])
	changed := text != w.set.Error
	var err error
	if changed {
		w.set.Error, w.set.ErrorAt = text, time.Time{}
		if text != "" {
			w.set.ErrorAt = time.Now().UTC()
		}
		err = w.put(ctx)
	}
	w.exit()
	if changed && err == nil {
		err = w.c.report(ctx, w.target.ID)
	}
	if err != nil && ctx.Err() == nil {
		w.log.Error("could not store an error", "error", err)
	}
}

// connect opens a session and listens until something breaks. It returns nil
// once the scale set is deleted.
func (w *worker) connect(ctx context.Context) error {
	session, err := w.open(ctx)
	if err != nil || session == nil {
		return err
	}
	listening, end := context.WithCancelCause(ctx)
	defer end(nil)
	attach := func(s *scaleset.MessageSessionClient) error {
		if err := w.enter(ctx); err != nil {
			return err
		}
		defer w.exit()
		w.session, w.end, w.counted = s, end, false
		return nil
	}
	if err = attach(session); err == nil {
		w.log.Info("listening for jobs")
		err = w.listen(listening, session)
		_ = attach(nil)
	}
	closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := session.Close(closing); err != nil && !errors.Is(err, scaleset.NotFoundError) {
		w.log.Info("could not close the session, GitHub will after a while", "error", err)
	}
	switch cause := context.Cause(listening); {
	case errors.Is(cause, errLeft):
		return w.remove(ctx)
	case cause != nil:
		return cause
	}
	return err
}

// open makes sure that the scale set is there and opens a session. It returns
// nothing when the scale set is to be left and is gone already.
func (w *worker) open(ctx context.Context) (*scaleset.MessageSessionClient, error) {
	if err := sleep(ctx, w.limit.left()); err != nil {
		return nil, err
	}
	select {
	case w.source.connect <- struct{}{}:
		defer func() { <-w.source.connect }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	exists, err := w.ensure(ctx)
	if err != nil || !exists {
		return nil, err
	}
	// Whoever stops us now still waits a moment for GitHub's answer, so that the
	// session can be closed. Otherwise nobody else gets one for minutes.
	asking, cancel := context.WithTimeout(context.WithoutCancel(ctx), setupFor)
	defer cancel()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(5*time.Second, cancel) })()
	session, err := w.client.MessageSessionClient(asking, w.set.RemoteID, w.c.owner)
	if errors.Is(err, scaleset.ConflictError) {
		return nil, errHeld
	}
	return session, err
}

// ensure makes the scale set at GitHub as we want it, and reports whether there
// is one, which there need not be when it is to be left.
//
// It never touches a scale set that this server did not make: ours is the one
// with the number on record, whatever its name.
func (w *worker) ensure(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, setupFor)
	defer cancel()
	group, err := w.group(ctx)
	if err != nil {
		return false, err
	}
	var have *scaleset.RunnerScaleSet
	if w.set.RemoteID > 0 {
		have, err = w.client.GetRunnerScaleSetByID(ctx, w.set.RemoteID)
		if err != nil && !errors.Is(err, scaleset.NotFoundError) {
			return false, err
		}
	}
	if have == nil || have.Name != w.label {
		// Look by name as well: "not found" is also what GitHub says when the
		// App may not look.
		if have, err = w.client.GetRunnerScaleSet(ctx, group, w.label); err != nil {
			return false, err
		}
		ours := have != nil && (have.ID == w.set.RemoteID || w.set.RemoteID == creating)
		if !ours && w.set.RemoteID != 0 {
			if w.set.RemoteID > 0 && !w.leave {
				w.log.Warn("somebody deleted the scale set at GitHub")
			}
			if err := w.lost(ctx); err != nil {
				return false, err
			}
		}
		if !ours && have != nil && !w.leave {
			return false, w.foreign()
		}
		if !ours && w.leave {
			return false, w.forget(ctx)
		}
	}
	if w.leave {
		return true, w.save(ctx, func(s *store.ScaleSet) { s.RemoteID = have.ID })
	}
	want := &scaleset.RunnerScaleSet{
		Name: w.label, RunnerGroupID: group, Labels: []scaleset.Label{{Name: w.label}},
		// The image brings the runner. An update inside a VM that lives for one
		// job would only cost time.
		RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
	}
	if have == nil {
		if err := w.save(ctx, func(s *store.ScaleSet) { s.RemoteID = creating }); err != nil {
			return false, err
		}
		have, err = w.client.CreateRunnerScaleSet(ctx, want)
		if err != nil {
			if status, _ := said(err); status/100 == 4 { // GitHub made none
				err = errors.Join(err, w.save(ctx, func(s *store.ScaleSet) { s.RemoteID = 0 }))
			}
			return false, err
		}
	} else if have.RunnerGroupID != group || !have.RunnerSetting.DisableUpdate || len(have.Labels) != 1 || have.Labels[0].Name != w.label {
		if have, err = w.client.UpdateRunnerScaleSet(ctx, have.ID, want); err != nil {
			return false, err
		}
	}
	return true, w.save(ctx, func(s *store.ScaleSet) { s.RemoteID, s.Group = have.ID, w.source.policy.RunnerGroup })
}

// group returns GitHub's number for the runner group. The default one is 1, and
// repositories have no other.
func (w *worker) group(ctx context.Context) (int, error) {
	name := w.source.policy.RunnerGroup
	if w.leave && w.set.RemoteID != creating { // the number will do
		name = ""
	}
	if name == "" || name == scaleset.DefaultRunnerGroup || isRepo(w.target.Name) {
		return 1, nil
	}
	g, err := w.client.GetRunnerGroupByName(ctx, name)
	if err != nil && strings.Contains(err.Error(), "no runner group found") {
		return 0, problem(fmt.Sprintf("%s has no runner group named %q. Create it here, or change runner_group in this server's configuration: %s", w.target.Name, name, settings(&w.target, "/actions/runner-groups")))
	}
	if err != nil {
		return 0, err
	}
	return g.ID, nil
}

func (w *worker) foreign() error {
	return problem(fmt.Sprintf("%s already has a scale set named %q that this server did not make, so it is left alone. Another Runherd server or Actions Runner Controller uses the name. Give your sizes other names, give this App a runner_group of its own, or delete the other one here if nobody needs it: %s",
		w.target.Name, w.label, settings(&w.target, "/actions/runners")))
}

// lost makes a fresh start after GitHub has dropped the scale set, and with it
// all its jobs and runners.
func (w *worker) lost(ctx context.Context) error {
	if err := w.enter(ctx); err != nil {
		return err
	}
	defer w.exit()
	for _, i := range w.c.Fleet.Instances(func(i *store.Instance) bool { return i.ScaleSetID == w.set.ID && i.Runner != "" }) {
		if !i.HadJob() {
			if err := w.c.Fleet.End(ctx, i.ID, "its runner was deleted at GitHub"); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		if err := w.c.Fleet.RunnerRemoved(ctx, i.ID); err != nil {
			return err
		}
	}
	left, err := w.c.DB.Leftovers(ctx, w.set.ID)
	if err != nil {
		return err
	}
	for _, i := range left {
		if err := w.c.Fleet.RunnerRemoved(ctx, i.ID); err != nil {
			return err
		}
	}
	if err := w.closeJobs(ctx, api.JobQueued, api.JobAssigned, api.JobRunning); err != nil {
		return err
	}
	w.set.RemoteID, w.set.Assigned, w.set.Available = 0, 0, 0
	return w.put(ctx)
}

// closeJobs ends the records of jobs that GitHub no longer knows here.
func (w *worker) closeJobs(ctx context.Context, states ...api.JobState) error {
	for {
		open, err := w.c.DB.Jobs(ctx, store.JobFilter{ScaleSetID: w.set.ID, States: states, Limit: 500})
		if err != nil || len(open) == 0 {
			return err
		}
		for _, j := range open {
			advance(j, api.JobCompleted, time.Time{})
			j.Result = "gone"
			if err := w.c.DB.PutJob(ctx, j); err != nil {
				return err
			}
		}
	}
}

// remove deletes the scale set at GitHub, and then our record of it.
func (w *worker) remove(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, setupFor)
	defer cancel()
	if err := w.client.DeleteRunnerScaleSet(ctx, w.set.RemoteID); err != nil && !errors.Is(err, scaleset.NotFoundError) {
		return err
	}
	if err := w.lost(ctx); err != nil {
		return err
	}
	return w.forget(ctx)
}

func (w *worker) forget(ctx context.Context) error {
	if err := w.enter(ctx); err != nil {
		return err
	}
	defer w.exit()
	w.gone = true
	return w.c.DB.DeleteScaleSet(ctx, w.set.ID)
}

// listen handles messages until ctx ends or GitHub refuses something. Moments
// without GitHub do not end it, because a session that cannot be closed keeps the
// next one out for minutes.
func (w *worker) listen(ctx context.Context, session *scaleset.MessageSessionClient) error {
	if err := w.record(ctx, &scaleset.RunnerScaleSetMessage{Statistics: session.Session().Statistics}); err != nil {
		return err
	}
	w.trouble(ctx, 0, nil)
	capacity := math.MaxInt32
	if w.leave {
		capacity = 0
	}
	var m *scaleset.RunnerScaleSetMessage
	var retry backoff
	last, checked := 0, time.Now()
	for {
		var err error
		if !w.leave && time.Since(checked) > checkEvery {
			id := w.set.RemoteID
			if _, err = w.ensure(ctx); err == nil {
				checked = time.Now()
				if w.set.RemoteID != id {
					return errReopen
				}
			}
		}
		if err == nil && m == nil {
			m, err = session.GetMessage(ctx, last, capacity)
		}
		// Until a message is deleted GitHub delivers it again, so everything
		// that it leads to may happen twice.
		if err == nil && m != nil {
			if err = w.record(ctx, m); err == nil {
				err = w.done(ctx, session, m)
			}
			if err == nil {
				last, m = m.MessageID, nil
			}
		}
		if err == nil {
			w.trouble(ctx, 0, nil)
			continue
		}
		if ctx.Err() != nil || !passing(err) {
			return err
		}
		w.trouble(ctx, 0, err)
		w.limit.hit(err)
		if err := sleep(ctx, max(retry.after(err), w.limit.left())); err != nil {
			return err
		}
	}
}

// done deletes a message that is safely stored here.
func (w *worker) done(ctx context.Context, session *scaleset.MessageSessionClient, m *scaleset.RunnerScaleSetMessage) error {
	ctx, cancel := context.WithTimeout(ctx, restTimeout)
	defer cancel()
	return session.DeleteMessage(ctx, m.MessageID)
}

func (w *worker) record(ctx context.Context, m *scaleset.RunnerScaleSetMessage) error {
	if err := w.enter(ctx); err != nil {
		return err
	}
	defer w.exit()
	// One message can tell a job's whole life. Offers come after completions,
	// because GitHub takes a job back that no runner has picked up in time, and
	// offers it again.
	for _, j := range m.JobCompletedMessages {
		instance, err := w.instance(ctx, j.RunnerName)
		if err != nil {
			return err
		}
		if err := w.job(ctx, j.JobMessageBase, func(r *store.Job) {
			advance(r, api.JobCompleted, j.FinishTime)
			r.Result = strings.ToLower(j.Result)
			r.InstanceID = cmp.Or(instance, r.InstanceID)
		}); err != nil {
			return err
		}
		if instance != "" {
			if err := w.c.Fleet.Finished(ctx, instance); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
	}
	for _, j := range m.JobAvailableMessages {
		if err := w.job(ctx, j.JobMessageBase, func(r *store.Job) {
			if r.State == api.JobCompleted {
				reopen(r)
			}
		}); err != nil {
			return err
		}
	}
	for _, j := range m.JobAssignedMessages {
		if err := w.job(ctx, j.JobMessageBase, func(r *store.Job) { advance(r, api.JobAssigned, j.ScaleSetAssignTime) }); err != nil {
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
			advance(r, api.JobRunning, j.RunnerAssignTime)
			r.InstanceID, jobID = cmp.Or(instance, r.InstanceID), r.ID
		}); err != nil {
			return err
		}
		if instance != "" {
			if err := w.c.Fleet.Started(ctx, instance, jobID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
	}
	if s := m.Statistics; s != nil {
		w.set.Assigned, w.set.Available, w.counted = s.TotalAssignedJobs, s.TotalAvailableJobs, true
	}
	w.set.SeenAt = time.Now().UTC()
	select {
	case w.news <- struct{}{}:
	default:
	}
	return w.put(ctx)
}

// job creates or changes the record of one job.
func (w *worker) job(ctx context.Context, m scaleset.JobMessageBase, change func(*store.Job)) error {
	r, err := w.c.DB.JobByRequest(ctx, w.set.ID, m.RunnerRequestID)
	if errors.Is(err, store.ErrNotFound) {
		r, err = &store.Job{
			ID: id.New("job"), ScaleSetID: w.set.ID, TargetID: w.target.ID, RequestID: m.RunnerRequestID,
			Label: w.label, Repo: m.OwnerName + "/" + m.RepositoryName, Name: m.JobDisplayName,
			Workflow: m.JobWorkflowRef, Event: m.EventName, RunID: m.WorkflowRunID,
			State: api.JobQueued, QueuedAt: at(m.QueueTime),
		}, nil
	}
	if err != nil {
		return err
	}
	change(r)
	return w.c.DB.PutJob(ctx, r)
}

// at prefers GitHub's clock, so that a job's times fit together even when ours is
// off.
func at(t time.Time) time.Time { return cmp.Or(t, time.Now()).UTC() }

var jobOrder = map[api.JobState]int{api.JobQueued: 0, api.JobAssigned: 1, api.JobRunning: 2, api.JobCompleted: 3}

// advance moves a job on. Messages may repeat or arrive late, so it never moves
// back, except that GitHub may start over with a job it has taken back.
func advance(r *store.Job, to api.JobState, when time.Time) {
	if r.State == api.JobCompleted && to != api.JobCompleted && when.After(r.FinishedAt) {
		reopen(r)
	}
	if jobOrder[to] <= jobOrder[r.State] {
		return
	}
	r.State = to
	switch to {
	case api.JobAssigned:
		r.AssignedAt = at(when)
	case api.JobRunning:
		r.StartedAt = at(when)
	case api.JobCompleted:
		r.FinishedAt = at(when)
	}
}

func reopen(r *store.Job) {
	r.State, r.InstanceID = api.JobQueued, ""
	r.AssignedAt, r.StartedAt, r.FinishedAt = time.Time{}, time.Time{}, time.Time{}
}

func (w *worker) instance(ctx context.Context, runner string) (string, error) {
	if runner == "" {
		return "", nil // canceled before it started
	}
	i, err := w.c.DB.InstanceByRunner(ctx, runner)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return i.ID, nil
}

// upkeep brings VMs in line with jobs whenever something changes, whether or not
// there is a session.
func (w *worker) upkeep(ctx context.Context) {
	tick := time.NewTicker(upkeepEvery)
	defer tick.Stop()
	for {
		changed := w.c.Fleet.Changed(w.set.ID)
		asked, err := w.reconcile(ctx)
		if ctx.Err() != nil {
			return
		}
		if asked || err != nil {
			w.trouble(ctx, 1, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-w.news:
		case <-tick.C:
		case <-changed: // often one of many
			if sleep(ctx, 50*time.Millisecond) != nil {
				return
			}
		}
	}
}

// reconcile does one round of upkeep. It reports whether GitHub was fit to be
// asked; when it is not, what needs no GitHub is done all the same.
func (w *worker) reconcile(ctx context.Context) (ask bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, upkeepFor)
	defer cancel()
	if err := w.enter(ctx); err != nil {
		return false, err
	}
	defer w.exit()
	target, err := w.c.DB.Target(ctx, w.target.ID)
	if err != nil {
		return false, err
	}
	paused := target.Paused || w.c.Fleet.Paused() != nil
	// Live VMs first, ended ones second: a VM that ends in between then shows up
	// twice, which counting by ID sorts out, instead of not at all.
	live := w.c.Fleet.Instances(func(i *store.Instance) bool { return i.ScaleSetID == w.set.ID })
	left, err := w.c.DB.Leftovers(ctx, w.set.ID)
	if err != nil {
		return false, err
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
		if !i.HadJob() || w.c.Fleet.Since(i.FinishedAt) > settleFor {
			stale = append(stale, i)
		}
	}

	var errs []error
	ask = w.set.RemoteID > 0 && w.limit.left() == 0 && !time.Now().Before(w.askAgain)
	if ask && len(stale) > 0 && time.Since(w.cleanedAt) > cleanEvery {
		w.cleanedAt = time.Now()
		errs = append(errs, w.clean(ctx, stale))
	}
	if ask && !paused && !w.leave && w.session != nil {
		errs = append(errs, w.acquire(ctx))
	}

	// GitHub counts a job until it knows the result, which it may learn later
	// than we do.
	want := w.set.Assigned - len(busy)
	if w.leave && !w.c.Fleet.Offered(w.label, w.source.policy.Machines) {
		want = 0 // no machine will ever come for the jobs that still wait
	}
	if ask && want > 0 {
		idle = slices.DeleteFunc(idle, func(i store.Instance) bool {
			if w.c.Fleet.Since(i.AssignedAt) < joblessFor {
				return false
			}
			gone, err := w.dismiss(ctx, &i, func() error { return w.c.Fleet.GiveUp(ctx, i.ID) })
			errs = append(errs, err)
			return gone
		})
	}
	have := len(idle) + len(ready) + len(waiting)
	if register := min(want-len(idle), len(ready)); ask && !paused && register > 0 {
		errs = append(errs, w.register(ctx, ready[:register]))
		ready = ready[register:] // those with a runner may have a job by now
	}
	switch {
	case paused: // the jobs stay at GitHub
		w.surplusSince = time.Time{}
		errs = append(errs, w.shrink(ctx, have, waiting, ready, idle, ask, "new work is paused"))
	case have < want:
		w.surplusSince = time.Time{}
		errs = append(errs, w.launch(ctx, min(want-have, maxWaiting-len(waiting))))
	case have == want:
		w.surplusSince = time.Time{}
	case w.surplusSince.IsZero() && !w.leave:
		w.surplusSince = time.Now()
	case w.leave || time.Since(w.surplusSince) >= surplusFor:
		errs = append(errs, w.shrink(ctx, have-max(want, 0), waiting, ready, idle, ask, "no job needs it"))
	}
	if w.leave && w.counted && want <= 0 && have == 0 && len(busy) == 0 {
		w.end(errLeft)
	}
	errs = append(errs, w.checkDrift(ctx))

	err = errors.Join(errs...)
	if err != nil {
		w.limit.hit(err)
		if ask {
			w.askAgain = time.Now().Add(w.retry.after(err))
		}
	}
	return ask, err
}

// acquire takes the jobs GitHub offers. This is the only place that decides
// about it, and like GitHub's own controller it takes everything at once: a
// job waits just as well here as there, and it needs no second look when room
// appears. Offers that were not taken while paused are taken here later.
func (w *worker) acquire(ctx context.Context) error {
	queued, err := w.c.DB.Jobs(ctx, store.JobFilter{ScaleSetID: w.set.ID, States: []api.JobState{api.JobQueued}, Oldest: true, Limit: 500})
	if err != nil || len(queued) == 0 {
		return err
	}
	ids := make([]int64, len(queued))
	for n, j := range queued {
		ids[n] = j.RequestID
	}
	got, err := w.session.AcquireJobs(ctx, ids)
	if err != nil {
		return fmt.Errorf("take jobs: %w", err)
	}
	for _, j := range queued {
		if slices.Contains(got, j.RequestID) {
			advance(j, api.JobAssigned, time.Time{})
			j.Result = ""
			w.set.Assigned++ // the next message carries the real number
		} else {
			// Canceled, or another runner was faster.
			advance(j, api.JobCompleted, time.Time{})
			j.Result = cmp.Or(j.Result, "gone")
		}
		if err := w.c.DB.PutJob(ctx, j); err != nil {
			return err
		}
	}
	w.set.Available = max(w.set.Available-len(queued), 0)
	return w.put(ctx)
}

// checkDrift notices when GitHub's numbers and our records do not fit together
// for a while, for example after the database was restored from a backup. When
// GitHub counts offers that we do not know, a new session may bring them. When
// it counts no jobs at all, those on record are over.
func (w *worker) checkDrift(ctx context.Context) error {
	if !w.counted {
		return nil
	}
	over := func(since *time.Time, odd bool) bool {
		switch {
		case !odd:
			*since = time.Time{}
		case since.IsZero():
			*since = time.Now()
		case time.Since(*since) > driftFor:
			*since = time.Time{}
			return true
		}
		return false
	}
	if over(&w.idleSince, w.set.Assigned == 0) {
		if err := w.closeJobs(ctx, api.JobAssigned, api.JobRunning); err != nil {
			return err
		}
	}
	if over(&w.driftSince, w.set.Available > 0 && !w.leave) {
		queued, err := w.c.DB.Jobs(ctx, store.JobFilter{ScaleSetID: w.set.ID, States: []api.JobState{api.JobQueued}, Limit: 1})
		if err != nil {
			return err
		}
		if len(queued) == 0 {
			w.end(errReopen)
		}
	}
	return nil
}

func (w *worker) launch(ctx context.Context, n int) error {
	for range n {
		_, err := w.c.Fleet.Launch(ctx, fleet.Launch{
			Purpose: api.PurposeGitHub, Size: w.label, TargetID: w.target.ID, ScaleSetID: w.set.ID,
			App: w.source.app.Name, Max: w.source.policy.MaxJobs, Machines: w.source.policy.Machines,
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// register makes runners out of ready VMs.
func (w *worker) register(ctx context.Context, ready []store.Instance) error {
	assigned, err := w.c.DB.Jobs(ctx, store.JobFilter{ScaleSetID: w.set.ID, States: []api.JobState{api.JobAssigned}, Limit: 2})
	if err != nil {
		return err
	}
	var waited time.Duration
	if len(assigned) == 1 { // among several, GitHub decides which runner gets which job
		waited = time.Since(assigned[0].QueuedAt)
	}
	var g errgroup.Group
	g.SetLimit(8)
	for _, i := range ready {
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
		if err := w.c.Fleet.Update(ctx, i.ID, func(i *store.Instance) { i.Runner = name }); err != nil {
			return err
		}
	} else if err := w.removeRunner(ctx, &i); err != nil {
		// An earlier attempt may have got through to GitHub.
		return err
	}
	jit, err := w.client.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: name, WorkFolder: "_work"}, w.set.RemoteID)
	if err != nil {
		return err
	}
	if jit.Runner != nil {
		if err := w.c.Fleet.Update(ctx, i.ID, func(i *store.Instance) { i.RunnerID = int64(jit.Runner.ID) }); err != nil {
			return err
		}
	}
	return w.c.Fleet.Assign(ctx, i.ID, api.Assignment{
		GitHub: &api.GitHubAssignment{
			JITConfig: api.Secret(jit.EncodedJITConfig), ServerURL: w.source.app.URL,
			AllowForks: w.source.policy.AllowForks, WaitedSeconds: int64(max(waited, 0) / time.Second),
		},
		MaxSeconds: int64(w.c.Jobs.MaxDuration.D() / time.Second),
	})
}

// shrink ends n VMs without a job, the least useful first. Registered runners go
// last, and only when GitHub confirms that they have no job.
func (w *worker) shrink(ctx context.Context, n int, waiting, ready, idle []store.Instance, ask bool, why string) error {
	slices.Reverse(waiting) // newest first
	slices.SortStableFunc(waiting, func(a, b store.Instance) int {
		return cmp.Compare(boolInt(a.State == api.InstanceBooting), boolInt(b.State == api.InstanceBooting))
	})
	for _, i := range slices.Concat(waiting, ready) {
		if n <= 0 {
			return nil
		}
		if err := w.c.Fleet.End(ctx, i.ID, why); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		n--
	}
	for _, i := range idle {
		if n <= 0 || !ask {
			return nil
		}
		gone, err := w.dismiss(ctx, &i, func() error { return w.c.Fleet.End(ctx, i.ID, why) })
		if err != nil {
			return err
		}
		if gone {
			n--
		}
	}
	return nil
}

// dismiss ends a VM whose runner waits for a job, unless GitHub says that it has
// got one.
func (w *worker) dismiss(ctx context.Context, i *store.Instance, end func() error) (gone bool, err error) {
	err = w.removeRunner(ctx, i)
	if errors.Is(err, scaleset.JobStillRunningError) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := end(); err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, err
	}
	return true, w.c.Fleet.RunnerRemoved(ctx, i.ID)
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
			err = w.c.Fleet.RunnerRemoved(ctx, i.ID)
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
		ref, err := w.client.GetRunnerByName(ctx, i.Runner)
		if err != nil {
			return err
		}
		if ref == nil {
			return nil
		}
		runner = int64(ref.ID)
	}
	err := w.client.RemoveRunner(ctx, runner)
	if errors.Is(err, scaleset.RunnerNotFoundError) || errors.Is(err, scaleset.NotFoundError) {
		return nil
	}
	return err
}
