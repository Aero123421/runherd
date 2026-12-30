package store

import (
	"context"
	"time"

	"runherd/internal/api"
)

// Agent is an enrolled machine.
type Agent struct {
	ID          string
	Name        string
	Labels      map[string]string
	Facts       api.Facts
	State       api.AgentState
	Drained     bool
	DrainReason string
	// CertSerial is the only certificate that is accepted from the agent, apart
	// from PrevSerial, which stays valid until the agent has used the new one.
	CertSerial string
	PrevSerial string
	CreatedAt  time.Time
	LastSeen   time.Time
}

// JoinToken lets machines enroll.
type JoinToken struct {
	ID        string
	Hash      string // of the secret
	Labels    map[string]string
	Uses      int // left
	CreatedBy string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// App is a GitHub App that was connected at run time instead of in the
// configuration file.
type App struct {
	ID        string
	Name      string
	URL       string
	ClientID  string
	AppID     int64
	Slug      string
	KeySealed []byte
	CreatedBy string
	CreatedAt time.Time
}

// Target is an account or repository that sends jobs.
type Target struct {
	ID             string
	Kind           string // github, gitlab
	App            string // name of the GitHub App
	Name           string // my-org or me/site
	URL            string // unique
	InstallationID int64
	Paused         bool
	Gone           bool // the App is no longer installed there
	Error          string
	ErrorAt        time.Time
	CreatedAt      time.Time
}

// ScaleSet is GitHub's name for "all runners with this label".
type ScaleSet struct {
	ID        string
	TargetID  string
	Label     string
	RemoteID  int
	Group     string
	Assigned  int // jobs GitHub counts as ours, running ones included
	Available int // jobs GitHub still offers
	SeenAt    time.Time
	Error     string
	ErrorAt   time.Time
}

// Job is one CI job.
type Job struct {
	ID         string
	ScaleSetID string
	TargetID   string
	RequestID  int64
	Label      string
	Repo       string // owner/name
	Name       string
	Workflow   string // workflow file and ref
	Event      string
	RunID      int64
	State      api.JobState
	Result     string
	InstanceID string
	QueuedAt   time.Time
	AssignedAt time.Time
	StartedAt  time.Time
	FinishedAt time.Time
}

// Instance is one VM.
type Instance struct {
	ID         string
	Purpose    api.Purpose
	Size       string
	Platform   api.Platform
	Resources  api.Resources
	Image      string
	Machines   map[string]string // labels the machine must have
	TargetID   string            // empty while warm
	ScaleSetID string
	Group      string // GitLab fleet
	AgentID    string
	State      api.InstanceState
	Reason     string
	// Failed is set when the VM broke before any job started in it.
	Failed bool
	// Runner is the name at GitHub, set before the runner is registered there so
	// that a crash in between cannot hide it. RunnerID follows.
	Runner   string
	RunnerID int64
	// RunnerDone is set once GitHub has nothing left of the runner: its job is
	// finished, or it was removed.
	RunnerDone bool
	// Assignment is sealed; it is dropped once the agent has it.
	Assignment []byte
	JobID      string
	Report     *api.JobReport
	Result     *api.RunResult
	SSHReady   bool

	CreatedAt  time.Time
	PlacedAt   time.Time
	BootBefore time.Time
	ReadyAt    time.Time
	AssignedAt time.Time
	StartedAt  time.Time
	FinishedAt time.Time
	GoneAt     time.Time
}

// Leftover reports whether the VM has ended while GitHub may still know its
// runner.
func (i *Instance) Leftover() bool {
	return i.Runner != "" && !i.RunnerDone && (i.State == api.InstanceEnding || i.State == api.InstanceGone)
}

// HadJob reports whether a job started in the VM.
func (i *Instance) HadJob() bool { return !i.StartedAt.IsZero() || i.Report != nil || i.JobID != "" }

// Token is an API token.
type Token struct {
	api.Token
	Hash string
}

// Session is a signed-in browser. Its ID is the hash of the cookie.
type Session struct {
	ID        string
	User      string
	Name      string
	Role      api.Role
	Targets   []string
	CSRF      string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// Image is one build of an image.
type Image struct {
	ID        string
	Name      string
	Platform  api.Platform
	Digest    string
	Size      int64
	Manifest  string
	Signature string
	Active    bool // new VMs use it
	BuiltOn   string
	CreatedAt time.Time
}

var (
	agents     = table[Agent]{"agents", func(v *Agent) string { return v.ID }, []string{"name"}, func(v *Agent) []any { return []any{v.Name} }}
	joinTokens = table[JoinToken]{"join_tokens", func(v *JoinToken) string { return v.ID }, []string{"expires_at"}, func(v *JoinToken) []any { return []any{ms(v.ExpiresAt)} }}
	apps       = table[App]{"apps", func(v *App) string { return v.ID }, []string{"name"}, func(v *App) []any { return []any{v.Name} }}
	targets    = table[Target]{"targets", func(v *Target) string { return v.ID }, []string{"url"}, func(v *Target) []any { return []any{v.URL} }}
	scaleSets  = table[ScaleSet]{"scale_sets", func(v *ScaleSet) string { return v.ID }, []string{"target_id", "label"}, func(v *ScaleSet) []any { return []any{v.TargetID, v.Label} }}
	jobs       = table[Job]{"jobs", func(v *Job) string { return v.ID },
		[]string{"scale_set_id", "request_id", "state", "repo", "instance_id", "queued_at", "finished_at"},
		func(v *Job) []any {
			return []any{v.ScaleSetID, v.RequestID, string(v.State), v.Repo, v.InstanceID, ms(v.QueuedAt), ms(v.FinishedAt)}
		}}
	instances = table[Instance]{"instances", func(v *Instance) string { return v.ID },
		[]string{"state", "agent_id", "scale_set_id", "runner", "leftover", "created_at"},
		func(v *Instance) []any {
			leftover := 0
			if v.Leftover() {
				leftover = 1
			}
			return []any{string(v.State), v.AgentID, v.ScaleSetID, v.Runner, leftover, ms(v.CreatedAt)}
		}}
	tokens   = table[Token]{"tokens", func(v *Token) string { return v.ID }, []string{"hash"}, func(v *Token) []any { return []any{v.Hash} }}
	sessions = table[Session]{"sessions", func(v *Session) string { return v.ID }, []string{"expires_at"}, func(v *Session) []any { return []any{ms(v.ExpiresAt)} }}
	images   = table[Image]{"images", func(v *Image) string { return v.ID }, []string{"name", "created_at"}, func(v *Image) []any { return []any{v.Name, ms(v.CreatedAt)} }}
)

// Get returns a value from the small key-value area: keys, settings, markers.
func (s *Store) Get(ctx context.Context, key string) ([]byte, error) {
	var v []byte
	err := s.db.QueryRowContext(ctx, s.sql("SELECT value FROM kv WHERE id = ?"), key).Scan(&v)
	return v, s.wrap(err)
}

// Set stores a value. A nil value deletes it.
func (s *Store) Set(ctx context.Context, key string, value []byte) error {
	if value == nil {
		_, err := s.db.ExecContext(ctx, s.sql("DELETE FROM kv WHERE id = ?"), key)
		return err
	}
	_, err := s.db.ExecContext(ctx, s.sql("INSERT INTO kv (id, value) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET value = excluded.value"), key, value)
	return err
}

// Agents.

func (s *Store) Agents(ctx context.Context) ([]*Agent, error) {
	return agents.list(ctx, s, s.db, "ORDER BY name")
}
func (s *Store) Agent(ctx context.Context, id string) (*Agent, error) {
	return agents.get(ctx, s, s.db, "id = ?", id)
}
func (s *Store) PutAgent(ctx context.Context, a *Agent) error { return agents.put(ctx, s, s.db, a) }
func (s *Store) UpdateAgent(ctx context.Context, id string, fn func(*Agent) error) (*Agent, error) {
	return agents.update(ctx, s, id, fn)
}

// DeleteAgent forgets a machine and where it kept cached data.
func (s *Store) DeleteAgent(ctx context.Context, id string) error {
	return s.tx(ctx, func(q querier) error {
		if _, err := q.ExecContext(ctx, s.sql("DELETE FROM cache_blobs WHERE agent_id = ?"), id); err != nil {
			return err
		}
		n, err := agents.delete(ctx, s, q, "id = ?", id)
		if err == nil && n == 0 {
			return ErrNotFound
		}
		return err
	})
}

// Join tokens.

func (s *Store) PutJoinToken(ctx context.Context, t *JoinToken) error {
	return joinTokens.put(ctx, s, s.db, t)
}

// UseJoinToken takes one use of a token. check compares the secret.
func (s *Store) UseJoinToken(ctx context.Context, id string, check func(*JoinToken) error) (*JoinToken, error) {
	t, err := joinTokens.update(ctx, s, id, func(t *JoinToken) error {
		if t.Uses < 1 || !s.now().Before(t.ExpiresAt) {
			return ErrNotFound
		}
		if err := check(t); err != nil {
			return err
		}
		t.Uses--
		return nil
	})
	return t, err
}

// GitHub Apps.

func (s *Store) Apps(ctx context.Context) ([]*App, error) {
	return apps.list(ctx, s, s.db, "ORDER BY name")
}
func (s *Store) PutApp(ctx context.Context, a *App) error { return apps.put(ctx, s, s.db, a) }
func (s *Store) DeleteApp(ctx context.Context, id string) error {
	n, err := apps.delete(ctx, s, s.db, "id = ?", id)
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

// Targets and scale sets.

func (s *Store) Targets(ctx context.Context) ([]*Target, error) {
	return targets.list(ctx, s, s.db, "ORDER BY url")
}
func (s *Store) Target(ctx context.Context, id string) (*Target, error) {
	return targets.get(ctx, s, s.db, "id = ?", id)
}
func (s *Store) TargetByURL(ctx context.Context, url string) (*Target, error) {
	return targets.get(ctx, s, s.db, "url = ?", url)
}
func (s *Store) PutTarget(ctx context.Context, t *Target) error { return targets.put(ctx, s, s.db, t) }
func (s *Store) UpdateTarget(ctx context.Context, id string, fn func(*Target) error) (*Target, error) {
	return targets.update(ctx, s, id, fn)
}
func (s *Store) ScaleSets(ctx context.Context) ([]*ScaleSet, error) {
	return scaleSets.list(ctx, s, s.db, "ORDER BY target_id, label")
}
func (s *Store) ScaleSet(ctx context.Context, targetID, label string) (*ScaleSet, error) {
	return scaleSets.get(ctx, s, s.db, "target_id = ? AND label = ?", targetID, label)
}
func (s *Store) PutScaleSet(ctx context.Context, v *ScaleSet) error {
	return scaleSets.put(ctx, s, s.db, v)
}
func (s *Store) DeleteScaleSet(ctx context.Context, id string) error {
	_, err := scaleSets.delete(ctx, s, s.db, "id = ?", id)
	return err
}

// Jobs.

// JobFilter narrows Jobs. Zero fields do not filter.
type JobFilter struct {
	States     []api.JobState
	ScaleSetID string
	Repo       string
	Limit      int  // default 100
	Oldest     bool // oldest first instead of newest first
}

func (s *Store) Jobs(ctx context.Context, f JobFilter) ([]*Job, error) {
	where, args := "WHERE 1 = 1", []any{}
	if len(f.States) > 0 {
		where += " AND state IN (" + marks(len(f.States)) + ")"
		for _, st := range f.States {
			args = append(args, string(st))
		}
	}
	if f.ScaleSetID != "" {
		where, args = where+" AND scale_set_id = ?", append(args, f.ScaleSetID)
	}
	if f.Repo != "" {
		where, args = where+" AND repo = ?", append(args, f.Repo)
	}
	if f.Limit <= 0 {
		f.Limit = 100
	}
	order := " ORDER BY queued_at DESC, request_id DESC LIMIT ?"
	if f.Oldest {
		order = " ORDER BY queued_at, request_id LIMIT ?"
	}
	return jobs.list(ctx, s, s.db, where+order, append(args, f.Limit)...)
}

func (s *Store) Job(ctx context.Context, id string) (*Job, error) {
	return jobs.get(ctx, s, s.db, "id = ?", id)
}
func (s *Store) JobByRequest(ctx context.Context, scaleSetID string, requestID int64) (*Job, error) {
	return jobs.get(ctx, s, s.db, "scale_set_id = ? AND request_id = ?", scaleSetID, requestID)
}
func (s *Store) JobByInstance(ctx context.Context, instanceID string) (*Job, error) {
	return jobs.get(ctx, s, s.db, "instance_id = ?", instanceID)
}
func (s *Store) PutJob(ctx context.Context, j *Job) error { return jobs.put(ctx, s, s.db, j) }

// CountJobs counts jobs that are not completed, by scale set and state.
func (s *Store) CountJobs(ctx context.Context) (map[string]map[api.JobState]int, error) {
	rows, err := s.db.QueryContext(ctx, s.sql("SELECT scale_set_id, state, COUNT(*) FROM jobs WHERE state <> ? GROUP BY scale_set_id, state"), string(api.JobCompleted))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[api.JobState]int{}
	for rows.Next() {
		var set, state string
		var n int
		if err := rows.Scan(&set, &state, &n); err != nil {
			return nil, err
		}
		if out[set] == nil {
			out[set] = map[api.JobState]int{}
		}
		out[set][api.JobState(state)] = n
	}
	return out, rows.Err()
}

// Instances.

// LiveInstances returns every instance that is not gone, oldest first.
func (s *Store) LiveInstances(ctx context.Context) ([]*Instance, error) {
	return instances.list(ctx, s, s.db, "WHERE state <> ? ORDER BY created_at, id", string(api.InstanceGone))
}
func (s *Store) Instance(ctx context.Context, id string) (*Instance, error) {
	return instances.get(ctx, s, s.db, "id = ?", id)
}
func (s *Store) PutInstance(ctx context.Context, i *Instance) error {
	return instances.put(ctx, s, s.db, i)
}
func (s *Store) UpdateInstance(ctx context.Context, id string, fn func(*Instance) error) (*Instance, error) {
	return instances.update(ctx, s, id, fn)
}

// InstanceByRunner finds the VM behind a runner's name.
func (s *Store) InstanceByRunner(ctx context.Context, runner string) (*Instance, error) {
	return instances.get(ctx, s, s.db, "runner = ?", runner)
}

// Leftovers returns ended VMs whose runners GitHub may still know.
func (s *Store) Leftovers(ctx context.Context, scaleSetID string) ([]*Instance, error) {
	return instances.list(ctx, s, s.db, "WHERE leftover = 1 AND scale_set_id = ? ORDER BY created_at, id", scaleSetID)
}

// Prune drops finished jobs and instances older than before.
func (s *Store) Prune(ctx context.Context, before time.Time) error {
	return s.tx(ctx, func(q querier) error {
		if _, err := jobs.delete(ctx, s, q, "state = ? AND finished_at < ?", string(api.JobCompleted), ms(before)); err != nil {
			return err
		}
		if _, err := instances.delete(ctx, s, q, "state = ? AND created_at < ?", string(api.InstanceGone), ms(before)); err != nil {
			return err
		}
		now := ms(s.now())
		if _, err := joinTokens.delete(ctx, s, q, "expires_at < ?", now); err != nil {
			return err
		}
		_, err := sessions.delete(ctx, s, q, "expires_at < ?", now)
		return err
	})
}

// API tokens and sessions.

func (s *Store) Tokens(ctx context.Context) ([]*Token, error) {
	return tokens.list(ctx, s, s.db, "ORDER BY id")
}
func (s *Store) TokenByHash(ctx context.Context, hash string) (*Token, error) {
	return tokens.get(ctx, s, s.db, "hash = ?", hash)
}
func (s *Store) PutToken(ctx context.Context, t *Token) error { return tokens.put(ctx, s, s.db, t) }
func (s *Store) DeleteToken(ctx context.Context, id string) error {
	n, err := tokens.delete(ctx, s, s.db, "id = ?", id)
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}
func (s *Store) Session(ctx context.Context, id string) (*Session, error) {
	v, err := sessions.get(ctx, s, s.db, "id = ?", id)
	if err == nil && !s.now().Before(v.ExpiresAt) {
		return nil, ErrNotFound
	}
	return v, err
}
func (s *Store) PutSession(ctx context.Context, v *Session) error {
	return sessions.put(ctx, s, s.db, v)
}
func (s *Store) DeleteSession(ctx context.Context, id string) error {
	_, err := sessions.delete(ctx, s, s.db, "id = ?", id)
	return err
}

// Images.

func (s *Store) Images(ctx context.Context) ([]*Image, error) {
	return images.list(ctx, s, s.db, "ORDER BY name, created_at DESC")
}
func (s *Store) PutImage(ctx context.Context, i *Image) error { return images.put(ctx, s, s.db, i) }
func (s *Store) DeleteImage(ctx context.Context, id string) error {
	n, err := images.delete(ctx, s, s.db, "id = ?", id)
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

// ActivateImage makes one build the one that new VMs of its name use.
func (s *Store) ActivateImage(ctx context.Context, id string) (*Image, error) {
	var out *Image
	err := s.tx(ctx, func(q querier) error {
		chosen, err := images.get(ctx, s, q, "id = ?", id)
		if err != nil {
			return err
		}
		all, err := images.list(ctx, s, q, "WHERE name = ?", chosen.Name)
		if err != nil {
			return err
		}
		for _, i := range all {
			if want := i.ID == id; i.Active != want {
				i.Active = want
				if err := images.put(ctx, s, q, i); err != nil {
					return err
				}
			}
			if i.ID == id {
				out = i
			}
		}
		return nil
	})
	return out, err
}
