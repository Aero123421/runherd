package github

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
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
	// GitHub until GitHub's answer is safe. Because GitHub's scale set API has
	// no reliable owner field, a matching remote set found while creating is
	// left untouched for explicit resolution.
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
	target  store.Target // as of the start
	client  *scaleset.Client
	limit   *limit
	orgRepo bool
	log     *slog.Logger
	news    chan struct{} // GitHub said something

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

type pendingKey struct{ target, label string }

// run keeps the scale set going until ctx ends or, when it is to be left, until
// it is deleted.
func (w *worker) run(ctx context.Context) {
	// GitHub's client may repeat a request once. More would only delay our own
	// repetitions, which know what the request was for.
	ctx, cancel := context.WithCancel(scaleset.WithRequestRetry(ctx, func(c *scaleset.RetryConfig) { c.Max = 1 }))
	// Register before the first database refresh so an operator resolving the
	// group between connect and the retry delay cannot be missed.
	var resolved chan struct{}
	if w.set.RemoteID == creating && w.set.Group == "" {
		key := pendingKey{w.target.ID, w.label}
		resolved = make(chan struct{})
		w.c.pendingWake.Store(key, resolved)
		defer w.c.pendingWake.CompareAndDelete(key, resolved)
	}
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
		select {
		case <-ctx.Done():
			return
		case <-resolved:
			resolved = nil
			retry = backoff{}
		case <-time.After(wait):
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

// saveRemote publishes the remote identity only after the database accepts it.
// A failed write of the creation marker must not change the next reconciliation.
func (w *worker) saveRemote(ctx context.Context, remoteID int, group string) error {
	if err := w.enter(ctx); err != nil {
		return err
	}
	defer w.exit()
	if w.gone {
		return nil
	}
	next := *w.set
	next.RemoteID, next.Group = remoteID, group
	if err := w.c.DB.PutScaleSet(ctx, &next); err != nil {
		return err
	}
	w.set.RemoteID, w.set.Group = remoteID, group
	return nil
}

func (w *worker) put(ctx context.Context) error {
	if w.gone {
		return nil
	}
	return w.c.DB.PutScaleSet(ctx, w.set)
}

func (w *worker) putSet(ctx context.Context, next *store.ScaleSet) error {
	if w.gone {
		return nil
	}
	if err := w.c.DB.PutScaleSet(ctx, next); err != nil {
		return err
	}
	// Do not overwrite immutable identity fields (e.g. ID) read without w.lock.
	w.set.Assigned, w.set.Available, w.set.LastMessageID, w.set.SeenAt = next.Assigned, next.Available, next.LastMessageID, next.SeenAt
	return nil
}

// trouble keeps what is wrong for people to see. The connection (0) and the
// upkeep (1) each have a say, and take it back with nil.
func (w *worker) trouble(ctx context.Context, who int, cause error) {
	text := ""
	if cause != nil {
		text = explainFor(cause, &w.target, w.orgRepo)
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
	if changed && !w.gone {
		errAt := time.Time{}
		if text != "" {
			errAt = time.Now().UTC()
		}
		var updated *store.ScaleSet
		updated, err = w.c.DB.UpdateScaleSet(ctx, w.set.ID, func(cur *store.ScaleSet) error {
			cur.Error, cur.ErrorAt = text, errAt
			return nil
		})
		if errors.Is(err, store.ErrNotFound) {
			w.set.Error, w.set.ErrorAt = text, errAt
			err = w.put(ctx)
		} else if err == nil {
			w.set.RemoteID, w.set.Group, w.set.Error, w.set.ErrorAt = updated.RemoteID, updated.Group, updated.Error, updated.ErrorAt
		}
	}
	w.exit()
	if changed && err == nil {
		err = w.c.report(ctx, w.target.ID)
	}
	if err != nil && ctx.Err() == nil {
		w.log.Error("could not store an error", "error", err)
	}
}

// syncPendingFromDB refreshes RemoteID and Group when this worker holds a
// legacy pending record (RemoteID == -1, Group == "") so it picks up
// admin-confirmed recovery and never overwrites Group back to empty.
// Caller holds w.lock.
func (w *worker) syncPendingFromDB(ctx context.Context) error {
	if w.gone || w.set.RemoteID != creating || w.set.Group != "" {
		return nil
	}
	cur, err := w.c.DB.ScaleSet(ctx, w.target.ID, w.label)
	if err != nil {
		return err
	}
	w.set.RemoteID, w.set.Group = cur.RemoteID, cur.Group
	return nil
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

// remote returns the in-memory remote identity under w.lock.
func (w *worker) remote(ctx context.Context) (remoteID int, group string, err error) {
	if err := w.enter(ctx); err != nil {
		return 0, "", err
	}
	defer w.exit()
	return w.set.RemoteID, w.set.Group, nil
}

// syncRemote refreshes a legacy pending record (RemoteID == -1, Group == "")
// from the database and returns the snapshot of RemoteID and Group under w.lock.
func (w *worker) syncRemote(ctx context.Context) (remoteID int, group string, err error) {
	if err := w.enter(ctx); err != nil {
		return 0, "", err
	}
	defer w.exit()
	if err := w.syncPendingFromDB(ctx); err != nil {
		return 0, "", err
	}
	return w.set.RemoteID, w.set.Group, nil
}

// open makes sure that the scale set is there and opens a session. It returns
// nothing when the scale set is to be left and is gone already.
func (w *worker) open(ctx context.Context) (*scaleset.MessageSessionClient, error) {
	for {
		if err := sleep(ctx, w.limit.left()); err != nil {
			return nil, err
		}
		select {
		case w.source.connect <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		// Another worker may have hit a rate limit while we waited for a slot.
		if w.limit.left() > 0 {
			<-w.source.connect
			continue
		}
		defer func() { <-w.source.connect }()
		break
	}
	exists, err := w.ensure(ctx)
	if err != nil || !exists {
		return nil, err
	}
	remoteID, _, err := w.remote(ctx)
	if err != nil {
		return nil, err
	}
	// Whoever stops us now still waits a moment for GitHub's answer, so that the
	// session can be closed. Otherwise nobody else gets one for minutes.
	asking, cancel := context.WithTimeout(context.WithoutCancel(ctx), setupFor)
	defer cancel()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(5*time.Second, cancel) })()
	session, err := w.client.MessageSessionClient(asking, remoteID, w.c.owner)
	if errors.Is(err, scaleset.ConflictError) {
		return nil, errHeld
	}
	return session, err
}

// ensure makes the scale set at GitHub as we want it, and reports whether there
// is one, which there need not be when it is to be left.
//
// It never touches a scale set that this server did not make: ours is the one
// with the number on record, whatever its name. Because the scaleset API
// exposes no reliable owner identity on RunnerScaleSet, an ambiguous prior
// creation never adopts, updates, or deletes an existing remote scale set.
func (w *worker) ensure(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, setupFor)
	defer cancel()
	remoteID, recordedGroup, err := w.syncRemote(ctx)
	if err != nil {
		return false, err
	}
	wasCreating := remoteID == creating
	if wasCreating {
		if recordedGroup == "" {
			return false, w.pendingUnknownGroup()
		}
		recorded := w.normGroup(recordedGroup)
		target := w.normGroup(w.groupName(remoteID, recordedGroup))
		if !w.leave && recorded != target {
			w.log.Warn("a pending scale set creation in another runner group was left unresolved", "recorded_group", recorded, "group", target)
			return false, w.pendingOtherGroup(recorded, target)
		}
	}
	group, err := w.group(ctx, remoteID, recordedGroup)
	if err != nil {
		return false, err
	}
	var have *scaleset.RunnerScaleSet
	if remoteID > 0 {
		have, err = w.client.GetRunnerScaleSetByID(ctx, remoteID)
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
		if wasCreating && have != nil {
			recorded := w.normGroup(recordedGroup)
			w.log.Warn("leaving an existing scale set alone after an ambiguous creation", "remote_id", have.ID, "recorded_group", recorded)
			return false, w.ambiguousCreate(have.ID, recorded)
		}
		ours := have != nil && remoteID > 0 && have.ID == remoteID
		if !ours && remoteID > 0 {
			if !w.leave {
				w.log.Warn("somebody deleted the scale set at GitHub")
			}
			if err := w.lost(ctx); err != nil {
				return false, err
			}
			remoteID, recordedGroup = 0, ""
		}
		if !ours && have != nil && !w.leave {
			return false, w.foreign()
		}
		if !ours && w.leave {
			return false, w.forget(ctx)
		}
	}
	if w.leave {
		return true, w.saveRemote(ctx, have.ID, cmp.Or(recordedGroup, w.normGroup(w.groupName(remoteID, recordedGroup))))
	}
	want := &scaleset.RunnerScaleSet{
		Name: w.label, RunnerGroupID: group, Labels: []scaleset.Label{{Name: w.label}},
		// The image brings the runner. An update inside a VM that lives for one
		// job would only cost time.
		RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
	}
	groupName := w.normGroup(w.groupName(remoteID, recordedGroup))
	if have == nil {
		if !wasCreating {
			if err := w.saveRemote(ctx, creating, groupName); err != nil {
				return false, err
			}
			remoteID, recordedGroup = creating, groupName
		}
		// Never let the SDK replay POST /runnerscalesets: after a lost response
		// or 5xx on a committed create, a retry gets 409 Conflict and hides the
		// ambiguous outcome.
		createCtx := scaleset.WithRequestRetry(ctx, func(c *scaleset.RetryConfig) { c.Max = 0 })
		have, err = w.client.CreateRunnerScaleSet(createCtx, want)
		if err != nil {
			if wasCreating {
				if isConflict(err) {
					return false, w.ambiguousCreate(0, w.normGroup(recordedGroup))
				}
				return false, err
			}
			if definiteNoCreate(err) {
				saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				err = errors.Join(err, w.saveRemote(saveCtx, 0, ""))
				cancel()
			}
			return false, err
		}
		if have == nil || have.ID <= 0 {
			return false, errors.New("GitHub created a scale set without returning its ID")
		}
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		err = w.saveRemote(saveCtx, have.ID, groupName)
		cancel()
		return err == nil, err
	} else if have.RunnerGroupID != group || !have.RunnerSetting.DisableUpdate || len(have.Labels) != 1 || have.Labels[0].Name != w.label {
		if have, err = w.client.UpdateRunnerScaleSet(ctx, have.ID, want); err != nil {
			return false, err
		}
	}
	return true, w.saveRemote(ctx, have.ID, groupName)
}

func (w *worker) groupName(remoteID int, recordedGroup string) string {
	if w.leave && remoteID == creating && recordedGroup != "" {
		return recordedGroup
	}
	return w.source.policy.RunnerGroup
}

func (w *worker) normGroup(name string) string {
	if isRepo(w.target.Name) || name == "" {
		return scaleset.DefaultRunnerGroup
	}
	return name
}

func isConflict(err error) bool {
	status, _ := said(err)
	return status == http.StatusConflict || errors.Is(err, scaleset.ConflictError)
}

// definiteNoCreate reports whether an error from an unretried
// CreateRunnerScaleSet call either proves no scale set was created or is a
// conflict that must be honored instead of adopting a potentially unrelated one.
func definiteNoCreate(err error) bool {
	if strings.Contains(err.Error(), "failed to create new actions service request:") ||
		strings.Contains(err.Error(), "validating runner scale set:") ||
		strings.Contains(err.Error(), "failed to marshal runner scale set:") {
		return true
	}
	status, _ := said(err)
	if status/100 == 4 && status != http.StatusRequestTimeout {
		return true
	}
	if errors.Is(err, scaleset.BadRequestError) || errors.Is(err, scaleset.UnauthorizedError) ||
		errors.Is(err, scaleset.NotFoundError) || errors.Is(err, scaleset.ConflictError) {
		return true
	}
	if opErr, ok := errors.AsType[*net.OpError](err); ok && opErr.Op == "dial" {
		return true
	}
	var verifyErr *tls.CertificateVerificationError
	var unknownAuthErr x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var invalidErr x509.CertificateInvalidError
	return errors.As(err, &verifyErr) || errors.As(err, &unknownAuthErr) ||
		errors.As(err, &hostnameErr) || errors.As(err, &invalidErr)
}

// group returns GitHub's number for the runner group. The default one is 1, and
// repositories have no other.
func (w *worker) group(ctx context.Context, remoteID int, recordedGroup string) (int, error) {
	name := w.groupName(remoteID, recordedGroup)
	if w.leave && remoteID != creating { // the number will do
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

func (w *worker) ambiguousCreate(remoteID int, group string) error {
	what, other := "Runherd will create a new one", "If it belongs to another server, give your sizes other names or use another runner_group."
	if w.leave {
		what, other = "Runherd will finish removing its record", "If it belongs to another server, leave it there."
	}
	if remoteID > 0 {
		return problem(fmt.Sprintf("A previous attempt to create a scale set named %q in %s (runner group %q) had an unknown result, and a scale set with that name exists now (ID %d). Because GitHub's scale set API does not record which server created it, Runherd leaves it alone and will not adopt, update, or delete it. If it was left behind by this server, delete it here and %s: %s. %s",
			w.label, w.target.Name, group, remoteID, what, settings(&w.target, "/actions/runners"), other))
	}
	return problem(fmt.Sprintf("A previous attempt to create a scale set named %q in %s (runner group %q) had an unknown result, and creating it again conflicted with an existing scale set. Because GitHub's scale set API does not record which server created it, Runherd will not adopt, update, or delete it. Check %s and delete it if it was left behind by this server. %s",
		w.label, w.target.Name, group, settings(&w.target, "/actions/runners"), other))
}

var (
	// ErrScaleSetNotPending reports that a scale set is not awaiting resolution
	// of an interrupted creation (RemoteID != -1).
	ErrScaleSetNotPending = errors.New("scale set is not pending creation")
	// ErrScaleSetGroupConflict reports that a pending scale set already recorded
	// a different runner group.
	ErrScaleSetGroupConflict = errors.New("pending scale set already recorded a different runner group")
	// ErrScaleSetInvalid reports invalid input for pending scale set recovery.
	ErrScaleSetInvalid = errors.New("invalid pending scale set recovery request")
)

// PendingScaleSetOptions describes an administrator-confirmed recovery for a
// scale set left with an unknown creation outcome (RemoteID == -1), such as a
// legacy record whose runner group was not recorded.
type PendingScaleSetOptions struct {
	TargetID  string
	Label     string
	Group     string
	Confirmed bool
}

// CheckPendingScaleSet validates opts against db and returns the target and
// normalized runner group without modifying the store.
func CheckPendingScaleSet(ctx context.Context, db *store.Store, opts PendingScaleSetOptions) (*store.Target, string, error) {
	target, _, group, err := checkPendingScaleSet(ctx, db, opts)
	return target, group, err
}

func validatePendingScaleSet(target *store.Target, set *store.ScaleSet, label, rawGroup string) (string, error) {
	if set.RemoteID != creating {
		return "", fmt.Errorf("%w: scale set %q in %s has remote_id=%d", ErrScaleSetNotPending, label, target.Name, set.RemoteID)
	}
	group := strings.TrimSpace(rawGroup)
	if isRepo(target.Name) {
		if group != "" && group != scaleset.DefaultRunnerGroup {
			return "", fmt.Errorf("%w: repository %s only has runner group %q, not %q", ErrScaleSetInvalid, target.Name, scaleset.DefaultRunnerGroup, group)
		}
		group = scaleset.DefaultRunnerGroup
	} else if group == "" {
		return "", fmt.Errorf("%w: runner group is required to resolve pending scale set %q in %s", ErrScaleSetInvalid, label, target.Name)
	}
	if set.Group != "" {
		existing := set.Group
		if isRepo(target.Name) {
			existing = scaleset.DefaultRunnerGroup
		}
		if existing != group {
			return "", fmt.Errorf("%w: scale set %q in %s already recorded runner group %q, refusing to replace with %q", ErrScaleSetGroupConflict, label, target.Name, existing, group)
		}
	}
	return group, nil
}

func checkPendingScaleSet(ctx context.Context, db *store.Store, opts PendingScaleSetOptions) (*store.Target, *store.ScaleSet, string, error) {
	if !opts.Confirmed {
		return nil, nil, "", fmt.Errorf("%w: pending scale set recovery requires explicit administrator confirmation", ErrScaleSetInvalid)
	}
	if opts.TargetID == "" || opts.Label == "" {
		return nil, nil, "", fmt.Errorf("%w: target ID and label are required", ErrScaleSetInvalid)
	}
	target, err := db.Target(ctx, opts.TargetID)
	if err != nil {
		return nil, nil, "", err
	}
	set, err := db.ScaleSet(ctx, opts.TargetID, opts.Label)
	if err != nil {
		return nil, nil, "", err
	}
	group, err := validatePendingScaleSet(target, set, opts.Label, opts.Group)
	if err != nil {
		return nil, nil, "", err
	}
	return target, set, group, nil
}

// ResolvePendingScaleSet records the administrator-verified runner group for a
// pending scale set (RemoteID == -1) so reconciliation can check that group.
// It keeps RemoteID at -1 and never adopts, updates, or deletes any remote
// scale set; the next ensure will still refuse to proceed if a matching remote
// scale set exists in that group.
func ResolvePendingScaleSet(ctx context.Context, db *store.Store, opts PendingScaleSetOptions) error {
	target, set, _, err := checkPendingScaleSet(ctx, db, opts)
	if err != nil {
		return err
	}
	_, err = db.UpdateScaleSet(ctx, set.ID, func(cur *store.ScaleSet) error {
		group, err := validatePendingScaleSet(target, cur, opts.Label, opts.Group)
		if err != nil {
			return err
		}
		cur.Group = group
		return nil
	})
	return err
}

// ResolvePendingScaleSet calls ResolvePendingScaleSet on the controller's store
// and wakes reconciliation.
func (c *Controller) ResolvePendingScaleSet(ctx context.Context, opts PendingScaleSetOptions) error {
	if err := ResolvePendingScaleSet(ctx, c.DB, opts); err != nil {
		return err
	}
	if wake, ok := c.pendingWake.LoadAndDelete(pendingKey{opts.TargetID, opts.Label}); ok {
		close(wake.(chan struct{}))
	}
	c.Refresh()
	return nil
}

func (w *worker) pendingUnknownGroup() error {
	groupArg := " --group <RUNNER_GROUP>"
	if isRepo(w.target.Name) {
		groupArg = ""
	}
	return problem(fmt.Sprintf("A previous attempt to create a scale set named %q in %s had an unknown result, and its runner group was not recorded. Because GitHub's scale set API does not record which server created it, Runherd leaves any matching scale set alone and will not adopt, update, or delete it. Check %s (all runner groups for an organization) and remove any orphaned scale set named %q that belonged to this server and has no active jobs, then run: runherd github resolve-pending %s %s%s --confirm",
		w.label, w.target.Name, settings(&w.target, "/actions/runners"), w.label, w.target.Name, w.label, groupArg))
}

func (w *worker) pendingOtherGroup(recorded, current string) error {
	return problem(fmt.Sprintf("A previous attempt to create a scale set named %q in %s in runner group %q had an unknown result, and runner_group is now %q. Runherd will not abandon the pending creation or create a second scale set until it is resolved. Change runner_group back to %q to resolve it (deleting any orphaned scale set named %q there if needed): %s",
		w.label, w.target.Name, recorded, current, recorded, w.label, settings(&w.target, "/actions/runner-groups")))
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
			err := w.c.Fleet.EndIf(ctx, i.ID, "its runner was deleted at GitHub", func(cur *store.Instance) bool {
				return cur.ScaleSetID == w.set.ID && !cur.HadJob()
			})
			if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, fleet.ErrState) {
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
	if err := w.closeJobs(ctx, true, api.JobQueued, api.JobAssigned, api.JobRunning); err != nil {
		return err
	}
	w.set.RemoteID, w.set.Group, w.set.LastMessageID, w.set.Assigned, w.set.Available = 0, "", 0, 0, 0
	return w.put(ctx)
}

// closeJobs ends the records of jobs that GitHub no longer knows here.
func (w *worker) closeJobs(ctx context.Context, resetMsg bool, states ...api.JobState) error {
	for {
		open, err := w.c.DB.Jobs(ctx, store.JobFilter{ScaleSetID: w.set.ID, States: states, Limit: 500})
		if err != nil || len(open) == 0 {
			return err
		}
		for _, j := range open {
			advance(j, api.JobCompleted, time.Time{})
			j.Result = "gone"
			if resetMsg {
				j.LastMsgID, j.LastMsgParts = 0, 0
			}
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
	remoteID, _, err := w.remote(ctx)
	if err != nil {
		return err
	}
	if err := w.client.DeleteRunnerScaleSet(ctx, remoteID); err != nil && !errors.Is(err, scaleset.NotFoundError) {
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
			var id int
			if id, _, err = w.remote(ctx); err == nil {
				if _, err = w.ensure(ctx); err == nil {
					checked = time.Now()
					var newID int
					if newID, _, err = w.remote(ctx); err == nil && newID != id {
						return errReopen
					}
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

const (
	jobMsgCompleted uint8 = 1 << iota
	jobMsgAvailable
	jobMsgAssigned
	jobMsgStarted
)

const (
	msgUnseen uint8 = iota
	msgRunningNow
	msgAlreadyDone
)

type jobMsgKey struct {
	requestID int64
	part      uint8
}

func (w *worker) record(ctx context.Context, m *scaleset.RunnerScaleSetMessage) error {
	if err := w.enter(ctx); err != nil {
		return err
	}
	defer w.exit()
	if m.MessageID > 0 && m.MessageID == w.set.LastMessageID {
		return nil
	}
	seen := map[jobMsgKey]uint8{}
	// One message can tell a job's whole life. Offers come after completions,
	// because GitHub takes a job back that no runner has picked up in time, and
	// offers it again.
	for _, j := range m.JobCompletedMessages {
		instance, err := w.instance(ctx, j.RunnerName)
		if err != nil {
			return err
		}
		var finishInstance bool
		if err := w.jobMsg(ctx, m.MessageID, jobMsgCompleted, j.JobMessageBase, seen, func(r *store.Job, already bool) bool {
			if m.MessageID > 0 && r.LastMsgID > m.MessageID {
				return false
			}
			if already {
				// Retry Fleet.Finished only if this completion is still the job's current state.
				finishInstance = instance != "" && r.State == api.JobCompleted && r.InstanceID == instance
				return false
			}
			if staleCompletion(r, j.FinishTime, j.RunnerName, instance) {
				// Retry Fleet.Finished only if this exact completion is still
				// the job's current state (PutJob succeeded before Finished failed).
				finishInstance = instance != "" && r.State == api.JobCompleted && r.InstanceID == instance && !j.FinishTime.IsZero() && r.LastFinishedAt.Equal(j.FinishTime)
				return false
			}
			advance(r, api.JobCompleted, j.FinishTime)
			if !j.FinishTime.IsZero() && j.FinishTime.After(r.LastFinishedAt) {
				r.FinishedAt = j.FinishTime.UTC()
				r.LastFinishedAt = j.FinishTime.UTC()
			}
			r.AcquireMiss = false
			r.Result = strings.ToLower(j.Result)
			r.InstanceID = cmp.Or(instance, r.InstanceID)
			finishInstance = instance != ""
			return true
		}); err != nil {
			return err
		}
		if finishInstance {
			if err := w.c.Fleet.Finished(ctx, instance); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
	}
	for _, j := range m.JobAvailableMessages {
		if err := w.jobMsg(ctx, m.MessageID, jobMsgAvailable, j.JobMessageBase, seen, func(r *store.Job, already bool) bool {
			if already {
				return false
			}
			if r.State != api.JobCompleted {
				return false
			}
			if !j.FinishTime.IsZero() && !r.LastFinishedAt.IsZero() && j.FinishTime.Before(r.LastFinishedAt) {
				return false
			}
			reopen(r)
			return true
		}); err != nil {
			return err
		}
	}
	for _, j := range m.JobAssignedMessages {
		if err := w.jobMsg(ctx, m.MessageID, jobMsgAssigned, j.JobMessageBase, seen, func(r *store.Job, already bool) bool {
			if already {
				return false
			}
			if seen[jobMsgKey{requestID: j.RunnerRequestID, part: jobMsgCompleted}] == msgUnseen && canReopenSyntheticGone(r, j.ScaleSetAssignTime) {
				reopen(r)
			}
			prev := r.State
			prevAssigned, prevLocal := r.AssignedAt, r.StartLocal
			advance(r, api.JobAssigned, j.ScaleSetAssignTime)
			if r.State == api.JobAssigned && r.StartLocal && !j.ScaleSetAssignTime.IsZero() {
				r.AssignedAt = j.ScaleSetAssignTime.UTC()
				r.StartLocal = false
			}
			return r.State != prev || !r.AssignedAt.Equal(prevAssigned) || r.StartLocal != prevLocal
		}); err != nil {
			return err
		}
	}
	for _, j := range m.JobStartedMessages {
		instance, err := w.instance(ctx, j.RunnerName)
		if err != nil {
			return err
		}
		var jobID string
		var startInstance bool
		if err := w.jobMsg(ctx, m.MessageID, jobMsgStarted, j.JobMessageBase, seen, func(r *store.Job, already bool) bool {
			jobID = r.ID
			if already {
				startInstance = instance != "" && (m.MessageID == 0 || r.LastMsgID == m.MessageID) && r.State == api.JobRunning && r.InstanceID == instance
				return false
			}
			if seen[jobMsgKey{requestID: j.RunnerRequestID, part: jobMsgCompleted}] == msgUnseen && canReopenSyntheticGone(r, j.RunnerAssignTime) {
				reopen(r)
			}
			prevState, prevInst := r.State, r.InstanceID
			advance(r, api.JobRunning, j.RunnerAssignTime)
			if r.State == api.JobRunning && (prevState != api.JobRunning || r.InstanceID == "") {
				r.InstanceID = cmp.Or(instance, r.InstanceID)
			}
			startInstance = instance != "" && r.State == api.JobRunning && r.InstanceID == instance
			return r.State != prevState || r.InstanceID != prevInst
		}); err != nil {
			return err
		}
		if startInstance {
			if err := w.c.Fleet.Started(ctx, instance, jobID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
	}
	next := *w.set
	if s := m.Statistics; s != nil {
		next.Assigned, next.Available = s.TotalAssignedJobs, s.TotalAvailableJobs
	}
	if m.MessageID > 0 {
		next.LastMessageID = m.MessageID
	}
	next.SeenAt = time.Now().UTC()
	if err := w.putSet(ctx, &next); err != nil {
		return err
	}
	if m.Statistics != nil {
		w.counted = true
	}
	select {
	case w.news <- struct{}{}:
	default:
	}
	return nil
}

// staleCompletion reports whether a JobCompleted message belongs to an earlier
// attempt than the job's current recorded state.
func staleCompletion(r *store.Job, finish time.Time, runnerName, instance string) bool {
	if !finish.IsZero() && !r.LastFinishedAt.IsZero() && !finish.After(r.LastFinishedAt) {
		return true
	}
	if r.State == api.JobRunning {
		if r.InstanceID != "" {
			if instance != "" {
				return instance != r.InstanceID
			}
			if runnerName != "" {
				return true
			}
		}
		if !r.StartLocal && !finish.IsZero() && !r.StartedAt.IsZero() && finish.Before(r.StartedAt) {
			return true
		}
	}
	if r.State == api.JobAssigned && !r.StartLocal && !finish.IsZero() && !r.AssignedAt.IsZero() && finish.Before(r.AssignedAt) {
		return true
	}
	if finish.IsZero() && r.State == api.JobCompleted && !r.AcquireMiss {
		return true
	}
	return false
}

// jobMsg creates or changes the record of one job, recording which phases of
// msgID have already been persisted so a redelivery (including with zero
// FinishTime after a PutScaleSet failure or restart) never replays them or
// emits JobStarted twice.
func (w *worker) jobMsg(ctx context.Context, msgID int, part uint8, m scaleset.JobMessageBase, seen map[jobMsgKey]uint8, change func(*store.Job, bool) bool) error {
	created := false
	r, err := w.c.DB.JobByRequest(ctx, w.set.ID, m.RunnerRequestID)
	if errors.Is(err, store.ErrNotFound) {
		created = true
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
	key := jobMsgKey{requestID: m.RunnerRequestID, part: part}
	firstForCall := seen[key] == msgUnseen
	already := seen[key] == msgAlreadyDone
	if firstForCall {
		if !created && msgID > 0 && (r.LastMsgID > msgID || (r.LastMsgID == msgID && r.LastMsgParts&part != 0)) {
			seen[key] = msgAlreadyDone
			already = true
		} else {
			seen[key] = msgRunningNow
		}
	}
	prevState := r.State
	changed := change(r, already)
	markMsg := false
	if msgID > 0 && firstForCall && !already {
		if r.LastMsgID != msgID {
			r.LastMsgID, r.LastMsgParts = msgID, 0
		}
		if r.LastMsgParts&part == 0 {
			r.LastMsgParts |= part
			markMsg = true
		}
	}
	if !created && !changed && !markMsg {
		return nil
	}
	if err := w.c.DB.PutJob(ctx, r); err != nil {
		return err
	}
	if !already && w.c.JobStarted != nil && prevState != api.JobRunning && r.State == api.JobRunning {
		queued, started := cmp.Or(m.QueueTime, r.QueuedAt), cmp.Or(m.RunnerAssignTime, r.StartedAt)
		w.c.JobStarted(w.label, max(0, started.Sub(queued)))
	}
	return nil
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
		r.StartLocal = when.IsZero()
		r.AssignedAt = at(when)
	case api.JobRunning:
		r.StartLocal = when.IsZero()
		r.StartedAt = at(when)
	case api.JobCompleted:
		r.FinishedAt = at(when)
	}
}

func reopen(r *store.Job) {
	r.StartLocal, r.AcquireMiss = false, false
	r.State, r.Result, r.InstanceID = api.JobQueued, "", ""
	r.AssignedAt, r.StartedAt, r.FinishedAt = time.Time{}, time.Time{}, time.Time{}
}

// canReopenSyntheticGone reports whether an authoritative JobAssigned or
// JobStarted message may reopen a job locally closed as "gone".
func canReopenSyntheticGone(r *store.Job, when time.Time) bool {
	if !r.AcquireMiss {
		return false
	}
	if !when.IsZero() && !r.LastFinishedAt.IsZero() {
		return when.After(r.LastFinishedAt)
	}
	return true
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
	// Do not let the SDK replay POST /acquirejobs on transport errors or
	// ambiguous 5xx responses: after a lost or failed response on a committed
	// acquire, a non-idempotent retry omits already-acquired IDs and can hide
	// them as gone before JobAssigned arrives. Keep c.Max from the worker
	// context so pre-acquire admin token exchange 401/403 retries (applied by
	// the SDK after ShouldRetry) and OnRateLimit policies still run;
	// AcquireJobs handles 401 session refresh outside RetryConfig.
	acquireCtx := scaleset.WithRequestRetry(ctx, func(c *scaleset.RetryConfig) {
		c.ShouldRetry = func(ctx context.Context, _ *http.Response, _ error) (bool, error) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, ctxErr
			}
			return false, nil
		}
	})
	got, err := w.session.AcquireJobs(acquireCtx, ids)
	if err != nil {
		return fmt.Errorf("take jobs: %w", err)
	}
	for _, j := range queued {
		if slices.Contains(got, j.RequestID) {
			advance(j, api.JobAssigned, time.Time{})
			j.Result = ""
			w.set.Assigned++ // the next message carries the real number
		} else {
			// Canceled, or another runner was faster (or an earlier response was lost).
			advance(j, api.JobCompleted, time.Time{})
			j.Result = "gone"
			j.AcquireMiss = true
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
		if err := w.closeJobs(ctx, false, api.JobAssigned, api.JobRunning); err != nil {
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
	regCtx, cancelReg := context.WithCancel(ctx)
	defer cancelReg()
	var g errgroup.Group
	g.SetLimit(8)
	for _, i := range ready {
		if w.limit.left() > 0 || regCtx.Err() != nil {
			break
		}
		g.Go(func() error {
			if w.limit.left() > 0 || regCtx.Err() != nil {
				return nil
			}
			if err := w.registerOne(ctx, regCtx, i, waited); err != nil {
				w.limit.hit(err)
				if patience(err) > 0 {
					cancelReg()
				}
				return fmt.Errorf("register %s: %w", i.ID, err)
			}
			return nil
		})
	}
	return g.Wait()
}

func (w *worker) registerOne(ctx, regCtx context.Context, i store.Instance, waited time.Duration) error {
	if w.limit.left() > 0 || regCtx.Err() != nil {
		return regCtx.Err()
	}
	name := w.label + "-" + strings.TrimPrefix(i.ID, "ins-")
	if i.Runner == "" {
		if err := w.c.Fleet.Update(ctx, i.ID, func(i *store.Instance) { i.Runner = name }); err != nil {
			return err
		}
	} else if err := w.removeRunner(regCtx, &i); err != nil {
		// An earlier attempt may have got through to GitHub.
		return err
	}
	if w.limit.left() > 0 || regCtx.Err() != nil {
		return regCtx.Err()
	}
	jit, err := w.client.GenerateJitRunnerConfig(regCtx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: name, WorkFolder: "_work"}, w.set.RemoteID)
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
// got one or its runner identity is missing (for example after restoring an
// older record).
func (w *worker) dismiss(ctx context.Context, i *store.Instance, end func() error) (gone bool, err error) {
	if i.Runner == "" && i.RunnerID == 0 {
		w.log.Warn("refusing to dismiss assigned VM with unknown runner identity", "instance", i.ID)
		return false, nil
	}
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
		if i.Runner == "" {
			return errors.New("cannot verify runner without a name or ID")
		}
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
