package github

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"golang.org/x/sync/errgroup"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/version"
)

const (
	discoverEvery = time.Minute
	// connecting bounds how many workers of one App set themselves up at the same
	// time, so that a start with hundreds of repositories does not run into
	// GitHub's rate limits.
	connecting = 8
	// missingFor is how long no machine may offer a size before its scale sets
	// are deleted. A machine may only be on its way into this fleet again.
	missingFor = 10 * time.Minute
	// failingFor is how long GitHub may give no list of accounts before people
	// hear about it.
	failingFor = 3 * time.Minute
	// disconnectFor bounds how long a disconnected App is kept to clean up with.
	disconnectFor = 24 * time.Hour
	keyOwner      = "github.owner"
)

// Controller finds out who sends jobs, and runs one worker per target and label.
type Controller struct {
	DB    *store.Store
	Box   *secrets.Box
	Fleet *fleet.Fleet
	Apps  []config.GitHub
	Sizes map[string]config.Size
	Jobs  config.Jobs
	HTTP  *http.Client
	Log   *slog.Logger
	// Watch gets between the controller and HTTP's transport, for somebody who
	// wants to see the traffic. It may be nil.
	Watch func(http.RoundTripper) http.RoundTripper
	// JobStarted, when set, runs synchronously after the first successfully
	// persisted transition of a GitHub job to running, with its size label and
	// queue wait. It runs under the worker's lock, so it must not do I/O or call
	// back into the controller or fleet.
	JobStarted func(size string, wait time.Duration)

	once  sync.Once
	kick  chan struct{}
	owner string // what our sessions at GitHub are called

	errorMu  sync.Mutex
	problems map[string]string // what is wrong with a target as a whole, by ID
	apps     map[string]status // by name

	// Only workers restoring a legacy scale set need an administrative wake-up.
	pendingWake sync.Map // pendingKey -> chan struct{}

	// Only Run uses these.
	sources  []*source
	shadowed []*store.App // disconnected DB Apps shadowed by a config-file App
	running  map[duty]*running
	offered  map[string]time.Time // when a machine was last there for an App's size
}

type instKey struct {
	app          string
	installation int64
}

// duty is what one worker does. A worker is restarted when any of it changes.
type duty struct {
	source       *source
	target       string // ID
	name         string
	installation int64
	label        string
	leave        bool // delete the scale set once its last job has ended
}

type running struct {
	stop context.CancelFunc
	done chan struct{}
}

// status is what people can know about an App as a whole.
type status struct {
	known   bool   // whether GitHub has said where it is installed
	problem string // why GitHub does not say so
}

// Status reports whether GitHub has said where an App is installed, and if it does
// not, why.
func (c *Controller) Status(app string) (known bool, problem string) {
	c.errorMu.Lock()
	defer c.errorMu.Unlock()
	return c.apps[app].known, c.apps[app].problem
}

func (c *Controller) init() {
	c.once.Do(func() {
		c.kick = make(chan struct{}, 1)
		c.running = map[duty]*running{}
		c.offered = map[string]time.Time{}
		c.problems = map[string]string{}
	})
}

// Refresh looks for new repositories and Apps now instead of at the next round.
func (c *Controller) Refresh() {
	c.init()
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// Run serves all targets until ctx ends.
func (c *Controller) Run(ctx context.Context) error {
	c.init()
	owner, err := c.DB.Get(ctx, keyOwner)
	if errors.Is(err, store.ErrNotFound) {
		owner = []byte(id.New("runherd"))
		err = c.DB.Set(ctx, keyOwner, owner)
	}
	if err != nil {
		return err
	}
	c.owner = string(owner)
	client := forPolls(c.HTTP)
	c.HTTP = client
	defer client.CloseIdleConnections()
	if c.Watch != nil {
		watched := *client
		watched.Transport = c.Watch(client.Transport)
		c.HTTP = &watched
	}
	defer func() { c.stop(func(duty) bool { return true }) }()
	var roundRetry backoff
	for all := false; ; {
		changed, offers := c.Fleet.Changed(fleet.Machines), c.offers()
		err := c.round(ctx, all)
		all = false
		wait := discoverEvery
		if err != nil {
			if ctx.Err() == nil {
				c.Log.Error("could not bring the work for GitHub up to date", "error", err)
			}
			// Never let a past s.next cause a tight spin while the DB fails.
			wait = roundRetry.after(err)
		} else {
			roundRetry = backoff{}
			for _, s := range c.sources {
				if s.rest != nil {
					wait = min(wait, time.Until(s.next))
				}
			}
			wait = max(wait, 0)
		}
		for next := time.NewTimer(wait); next != nil; {
			select {
			case <-ctx.Done():
				next.Stop()
				return ctx.Err()
			case <-next.C:
				next = nil
			case <-c.kick:
				next.Stop()
				all, next = true, nil
			case <-changed:
				// Machines change all the time, what they can run hardly ever.
				changed = c.Fleet.Changed(fleet.Machines)
				if !slices.Equal(c.offers(), offers) {
					next.Stop()
					next = nil
				}
			}
		}
	}
}

// offers lists what the machines could run now, by App and size.
func (c *Controller) offers() []string {
	var out []string
	for _, s := range c.sources {
		for name := range c.Sizes {
			if c.Fleet.Offered(name, s.policy.Machines) {
				out = append(out, s.app.Name+"/"+name)
			}
		}
	}
	slices.Sort(out)
	return out
}

// round asks GitHub about the Apps whose turn it is, or about all of them, and
// adapts targets and workers.
func (c *Controller) round(ctx context.Context, all bool) error {
	if err := c.load(ctx); err != nil {
		return err
	}
	targets, err := c.DB.Targets(ctx)
	if err != nil {
		return err
	}
	repos := map[int64]bool{} // installations of which we know single repositories
	active := map[string]*store.Target{}
	for _, t := range targets {
		if !t.Gone && isRepo(t.Name) {
			repos[t.InstallationID] = true
			if t.Kind == "github" {
				active[t.ID] = t
			}
		}
	}
	var wg sync.WaitGroup
	for _, s := range c.sources {
		if s.rest != nil && (all && patience(s.err) == 0 || !time.Now().Before(s.next)) {
			s.db, s.active = c.DB, active
			wg.Go(func() { s.ask(ctx, repos, c.Log) })
		}
	}
	wg.Wait()
	for _, s := range c.sources {
		s.active = nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return c.arrange(ctx, targets)
}

func isRepo(name string) bool {
	return strings.Contains(name, "/") && !strings.HasPrefix(name, "enterprises/")
}

// load reads the Apps from the configuration file and those that were connected
// at run time. An entry in the file that has the name of a connected App and no
// client ID sets that App's policy.
func (c *Controller) load(ctx context.Context) error {
	stored, err := c.DB.Apps(ctx)
	if err != nil {
		return err
	}
	var all []*source
	policies := map[string]config.Policy{}
	for _, g := range c.Apps {
		if g.ClientID == "" {
			policies[g.Name] = g.Policy
			continue
		}
		s := &source{app: App{Name: g.Name, URL: g.URL, ClientID: g.ClientID}, policy: g.Policy}
		if len(g.SignCommand) > 0 {
			s.app.Signer, s.key = CommandSigner(g.ClientID, g.SignCommand), commandFingerprint(g.SignCommand)
		} else {
			key, err := os.ReadFile(g.PrivateKeyFile)
			s.sign(key, err)
		}
		all = append(all, s)
	}
	var shadowed []*store.App
	for _, a := range stored {
		if slices.ContainsFunc(all, func(s *source) bool { return s.app.Name == a.Name }) {
			if !a.Removed.IsZero() {
				shadowed = append(shadowed, a)
				continue
			}
			if c.sources == nil {
				c.Log.Error("the configuration file has a GitHub App with the name of a connected one, which is ignored now", "app", a.Name)
			}
			continue
		}
		s := &source{app: App{Name: a.Name, URL: a.URL, ClientID: a.ClientID}, policy: config.Policy{RunnerGroup: scaleset.DefaultRunnerGroup}, stored: a}
		if p, ok := policies[a.Name]; ok {
			s.policy = p
		}
		s.sign(c.Box.Open("app/"+a.ID, a.KeySealed))
		all = append(all, s)
	}
	for n, s := range all {
		var old *source
		if at := slices.IndexFunc(c.sources, func(old *source) bool { return old.app.Name == s.app.Name }); at >= 0 {
			old = c.sources[at]
		}
		if s.badKey != "" && (old == nil || old.badKey != s.badKey) {
			c.Log.Error("cannot use the key of a GitHub App", "app", s.app.Name, "error", s.badKey)
		}
		// Keep one that is the same, or whose key cannot be read right now.
		if old != nil && (s.badKey != "" || old.key == s.key && old.app.URL == s.app.URL && old.app.ClientID == s.app.ClientID) {
			old.stored, old.badKey = s.stored, s.badKey
			all[n] = old
			continue
		}
		s.since, s.connect = time.Now(), make(chan struct{}, connecting)
		s.places, s.repos = map[int64]*place{}, map[string]checked{}
		if s.badKey == "" {
			s.rest = newREST(s.app, c.HTTP)
		} else {
			s.err = problem("The key of the GitHub App " + s.app.Name + " cannot be used: " + s.badKey)
		}
	}
	c.sources = all
	c.shadowed = shadowed
	return nil
}

// arrange brings targets and workers in line with what GitHub last said.
func (c *Controller) arrange(ctx context.Context, targets []*store.Target) error {
	list, err := c.DB.ScaleSets(ctx)
	if err != nil {
		return err
	}
	sets := map[string][]*store.ScaleSet{}
	for _, v := range list {
		sets[v.TargetID] = append(sets[v.TargetID], v)
	}
	var errs []error
	duties := map[duty]store.Target{}
	problems := map[string]string{}
	served := map[string]bool{}
	unresolved := map[instKey]bool{}
	unresolvedApp := map[string]bool{}
	retired := map[string]bool{}
	type pendingDelete struct {
		d   duty
		t   store.Target
		set *store.ScaleSet
	}
	var toDelete []pendingDelete
	leave := func(d duty, t *store.Target, set *store.ScaleSet) {
		d.label, d.leave = set.Label, true
		if set.RemoteID != 0 {
			duties[d] = *t
		} else {
			toDelete = append(toDelete, pendingDelete{d: d, t: *t, set: set})
		}
	}
	for _, s := range c.sources {
		for installation, p := range s.places {
			for _, f := range p.wanted {
				if s.removed() {
					break
				}
				t, retiredID, err := c.target(ctx, s, installation, f, served)
				if retiredID != "" {
					retired[retiredID] = true
					for _, old := range targets {
						if old.ID == retiredID {
							old.Gone = true
							break
						}
					}
				}
				if err != nil {
					errs = append(errs, err)
					unresolved[instKey{s.app.Name, installation}] = true
					unresolvedApp[s.app.Name] = true
					continue
				}
				if t == nil {
					continue
				}
				// A disconnect can reuse this discovery result. Remember which
				// target we resolved even if the workflow check failed.
				if re, ok := p.repoErrs[f.name]; ok && re.id == f.id {
					re.targetID = t.ID
					p.repoErrs[f.name] = re
				}
				served[t.ID] = true
				problems[t.ID] = s.problem(p, t)
				d := duty{source: s, target: t.ID, name: t.Name, installation: installation}
				labels := c.labels(s, sets[t.ID])
				for _, d.label = range labels {
					duties[d] = *t
				}
				for _, set := range sets[t.ID] {
					if !slices.Contains(labels, set.Label) {
						leave(d, t, set)
					}
				}
			}
		}
	}

	isUnresolved := func(t *store.Target) bool {
		if unresolved[instKey{t.App, t.InstallationID}] {
			return true
		}
		if !unresolvedApp[t.App] {
			return false
		}
		n := slices.IndexFunc(c.sources, func(s *source) bool { return s.app.Name == t.App })
		return n < 0 || c.sources[n].places[t.InstallationID] == nil
	}
	idle := map[string]bool{} // targets that cannot send jobs
	for _, t := range targets {
		if t.Kind != "github" || served[t.ID] || isUnresolved(t) {
			continue
		}
		if t.Gone {
			idle[t.ID] = true // its worker may have started VMs until it stopped
			// Retired targets (replaced by a different immutable GitHub ID)
			// must leave their old scale sets so the replacement target is not
			// permanently blocked by foreign(). Clean up using the live URL
			// rather than the #deleted-<id> fragment stored on the retired row.
			if (retired[t.ID] || isRetiredTarget(t)) && len(sets[t.ID]) > 0 {
				if n := slices.IndexFunc(c.sources, func(s *source) bool { return s.app.Name == t.App }); n >= 0 {
					s := c.sources[n]
					p := s.places[t.InstallationID]
					if s.known && p != nil && !p.suspended && (!isRepo(t.Name) || (p.known && p.err == nil && p.usable[t.Name])) {
						lt := *t
						lt.URL = s.app.URL + "/" + t.Name
						for _, set := range sets[t.ID] {
							leave(duty{source: s, target: t.ID, name: t.Name, installation: t.InstallationID}, &lt, set)
						}
					}
				}
			}
			continue
		}
		var s *source
		if n := slices.IndexFunc(c.sources, func(s *source) bool { return s.app.Name == t.App }); n >= 0 {
			s = c.sources[n]
			if !s.known {
				problems[t.ID] = s.problem(nil, t)
				continue // nothing is certain yet
			}
			p := s.places[t.InstallationID]
			switch {
			case p == nil:
			case p.suspended:
				idle[t.ID] = true
				problems[t.ID] = explain(&Error{Status: http.StatusForbidden, Message: "This installation has been suspended"}, t)
				continue
			case isRepo(t.Name) && (!p.known || p.err != nil):
				problems[t.ID] = s.problem(p, t)
				continue
			case isRepo(t.Name) && !s.removed() && p.matchesRepoErr(t):
				problems[t.ID] = s.problem(p, t)
				continue
			case len(sets[t.ID]) > 0 && (!isRepo(t.Name) || p.canRemoveSets(t)):
				problems[t.ID] = s.problem(p, t)
				for _, set := range sets[t.ID] {
					leave(duty{source: s, target: t.ID, name: t.Name, installation: t.InstallationID}, t, set)
				}
				continue
			}
		}
		if s == nil && len(sets[t.ID]) > 0 {
			c.Log.Warn("this server no longer has the GitHub App, so its scale sets stay at GitHub; delete them there", "app", t.App, "target", t.Name)
		}
		// Uninstalled, deleted or archived. The scale sets are remembered, in case
		// it comes back.
		idle[t.ID] = true
		if _, err := c.DB.UpdateTarget(ctx, t.ID, func(t *store.Target) error { t.Gone = true; return nil }); err != nil {
			errs = append(errs, err)
			continue
		}
		t.Gone = true
	}
	// Stop removed workers before ending idle VMs or deleting RemoteID==0 scale
	// set rows, and recheck state so a job or remote creation that finished just
	// in time is never killed or orphaned.
	c.stop(func(d duty) bool {
		if _, ok := duties[d]; ok {
			return false
		}
		return !unresolved[instKey{d.source.app.Name, d.installation}]
	})
	for _, item := range toDelete {
		if unresolved[instKey{item.d.source.app.Name, item.d.installation}] {
			continue
		}
		cur, err := c.DB.ScaleSet(ctx, item.t.ID, item.set.Label)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if cur.ID != item.set.ID {
			continue
		}
		if cur.RemoteID != 0 {
			// The worker persisted a remote ID (or creating marker) while stopping.
			duties[item.d] = item.t
			continue
		}
		if err := c.DB.DeleteScaleSet(ctx, cur.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			errs = append(errs, err)
		}
	}
	for _, i := range c.Fleet.Instances(func(i *store.Instance) bool { return idle[i.TargetID] && !i.HadJob() }) {
		targetID := i.TargetID
		err := c.Fleet.EndIf(ctx, i.ID, "the GitHub App cannot be used there any more", func(cur *store.Instance) bool {
			return cur.TargetID == targetID && idle[cur.TargetID] && !cur.HadJob()
		})
		if err != nil && !errors.Is(err, store.ErrNotFound) && !errors.Is(err, fleet.ErrState) {
			errs = append(errs, err)
		}
	}
	for d, t := range duties {
		if c.running[d] == nil {
			// Mirror the toDelete defer for unresolved installations: never start
			// a leave worker or a second worker (e.g. after source rotation) while
			// an existing worker for the same target and label is retained.
			if unresolved[instKey{d.source.app.Name, d.installation}] && (d.leave || c.hasWorker(d.target, d.label)) {
				continue
			}
			errs = append(errs, c.start(ctx, d, t))
		}
	}
	apps := map[string]status{}
	for _, s := range c.sources {
		whole := &store.Target{Name: s.app.Name, URL: s.app.URL + "/" + s.app.Name}
		apps[s.app.Name] = status{s.known, s.problem(nil, whole)}
	}
	c.errorMu.Lock()
	c.problems, c.apps = problems, apps
	c.errorMu.Unlock()
	for _, t := range targets {
		if t.Kind == "github" && !retired[t.ID] && !isUnresolved(t) && t.Error != firstError(problems[t.ID], sets[t.ID]) {
			errs = append(errs, c.report(ctx, t.ID))
		}
	}
	return errors.Join(append(errs, c.disconnect(ctx, targets, unresolvedApp))...)
}

// disconnect forgets Apps that an administrator has removed, once their scale
// sets are deleted.
func (c *Controller) disconnect(ctx context.Context, targets []*store.Target, unresolvedApp map[string]bool) error {
	for _, a := range c.shadowed {
		c.Log.Info("the disconnected GitHub App is shadowed by the configuration file; removing its stored record", "app", a.Name, "id", a.ID)
		if err := c.DB.DeleteApp(ctx, a.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		c.Refresh()
	}
	for _, s := range c.sources {
		if !s.removed() || unresolvedApp[s.app.Name] {
			continue
		}
		left := slices.ContainsFunc(targets, func(t *store.Target) bool { return t.App == s.app.Name && !t.Gone })
		if !left && s.known {
			var err error
			if left, err = c.retiredNeedsApp(ctx, s, targets); err != nil {
				return err
			}
		}
		status := 0
		if s.err != nil {
			status, _ = said(s.err)
		}
		refused := s.rest == nil || status == http.StatusUnauthorized || status == http.StatusNotFound
		if s.known && !left || refused || c.Fleet.Since(s.stored.Removed) > disconnectFor {
			c.Log.Info("the GitHub App is disconnected", "app", s.app.Name)
			if err := c.DB.DeleteApp(ctx, s.stored.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			c.Refresh()
		}
	}
	return nil
}

func (c *Controller) retiredNeedsApp(ctx context.Context, s *source, targets []*store.Target) (bool, error) {
	for d := range c.running {
		if d.source != nil && d.source.app.Name == s.app.Name {
			return true, nil
		}
	}
	var retiredTargets []*store.Target
	for _, t := range targets {
		if t.App != s.app.Name || !isRetiredTarget(t) {
			continue
		}
		p := s.places[t.InstallationID]
		if p != nil && (p.suspended || !isRepo(t.Name) || !p.known || p.err != nil || p.usable[t.Name]) {
			retiredTargets = append(retiredTargets, t)
		}
	}
	if len(retiredTargets) == 0 {
		return false, nil
	}
	sets, err := c.DB.ScaleSets(ctx)
	if err != nil {
		return false, err
	}
	for _, t := range retiredTargets {
		if slices.ContainsFunc(sets, func(set *store.ScaleSet) bool { return set.TargetID == t.ID }) {
			return true, nil
		}
	}
	return false, nil
}

func isRetiredTarget(t *store.Target) bool {
	return t.Gone && strings.HasSuffix(t.URL, "#deleted-"+t.ID)
}

func targetKey(appURL string, repo bool, id int64) string {
	return fmt.Sprintf("github.target/%s/%t/%d", appURL, repo, id)
}

// target returns the record of a target, which may have got a new name since. It
// returns nil when another App serves it already. Target creation/update and its
// immutable GitHub ID mapping are persisted in one transaction.
func (c *Controller) target(ctx context.Context, s *source, installation int64, f found, served map[string]bool) (*store.Target, string, error) {
	return c.DB.ResolveGitHubTarget(ctx, store.GitHubTargetInput{
		Key:            targetKey(s.app.URL, isRepo(f.name), f.id),
		App:            s.app.Name,
		Name:           f.name,
		URL:            s.app.URL + "/" + f.name,
		InstallationID: installation,
		NewID:          id.New("tgt"),
		CreatedAt:      time.Now().UTC(),
		Served:         served,
	})
}

// labels returns the sizes to offer at a target: those in the policy, or all that
// a machine could run.
func (c *Controller) labels(s *source, sets []*store.ScaleSet) []string {
	if len(s.policy.Labels) > 0 {
		return s.policy.Labels
	}
	var out []string
	for name := range c.Sizes {
		key := s.app.Name + "/" + name
		offered := c.Fleet.Offered(name, s.policy.Machines)
		if offered || c.offered[key].IsZero() {
			c.offered[key] = time.Now()
		}
		exists := slices.ContainsFunc(sets, func(v *store.ScaleSet) bool { return v.Label == name && v.RemoteID != 0 })
		if offered || exists && time.Since(c.offered[key]) < missingFor {
			out = append(out, name)
		}
	}
	return out
}

// firstError is what people see as a target's error: what is wrong with it as a
// whole, or else with one of its sizes.
func firstError(problem string, sets []*store.ScaleSet) string {
	for _, v := range sets {
		problem = cmp.Or(problem, v.Error)
	}
	return problem
}

// report brings a target's error up to date.
func (c *Controller) report(ctx context.Context, targetID string) error {
	c.errorMu.Lock()
	defer c.errorMu.Unlock()
	sets, err := c.DB.ScaleSets(ctx)
	if err != nil {
		return err
	}
	sets = slices.DeleteFunc(sets, func(v *store.ScaleSet) bool { return v.TargetID != targetID })
	text := firstError(c.problems[targetID], sets)
	_, err = c.DB.UpdateTarget(ctx, targetID, func(t *store.Target) error {
		if t.Error == text {
			return nil
		}
		t.Error, t.ErrorAt = text, time.Time{}
		if text != "" {
			t.ErrorAt = time.Now().UTC()
		}
		return nil
	})
	return err
}

func (c *Controller) start(ctx context.Context, d duty, t store.Target) error {
	set, err := c.DB.ScaleSet(ctx, t.ID, d.label)
	if errors.Is(err, store.ErrNotFound) {
		set, err = &store.ScaleSet{ID: id.New("set"), TargetID: t.ID, Label: d.label}, nil
	}
	if err != nil {
		return err
	}
	client, err := d.source.client(&t, c.HTTP)
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	r := &running{stop: stop, done: make(chan struct{})}
	c.running[d] = r
	p := d.source.places[d.installation]
	w := &worker{
		c: c, duty: d, target: t, set: set, client: client, limit: &p.limit,
		orgRepo: p.targetType == "Organization" && isRepo(t.Name),
		log:     c.Log.With("target", t.Name, "label", d.label), lock: make(chan struct{}, 1), news: make(chan struct{}, 1),
	}
	go func() {
		defer close(r.done)
		w.run(ctx)
	}()
	return nil
}

func (c *Controller) hasWorker(target, label string) bool {
	for d := range c.running {
		if d.target == target && d.label == label {
			return true
		}
	}
	return false
}

// stop ends the workers that match and waits for them.
func (c *Controller) stop(match func(duty) bool) {
	var stopped []*running
	for d, r := range c.running {
		if match(d) {
			r.stop()
			stopped = append(stopped, r)
			delete(c.running, d)
		}
	}
	for _, r := range stopped {
		<-r.done
	}
}

// source is a GitHub App and what GitHub last said about it.
type source struct {
	app     App
	key     [32]byte // SHA-256 fingerprint telling whether the credentials have changed
	badKey  string   // why the key that is there now is of no use
	policy  config.Policy
	stored  *store.App // nil for an App from the configuration file
	rest    *rest      // nil when the App has no usable key
	connect chan struct{}

	known  bool             // whether GitHub has answered at all
	places map[int64]*place // by installation
	repos  map[string]checked
	next   time.Time // when to ask again
	since  time.Time // when GitHub last answered
	retry  backoff
	err    error

	db     *store.Store
	active map[string]*store.Target // snapshot of active GitHub repo targets for the current round

	clients map[string]*scaleset.Client // by installation and name
}

// place is one installation of an App.
type place struct {
	targetType string // Organization, User, Enterprise
	suspended  bool
	known      bool            // whether repositories() has succeeded at least once
	wanted     []found         // whom to serve there
	usable     map[string]bool // the repositories that could be served, if we asked
	err        error
	errSince   time.Time
	repoErrs   map[string]repoErr // per-repository workflow check failures, by full name
	limit      limit
}

type repoErr struct {
	id       int64
	targetID string // authoritative durable target bound to id, if any
	err      error
	since    time.Time
}

// An unavailable workflow list does not prevent disconnecting an App.
// A replacement repository with the same name is a different target.
func (p *place) canRemoveSets(t *store.Target) bool {
	re, failed := p.repoErrs[t.Name]
	return p.usable[t.Name] && (!failed || re.targetID == t.ID)
}

func (p *place) matchesRepoErr(t *store.Target) bool {
	re, ok := p.repoErrs[t.Name]
	return ok && re.targetID != "" && re.targetID == t.ID
}

// found is a target as GitHub reports it: an organization, or a repository of a
// user, because GitHub has no runners for users.
type found struct {
	id   int64 // stays the same when the name changes
	name string
}

// checked remembers whether a repository has workflows, as of a push.
type checked struct {
	pushed    time.Time
	workflows bool
}

func (s *source) removed() bool { return s.stored != nil && !s.stored.Removed.IsZero() }

func commandFingerprint(cmd []string) [32]byte {
	h := sha256.New()
	h.Write([]byte("cmd\x00"))
	for _, part := range cmd {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func keyFingerprint(key []byte) [32]byte {
	h := sha256.New()
	h.Write([]byte("pem\x00"))
	h.Write(key)
	var sum [32]byte
	h.Sum(sum[:0])
	return sum
}

func (s *source) sign(key []byte, err error) {
	defer clear(key)
	if err == nil {
		s.key = keyFingerprint(key)
		s.app.Signer, err = KeySigner(s.app.ClientID, key)
	}
	if err != nil {
		s.badKey = err.Error()
	}
}

// problem says why GitHub gives no list, if that is not just a moment's trouble.
func (s *source) problem(p *place, t *store.Target) string {
	orgRepo := p != nil && p.targetType == "Organization" && isRepo(t.Name)
	if s.err != nil {
		if s.known && time.Since(s.since) < failingFor {
			return ""
		}
		return explainFor(s.err, t, orgRepo)
	}
	if p == nil {
		return ""
	}
	if p.err != nil {
		if !p.errSince.IsZero() && time.Since(p.errSince) < failingFor {
			return ""
		}
		return explainFor(p.err, t, orgRepo)
	}
	if re, ok := p.repoErrs[t.Name]; ok && (re.targetID == "" || re.targetID == t.ID) {
		if time.Since(re.since) < failingFor {
			return ""
		}
		return explainFor(re.err, t, orgRepo)
	}
	return ""
}

// client returns the client for a target, which its workers share.
func (s *source) client(t *store.Target, h *http.Client) (*scaleset.Client, error) {
	key := fmt.Sprintf("%d/%s", t.InstallationID, t.Name)
	if s.clients == nil {
		s.clients = map[string]*scaleset.Client{}
	}
	if s.clients[key] == nil {
		retry := scaleset.DefaultRetryConfig()
		retry.OnRateLimit = scaleset.RateLimitRetries(scaleset.RateLimitRule{}, scaleset.RateLimitRule{}) // waiting is our business
		client, err := scaleset.NewClientWithJWTProvider(scaleset.ClientWithJWTProviderConfig{
			GitHubConfigURL: t.URL, InstallationID: t.InstallationID,
			SystemInfo: scaleset.SystemInfo{System: "runherd", Version: version.Version, CommitSHA: version.Commit(), Subsystem: "server"},
		}, s.app.Signer, scaleset.WithHTTPClient(h), scaleset.WithRetry(retry))
		if err != nil {
			return nil, err
		}
		s.clients[key] = client
	}
	return s.clients[key], nil
}

// ask finds out where the App is installed and whom to serve there. What GitHub
// does not answer stays as it was.
func (s *source) ask(ctx context.Context, repos map[int64]bool, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	s.next = time.Now().Add(discoverEvery*3/4 + rand.N(discoverEvery/2))
	list, err := s.rest.installations(ctx)
	s.err = err
	if err != nil {
		wait := s.retry.after(err)
		s.next = time.Now().Add(wait)
		log.Warn("GitHub does not say where an App is installed", "app", s.app.Name, "error", err, "retry_in", wait)
		return
	}
	places := map[int64]*place{}
	for _, in := range list {
		p := s.places[in.ID]
		if p == nil {
			p = &place{}
		}
		places[in.ID], p.targetType, p.suspended = p, in.TargetType, in.SuspendedAt != nil
		if p.suspended {
			p.known = false // recover the durable identities when it resumes
			p.wanted, p.repoErrs = nil, nil
			continue
		}
		login := cmp.Or(in.Account.Login, "enterprises/"+in.Account.Slug)
		single := in.TargetType == "User" || named(s.policy.Only, login+"/")
		if single || repos[in.ID] {
			if p.limit.left() > 0 {
				continue
			}
			if p.err = s.look(ctx, in.ID, p, single); p.err != nil {
				if p.known && p.errSince.IsZero() {
					p.errSince = time.Now()
				}
				p.limit.hit(p.err)
				wait := s.retry.after(p.err)
				s.next = time.Now().Add(min(wait, discoverEvery))
				log.Warn("GitHub does not list the repositories of an account", "app", s.app.Name, "account", login, "error", p.err)
			} else {
				p.errSince = time.Time{}
				if len(p.repoErrs) > 0 {
					var sample error
					for _, re := range p.repoErrs {
						sample = re.err
						break
					}
					log.Warn("GitHub did not list workflows for some repositories", "app", s.app.Name, "account", login, "failed", len(p.repoErrs), "error", sample)
				}
			}
		}
		if !single {
			p.wanted = nil
			p.repoErrs = nil
			if selected(s.policy, login) {
				p.wanted = []found{{in.Account.ID, login}}
			}
		}
	}
	s.places, s.known, s.since = places, true, time.Now()
}

// look lists the repositories of an installation, and picks those to serve when
// they are served one by one. A failure on one repository's workflow check
// preserves that repository's prior state without discarding healthy siblings.
// A rate-limit response cancels remaining workflow checks immediately.
func (s *source) look(ctx context.Context, installation int64, p *place, single bool) error {
	repos, err := s.rest.repositories(ctx, installation)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	prevWanted := map[int64]bool{}
	for _, f := range p.wanted {
		prevWanted[f.id] = true
	}
	prevErrSince := map[int64]time.Time{}
	prevTargetID := map[int64]string{}
	for _, re := range p.repoErrs {
		prevErrSince[re.id] = re.since
		if re.targetID != "" {
			prevTargetID[re.id] = re.targetID
		}
	}
	// During disconnect arrange no longer resolves wanted repositories.
	// Check their recorded IDs before permitting any cleanup.
	if single && (!p.known || s.removed()) {
		bound, err := s.durableRepoTargets(ctx, installation, repos)
		if err != nil {
			return err
		}
		prevTargetID = bound
		for id := range bound {
			prevWanted[id] = true
		}
	}
	usable, wanted := map[string]bool{}, []found{}
	repoErrs := map[string]repoErr{}
	var (
		mu          sync.Mutex
		limitErr    error
		rateLimited bool
	)
	lookCtx, cancelLook := context.WithCancel(ctx)
	defer cancelLook()
	var g errgroup.Group
	g.SetLimit(connecting)
	keepIfPrev := func(r repository) {
		if prevWanted[r.ID] {
			mu.Lock()
			wanted = append(wanted, found{r.ID, r.FullName})
			mu.Unlock()
		}
	}
	for _, r := range repos {
		if r.Archived || r.Disabled {
			continue
		}
		usable[r.FullName] = true
		if !single || !selected(s.policy, r.FullName) {
			continue
		}
		if p.limit.left() > 0 || lookCtx.Err() != nil {
			mu.Lock()
			rateLimited = true
			mu.Unlock()
			keepIfPrev(r)
			continue
		}
		g.Go(func() error {
			if p.limit.left() > 0 || lookCtx.Err() != nil {
				mu.Lock()
				rateLimited = true
				mu.Unlock()
				keepIfPrev(r)
				return nil
			}
			yes, err := s.hasWorkflows(lookCtx, installation, r, &mu)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				keepIfPrev(r)
				if patience(err) > 0 {
					p.limit.hit(err)
					mu.Lock()
					rateLimited = true
					if limitErr == nil {
						limitErr = err
					}
					mu.Unlock()
					cancelLook()
					return nil
				}
				if errors.Is(err, context.Canceled) && lookCtx.Err() != nil {
					return nil
				}
				since := prevErrSince[r.ID]
				if since.IsZero() {
					since = time.Now()
				}
				mu.Lock()
				repoErrs[r.FullName] = repoErr{id: r.ID, targetID: prevTargetID[r.ID], err: err, since: since}
				mu.Unlock()
				return nil
			}
			if !yes {
				return nil
			}
			mu.Lock()
			wanted = append(wanted, found{r.ID, r.FullName})
			mu.Unlock()
			return nil
		})
	}
	_ = g.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	p.known = true
	p.usable = usable
	p.repoErrs = repoErrs
	if single {
		p.wanted = wanted
	}
	if limitErr == nil && rateLimited {
		limitErr = &Error{Status: http.StatusTooManyRequests, Message: "GitHub rate limit active", RetryAfter: max(p.limit.left(), time.Second)}
	}
	return limitErr
}

// durableRepoTargets returns the authoritative durable target IDs for active
// repository targets already bound to this App and installation.
func (s *source) durableRepoTargets(ctx context.Context, installation int64, repos []repository) (map[int64]string, error) {
	if s.db == nil || len(s.active) == 0 || len(repos) == 0 {
		return nil, nil
	}
	type candidate struct {
		id  int64
		key string
	}
	var cands []candidate
	var keys []string
	for _, r := range repos {
		if r.Archived || r.Disabled || !selected(s.policy, r.FullName) {
			continue
		}
		k := targetKey(s.app.URL, true, r.ID)
		cands = append(cands, candidate{id: r.ID, key: k})
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil, nil
	}
	bound := map[int64]string{}
	const chunkSize = 500
	for i := 0; i < len(keys); i += chunkSize {
		end := min(i+chunkSize, len(keys))
		vals, err := s.db.GetValues(ctx, keys[i:end]...)
		if err != nil {
			return nil, err
		}
		for _, cand := range cands[i:end] {
			raw, ok := vals[cand.key]
			if !ok {
				continue
			}
			t := s.active[string(raw)]
			if t != nil && t.Kind == "github" && !t.Gone && t.App == s.app.Name && t.InstallationID == installation {
				bound[cand.id] = t.ID
			}
		}
	}
	return bound, nil
}

// hasWorkflows keeps repositories without any CI from costing a connection per
// label. It asks again after each push.
func (s *source) hasWorkflows(ctx context.Context, installation int64, r repository, mu *sync.Mutex) (bool, error) {
	mu.Lock()
	known, ok := s.repos[r.FullName]
	mu.Unlock()
	if ok && known.pushed.Equal(r.PushedAt) {
		return known.workflows, nil
	}
	n, err := s.rest.workflows(ctx, installation, r.FullName)
	if e, ok := errors.AsType[*Error](err); ok && e.RetryAfter == 0 && e.Status/100 == 4 && e.Status != http.StatusUnauthorized {
		return true, nil // the App may not look, so assume there are some
	}
	if err != nil {
		return false, err
	}
	// GitHub notices a new workflow a moment after the push.
	if n > 0 || time.Since(r.PushedAt) > 10*time.Minute {
		mu.Lock()
		s.repos[r.FullName] = checked{pushed: r.PushedAt, workflows: n > 0}
		mu.Unlock()
	}
	return n > 0, nil
}

// named reports whether an entry of the list starts with prefix.
func named(list []string, prefix string) bool {
	return slices.ContainsFunc(list, func(s string) bool { return len(s) > len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) })
}

// selected applies only and except. An account in either list stands for all of
// its repositories.
func selected(p config.Policy, name string) bool {
	owner, _, _ := strings.Cut(name, "/")
	in := func(list []string) bool {
		return slices.ContainsFunc(list, func(s string) bool { return strings.EqualFold(s, name) || strings.EqualFold(s, owner) })
	}
	return (len(p.Only) == 0 || in(p.Only)) && !in(p.Except)
}
