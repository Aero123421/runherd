package github

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/actions/scaleset"

	"runherd/internal/api"
	"runherd/internal/config"
	"runherd/internal/fleet"
	"runherd/internal/id"
	"runherd/internal/secrets"
	"runherd/internal/store"
	"runherd/internal/version"
)

const (
	discoverEvery = time.Minute
	upkeepEvery   = 10 * time.Second
	keyOwner      = "github.owner"
	// connecting bounds how many workers set themselves up at the same time, so
	// that a start with hundreds of repositories does not run into GitHub's rate
	// limits.
	connecting = 8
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

	kick    chan struct{}
	connect chan struct{}
	once    sync.Once
	mu      sync.Mutex
	running map[string]*running // by target, installation and label
	roomMu  sync.Mutex
	owner   string

	// used by discover only
	rests   map[string]*rest            // by App
	clients map[string]*scaleset.Client // by target and installation
	repos   map[string]checked          // by name
}

// checked remembers whether a repository has workflows, as of a push.
type checked struct {
	pushed    time.Time
	workflows bool
}

type running struct {
	stop context.CancelFunc
	done chan struct{}
}

func (c *Controller) init() {
	c.once.Do(func() {
		c.kick = make(chan struct{}, 1)
		c.connect = make(chan struct{}, connecting)
		c.running = map[string]*running{}
		c.rests = map[string]*rest{}
		c.clients = map[string]*scaleset.Client{}
		c.repos = map[string]checked{}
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
	defer c.stopAll()
	for {
		changed, offered := c.Fleet.Changed(fleet.Machines), c.offered(nil)
		if err := c.discover(ctx); err != nil && ctx.Err() == nil {
			c.Log.Error("looking for repositories failed", "error", err)
		}
		for next := time.After(discoverEvery); next != nil; {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-next:
				next = nil
			case <-c.kick:
				next = nil
			case <-changed:
				// Ask GitHub again only when the machines bring something new.
				changed = c.Fleet.Changed(fleet.Machines)
				if !slices.Equal(c.offered(nil), offered) {
					next = nil
				}
			}
		}
	}
}

// offered lists the sizes that some machine with the labels could run.
func (c *Controller) offered(machines map[string]string) []string {
	var out []string
	for name := range c.Sizes {
		if c.Fleet.Offered(name, machines) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func (c *Controller) stopAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.running {
		r.stop()
	}
	for _, r := range c.running {
		<-r.done
	}
	clear(c.running)
}

// apps merges the Apps from the configuration file with those that were
// connected at run time. An entry in the file that has the name of a connected
// App and no client ID sets that App's policy.
func (c *Controller) apps(ctx context.Context) ([]*account, error) {
	var out []*account
	policies := map[string]config.Policy{}
	for _, g := range c.Apps {
		if g.ClientID == "" {
			policies[g.Name] = g.Policy
			continue
		}
		a := &account{app: App{Name: g.Name, URL: g.URL, ClientID: g.ClientID}, policy: g.Policy}
		if len(g.SignCommand) > 0 {
			a.app.Signer = CommandSigner(g.ClientID, g.SignCommand)
		} else {
			key, err := os.ReadFile(g.PrivateKeyFile)
			if err == nil {
				a.app.Signer, err = KeySigner(g.ClientID, key)
			}
			if err != nil {
				return nil, fmt.Errorf("GitHub App %s: %w", g.Name, err)
			}
		}
		out = append(out, a)
	}
	stored, err := c.DB.Apps(ctx)
	if err != nil {
		return nil, err
	}
	for _, s := range stored {
		key, err := c.Box.Open("app/"+s.ID, s.KeySealed)
		if err != nil {
			return nil, err
		}
		signer, err := KeySigner(s.ClientID, key)
		if err != nil {
			return nil, fmt.Errorf("GitHub App %s: %w", s.Name, err)
		}
		policy, ok := policies[s.Name]
		if !ok {
			policy = config.Policy{RunnerGroup: "default"}
		}
		out = append(out, &account{app: App{Name: s.Name, URL: s.URL, ClientID: s.ClientID, Signer: signer}, policy: policy})
	}
	return out, nil
}

// account is an App with its policy.
type account struct {
	app    App
	policy config.Policy
}

// found is a target as GitHub reports it.
type found struct {
	name         string
	installation int64
}

// discover updates the list of targets and the workers.
func (c *Controller) discover(ctx context.Context) error {
	apps, err := c.apps(ctx)
	if err != nil {
		return err
	}
	var errs []error
	want := map[string]bool{}
	complete := map[string]bool{} // Apps whose list is known to be complete
	for _, a := range apps {
		targets, err := c.targets(ctx, a)
		if err != nil {
			errs = append(errs, fmt.Errorf("GitHub App %s: %w", a.app.Name, err))
			continue
		}
		complete[a.app.Name] = true
		for _, f := range targets {
			t, err := c.upsert(ctx, a, f)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			base := fmt.Sprintf("%s/%d/", t.ID, t.InstallationID)
			if c.clients[base] == nil {
				if c.clients[base], err = c.client(a, t); err != nil {
					errs = append(errs, err)
					continue
				}
			}
			for _, label := range c.labels(a) {
				want[base+label] = true
				c.start(ctx, base+label, a, *t, label, c.clients[base])
			}
		}
	}
	return errors.Join(append(errs, c.retire(ctx, want, complete, apps))...)
}

// retire stops workers nobody wants any more, unless GitHub could not be asked.
func (c *Controller) retire(ctx context.Context, want, complete map[string]bool, apps []*account) error {
	targets, err := c.DB.Targets(ctx)
	if err != nil {
		return err
	}
	exists := map[string]bool{}
	for _, a := range apps {
		exists[a.app.Name] = true
	}
	for _, t := range targets {
		if t.Kind != "github" || (exists[t.App] && !complete[t.App]) {
			continue
		}
		wanted := false
		for key := range want {
			wanted = wanted || strings.HasPrefix(key, t.ID+"/")
		}
		c.mu.Lock()
		var stopped []*running
		for key, r := range c.running {
			if strings.HasPrefix(key, t.ID+"/") && !want[key] {
				r.stop()
				stopped = append(stopped, r)
				delete(c.running, key)
			}
		}
		c.mu.Unlock()
		for _, r := range stopped {
			<-r.done
		}
		if t.Gone == wanted {
			if _, err := c.DB.UpdateTarget(ctx, t.ID, func(t *store.Target) error { t.Gone = !wanted; return nil }); err != nil {
				return err
			}
		}
	}
	return nil
}

// targets asks GitHub where an App is installed. An organization is one target;
// for a user each repository is one, because GitHub has no runners for users.
func (c *Controller) targets(ctx context.Context, a *account) ([]found, error) {
	r := c.rests[a.app.Name]
	if r == nil || r.app.ClientID != a.app.ClientID {
		r = newREST(a.app, c.HTTP)
		c.rests[a.app.Name] = r
	}
	installations, err := r.installations(ctx)
	if err != nil {
		return nil, err
	}
	var out []found
	for _, in := range installations {
		if in.SuspendedAt != nil {
			continue
		}
		login := in.Account.Login
		if in.TargetType == "Enterprise" {
			if selected(a.policy, "enterprises/"+in.Account.Slug) {
				out = append(out, found{name: "enterprises/" + in.Account.Slug, installation: in.ID})
			}
			continue
		}
		if in.TargetType == "Organization" && !named(a.policy.Only, login+"/") {
			if selected(a.policy, login) {
				out = append(out, found{name: login, installation: in.ID})
			}
			continue
		}
		repos, err := r.repositories(ctx, in.ID)
		if err != nil {
			return nil, err
		}
		for _, repo := range repos {
			if !repo.Archived && !repo.Disabled && selected(a.policy, repo.FullName) && c.hasWorkflows(ctx, r, in.ID, repo) {
				out = append(out, found{name: repo.FullName, installation: in.ID})
			}
		}
	}
	return out, nil
}

// hasWorkflows keeps repositories without any CI from costing a connection per
// label. It asks again after each push.
func (c *Controller) hasWorkflows(ctx context.Context, r *rest, installation int64, repo repository) bool {
	known, ok := c.repos[repo.FullName]
	if ok && known.pushed.Equal(repo.PushedAt) {
		return known.workflows
	}
	n, err := r.workflows(ctx, installation, repo.FullName)
	if err != nil {
		c.Log.Debug("cannot tell whether a repository has workflows, assuming so", "repository", repo.FullName, "error", err)
		return true
	}
	c.repos[repo.FullName] = checked{pushed: repo.PushedAt, workflows: n > 0}
	return n > 0
}

func (c *Controller) client(a *account, t *store.Target) (*scaleset.Client, error) {
	return scaleset.NewClientWithJWTProvider(scaleset.ClientWithJWTProviderConfig{
		GitHubConfigURL: t.URL, InstallationID: t.InstallationID,
		SystemInfo: scaleset.SystemInfo{System: "runherd", Version: version.Version, CommitSHA: version.Commit(), Subsystem: "server"},
	}, a.app.Signer, scaleset.WithHTTPClient(c.HTTP), scaleset.WithRetry(scaleset.DefaultRetryConfig()))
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

func (c *Controller) upsert(ctx context.Context, a *account, f found) (*store.Target, error) {
	address := a.app.URL + "/" + f.name
	t, err := c.DB.TargetByURL(ctx, address)
	if errors.Is(err, store.ErrNotFound) {
		t = &store.Target{ID: id.New("tgt"), Kind: "github", URL: address, CreatedAt: time.Now().UTC()}
		err = nil
	}
	if err != nil {
		return nil, err
	}
	if t.App == a.app.Name && t.Name == f.name && t.InstallationID == f.installation && !t.Gone {
		return t, nil
	}
	t.App, t.Name, t.InstallationID, t.Gone = a.app.Name, f.name, f.installation, false
	return t, c.DB.PutTarget(ctx, t)
}

// labels returns the sizes to offer: those in the policy, or all that a machine
// could run.
func (c *Controller) labels(a *account) []string {
	if len(a.policy.Labels) > 0 {
		return a.policy.Labels
	}
	return c.offered(a.policy.Machines)
}

// room enforces max_jobs of an App over all of its workers.
func (c *Controller) room(a *account) func(int) (int, func()) {
	if a.policy.MaxJobs == 0 {
		return nil
	}
	return func(want int) (int, func()) {
		c.roomMu.Lock()
		targets, err := c.DB.Targets(context.Background())
		if err != nil {
			return 0, c.roomMu.Unlock
		}
		mine := map[string]bool{}
		for _, t := range targets {
			mine[t.ID] = t.App == a.app.Name && t.Kind == "github"
		}
		used := len(c.Fleet.Instances(func(i *store.Instance) bool { return mine[i.TargetID] && i.State != api.InstanceEnding }))
		return max(min(want, a.policy.MaxJobs-used), 0), c.roomMu.Unlock
	}
}

func (c *Controller) start(ctx context.Context, key string, a *account, t store.Target, label string, client *scaleset.Client) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running[key] != nil {
		return
	}
	ctx, stop := context.WithCancel(ctx)
	r := &running{stop: stop, done: make(chan struct{})}
	c.running[key] = r
	log := c.Log.With("target", t.Name, "label", label)
	go func() {
		defer close(r.done)
		c.serve(ctx, a, t, label, client, log)
	}()
}

// serve keeps one scale set going, whatever happens.
func (c *Controller) serve(ctx context.Context, a *account, t store.Target, label string, client *scaleset.Client, log *slog.Logger) {
	const slowest = time.Minute
	pause := time.Second
	for ctx.Err() == nil {
		began := time.Now()
		err := c.serveOnce(ctx, a, t, label, client, log)
		if ctx.Err() != nil {
			return
		}
		if time.Since(began) > slowest {
			pause = time.Second
		}
		wait := pause
		var limit *scaleset.RateLimitError
		switch {
		case errors.Is(err, errReopen):
			log.Info("reopening the session", "reason", err)
			wait = time.Second
		case errors.Is(err, scaleset.ConflictError):
			// Our own session from before a crash, or another server.
			wait = 15 * time.Second
			err = errors.New("another server listens for these jobs, or this one did until a moment ago")
		case errors.As(err, &limit) && limit.RetryAfter > 0:
			wait = limit.RetryAfter
		}
		if err != nil && !errors.Is(err, errReopen) {
			log.Warn("connection to GitHub failed", "error", err, "retry_in", wait)
			c.note(t.ID, label, err)
		}
		pause = min(pause*2, slowest)
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// note stores the error for people to see.
func (c *Controller) note(targetID, label string, cause error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	now := time.Now().UTC()
	if set, err := c.DB.ScaleSet(ctx, targetID, label); err == nil {
		set.Error, set.ErrorAt = cause.Error(), now
		_ = c.DB.PutScaleSet(ctx, set)
		return
	}
	_, _ = c.DB.UpdateTarget(ctx, targetID, func(t *store.Target) error { t.Error, t.ErrorAt = cause.Error(), now; return nil })
}

func (c *Controller) serveOnce(ctx context.Context, a *account, t store.Target, label string, client *scaleset.Client, log *slog.Logger) error {
	select {
	case c.connect <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	connected := sync.OnceFunc(func() { <-c.connect })
	defer connected()
	set, err := c.ensure(ctx, client, a, t, label)
	if err != nil {
		return err
	}
	w := &worker{
		db: c.DB, fleet: c.Fleet, log: log, now: time.Now, target: t, label: label, remote: client, set: set,
		policy: Policy{
			AllowForks: a.policy.AllowForks, Machines: a.policy.Machines, MaxDuration: c.Jobs.MaxDuration.D(),
			ServerURL: a.app.URL, Room: c.room(a),
		},
	}

	// VMs need attention even while no session can be opened.
	ctx, cancel := context.WithCancel(ctx)
	upkeep := make(chan struct{})
	go func() {
		defer close(upkeep)
		c.upkeep(ctx, w, log)
	}()
	defer func() { cancel(); <-upkeep }()

	session, err := client.MessageSessionClient(ctx, set.RemoteID, c.owner)
	if err != nil {
		return err
	}
	connected()
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := session.Close(ctx); err != nil {
			log.Warn("could not close the session, GitHub will after a while", "error", err)
		}
	}()
	if t.Error != "" {
		_, _ = c.DB.UpdateTarget(ctx, t.ID, func(t *store.Target) error { t.Error, t.ErrorAt = "", time.Time{}; return nil })
	}
	log.Info("listening for jobs")
	return w.listen(ctx, session)
}

func (c *Controller) upkeep(ctx context.Context, w *worker, log *slog.Logger) {
	for t := time.NewTicker(upkeepEvery); ; {
		changed := c.Fleet.Changed(w.set.ID)
		if target, err := c.DB.Target(ctx, w.target.ID); err == nil {
			w.mu.Lock()
			w.target = *target
			w.mu.Unlock()
		}
		if err := w.Reconcile(ctx); err != nil && ctx.Err() == nil {
			log.Warn("could not update VMs", "error", err)
		}
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-changed:
			// Many changes come in bursts.
			select {
			case <-ctx.Done():
			case <-time.After(50 * time.Millisecond):
			}
		case <-t.C:
		}
	}
}

// ensure makes the scale set at GitHub and its record here.
func (c *Controller) ensure(ctx context.Context, client *scaleset.Client, a *account, t store.Target, label string) (*store.ScaleSet, error) {
	group := 1 // the default group; repositories have no other
	if a.policy.RunnerGroup != "" && a.policy.RunnerGroup != scaleset.DefaultRunnerGroup && !strings.Contains(t.Name, "/") {
		g, err := client.GetRunnerGroupByName(ctx, a.policy.RunnerGroup)
		if err != nil {
			return nil, err
		}
		group = g.ID
	}
	want := &scaleset.RunnerScaleSet{
		Name: label, RunnerGroupID: group, Labels: []scaleset.Label{{Name: label}},
		// The image brings the runner. An update inside a VM that lives for one
		// job would only cost time.
		RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
	}
	remote, err := client.GetRunnerScaleSet(ctx, group, label)
	if err == nil && remote == nil {
		remote, err = client.CreateRunnerScaleSet(ctx, want)
	} else if err == nil && (!remote.RunnerSetting.DisableUpdate || len(remote.Labels) != 1 || remote.Labels[0].Name != label) {
		remote, err = client.UpdateRunnerScaleSet(ctx, remote.ID, want)
	}
	if err != nil {
		return nil, err
	}
	set, err := c.DB.ScaleSet(ctx, t.ID, label)
	if errors.Is(err, store.ErrNotFound) {
		set, err = &store.ScaleSet{ID: id.New("set"), TargetID: t.ID, Label: label}, nil
	}
	if err != nil {
		return nil, err
	}
	set.RemoteID, set.Group = remote.ID, a.policy.RunnerGroup
	return set, c.DB.PutScaleSet(ctx, set)
}
