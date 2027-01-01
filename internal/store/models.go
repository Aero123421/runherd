package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/Aero123421/runherd/internal/api"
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
	// Persist the generation on every agent restart and checkpoint its
	// sequence with LastSeen so a new leader can reject earlier reports.
	SyncGeneration uint64    `json:",omitempty"`
	SyncSession    string    `json:",omitempty"`
	SyncSeq        uint64    `json:",omitempty"`
	RestFailures   int       `json:",omitempty"`
	RestFailedAt   time.Time `json:",omitzero"`
	RestUntil      time.Time `json:",omitzero"`
	RestReason     string    `json:",omitempty"`
	CreatedAt      time.Time
	LastSeen       time.Time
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
	ID            string
	TargetID      string
	Label         string
	RemoteID      int
	Group         string
	LastMessageID int // last GitHub message fully persisted for this scale set
	Assigned      int // jobs GitHub counts as ours, running ones included
	Available     int // jobs GitHub still offers
	SeenAt        time.Time
	Error         string
	ErrorAt       time.Time
}

// Job is one CI job.
type Job struct {
	ID             string
	ScaleSetID     string
	TargetID       string
	RequestID      int64
	Label          string
	Repo           string // owner/name
	Name           string
	Workflow       string // workflow file and ref
	Event          string
	RunID          int64
	State          api.JobState
	Result         string
	InstanceID     string
	QueuedAt       time.Time
	AssignedAt     time.Time
	StartedAt      time.Time
	FinishedAt     time.Time
	StartLocal     bool      `json:",omitempty"` // current assignment or start time came from our clock
	AcquireMiss    bool      `json:",omitempty"` // a missing Acquire response ID is provisional
	LastFinishedAt time.Time // latest GitHub completion timestamp seen across attempts
	LastMsgID      int       `json:",omitempty"` // GitHub message ID last applied to this job
	LastMsgParts   uint8     `json:",omitempty"` // job message phases of LastMsgID already applied
}

// Instance is one VM.
type Instance struct {
	ID         string
	Purpose    api.Purpose
	Size       string
	Platform   api.Platform
	Resources  api.Resources
	GPU        api.GPURequest `json:",omitzero"`
	Image      string
	Machines   map[string]string // labels the machine must have
	TargetID   string            // empty while warm
	ScaleSetID string
	App        string // the GitHub App that serves the target
	Group      string // GitLab fleet
	SSHKey     string // GitLab: the public key that may enter
	Max        int    // VMs of the App, or of GitLab, that may have a machine; 0: any number
	AgentID    string
	State      api.InstanceState
	Reason     string
	// Failed is set when the VM broke before any job started in it.
	Failed bool
	// Silent is set when the VM was given up because its machine was silent, and may
	// have a job by now. It ends when the machine is told to end the VM.
	Silent bool
	// Runner is the name at GitHub, set before the runner is registered there so
	// that a crash in between cannot hide it. RunnerID follows.
	Runner   string
	RunnerID int64
	// RunnerDone is set once GitHub has nothing left of the runner: its job is
	// finished, or it was removed.
	RunnerDone bool
	// Assignment is sealed, and dropped when the VM ends.
	Assignment []byte
	JobID      string
	Report     *api.JobReport
	Result     *api.RunResult
	// Listening is set once GitHub's runner waits for its job, or the SSH server
	// for GitLab's.
	Listening bool // see api.InstanceStatus
	// Observed is set once the agent has reported this VM at least once.
	Observed bool

	CreatedAt  time.Time
	PlacedAt   time.Time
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

// Placed reports whether the VM has a machine and will keep it.
func (i *Instance) Placed() bool { return i.AgentID != "" && i.State != api.InstanceEnding }

var (
	agents     = table[Agent]{"agents", func(v *Agent) string { return v.ID }, []string{"name"}, func(v *Agent) []any { return []any{v.Name} }}
	joinTokens = table[JoinToken]{"join_tokens", func(v *JoinToken) string { return v.ID }, []string{"expires_at"}, func(v *JoinToken) []any { return []any{ms(v.ExpiresAt)} }}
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
)

// Get returns a value from the small key-value area: keys, settings, markers.
func (s *Store) Get(ctx context.Context, key string) ([]byte, error) {
	var v []byte
	err := s.db.QueryRowContext(ctx, s.sql("SELECT value FROM kv WHERE id = ?"), key).Scan(&v)
	return v, s.wrap(err)
}

// Set stores a value. A nil value deletes it.
func (s *Store) Set(ctx context.Context, key string, value []byte) error {
	if isReservedLeadKey(key) {
		return fmt.Errorf("key %q is reserved", key)
	}
	if value == nil {
		_, err := s.exec(ctx, s.sql("DELETE FROM kv WHERE id = ?"), key)
		return err
	}
	_, err := s.exec(ctx, s.sql("INSERT INTO kv (id, value) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET value = excluded.value"), key, value)
	return err
}

// CompareAndSet replaces a value only if the previous bytes still match.
// A nil previous value requires the key to be absent.
func (s *Store) CompareAndSet(ctx context.Context, key string, previous, value []byte) (bool, error) {
	if isReservedLeadKey(key) || value == nil {
		return false, fmt.Errorf("cannot replace value for %q", key)
	}
	var res sql.Result
	var err error
	switch {
	case previous == nil:
		res, err = s.exec(ctx, s.sql("INSERT INTO kv (id, value) VALUES (?, ?) ON CONFLICT (id) DO NOTHING"), key, value)
	case s.postgres:
		res, err = s.exec(ctx, "UPDATE kv SET value = $1 WHERE id = $2 AND value = $3", value, key, previous)
	default:
		// SQLite also accepts text in BLOB columns. Compare the bytes read by Get.
		res, err = s.exec(ctx, "UPDATE kv SET value = ? WHERE id = ? AND CAST(value AS BLOB) = ?", value, key, previous)
	}
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Agents.

func (s *Store) Agents(ctx context.Context) ([]*Agent, error) {
	return agents.list(ctx, s, s.db, "ORDER BY name")
}
func (s *Store) Agent(ctx context.Context, id string) (*Agent, error) {
	return agents.get(ctx, s, s.db, "id = ?", id)
}
func (s *Store) AgentByName(ctx context.Context, name string) (*Agent, error) {
	return agents.get(ctx, s, s.db, "name = ?", name)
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

// CheckJoinToken checks whether a token exists, is usable and passes check
// without consuming a use.
func (s *Store) CheckJoinToken(ctx context.Context, id string, check func(*JoinToken) error) (*JoinToken, error) {
	t, err := joinTokens.get(ctx, s, s.db, "id = ?", id)
	if err != nil {
		return nil, err
	}
	if t.Uses < 1 || !s.now().Before(t.ExpiresAt) {
		return nil, ErrNotFound
	}
	if err := check(t); err != nil {
		return nil, err
	}
	return t, nil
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

// UseJoinTokenForName takes one use of a token only if check succeeds and no
// enrolled machine already has name. Running the uniqueness check inside the
// same transaction avoids consuming the token on duplicate-name races.
func (s *Store) UseJoinTokenForName(ctx context.Context, id, name string, check func(*JoinToken) error) (*JoinToken, error) {
	var out *JoinToken
	err := s.tx(ctx, func(q querier) error {
		where := "id = ?"
		if s.postgres {
			where += " FOR UPDATE"
		}
		t, err := joinTokens.get(ctx, s, q, where, id)
		if err != nil {
			return err
		}
		if t.Uses < 1 || !s.now().Before(t.ExpiresAt) {
			return ErrNotFound
		}
		if err := check(t); err != nil {
			return err
		}
		var exists int
		err = q.QueryRowContext(ctx, s.sql("SELECT 1 FROM agents WHERE name = ?"), name).Scan(&exists)
		if err == nil {
			return ErrExists
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return s.wrap(err)
		}
		t.Uses--
		out = t
		return joinTokens.put(ctx, s, q, t)
	})
	return out, err
}

// EnrollAgent atomically consumes one use of join token id (when check
// succeeds), inserts a new agent row with the token's labels, and appends the
// required audit event returned by audit in the same transaction. Duplicate
// names or IDs, audit errors, cancellation, or leader loss roll back the
// entire transaction so the token use is not spent.
func (s *Store) EnrollAgent(
	ctx context.Context,
	id string,
	check func(*JoinToken) error,
	a *Agent,
	audit func(*JoinToken, *Agent) (*api.AuditEvent, error),
) (*JoinToken, *Agent, error) {
	if check == nil {
		return nil, nil, errors.New("join token check is required")
	}
	if a == nil {
		return nil, nil, errors.New("enrollment agent is required")
	}
	if audit == nil {
		return nil, nil, errors.New("enrollment audit event is required")
	}
	var opts *sql.TxOptions
	if s.postgres {
		// Match auditTx: always observe the latest committed audit tail even
		// when the DSN defaults to repeatable read or serializable.
		opts = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	var outTok *JoinToken
	var outAgent *Agent
	var outAudit *api.AuditEvent
	var seq int64
	var prev, hash string
	var at time.Time
	err := s.txOpts(ctx, opts, func(q querier) error {
		where := "id = ?"
		if s.postgres {
			where += " FOR UPDATE"
		}
		t, err := joinTokens.get(ctx, s, q, where, id)
		if err != nil {
			return err
		}
		if t.Uses < 1 || !s.now().Before(t.ExpiresAt) {
			return ErrNotFound
		}
		if err := check(t); err != nil {
			return err
		}
		var exists int
		err = q.QueryRowContext(ctx, s.sql("SELECT 1 FROM agents WHERE name = ?"), a.Name).Scan(&exists)
		if err == nil {
			return ErrExists
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return s.wrap(err)
		}
		row := *a
		row.Labels = maps.Clone(t.Labels)
		doc, err := json.Marshal(&row)
		if err != nil {
			return err
		}
		// Plain INSERT so even an ID collision returns ErrExists instead of
		// overwriting an existing agent.
		if _, err := q.ExecContext(ctx, s.sql("INSERT INTO agents (id, doc, name) VALUES (?, ?, ?)"), row.ID, string(doc), row.Name); err != nil {
			return s.wrap(err)
		}
		t.Uses--
		if err := joinTokens.put(ctx, s, q, t); err != nil {
			return err
		}
		ev, err := audit(t, &row)
		if err != nil {
			return err
		}
		if ev == nil {
			return errors.New("enrollment audit event is required")
		}
		detail := "{}"
		if len(ev.Detail) > 0 {
			b, err := json.Marshal(ev.Detail)
			if err != nil {
				return err
			}
			detail = string(b)
		}
		if s.postgres {
			if _, err := q.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", int64(lockAudit)); err != nil {
				return err
			}
		}
		seq, prev = 0, ""
		err = q.QueryRowContext(ctx, "SELECT seq, hash FROM audit ORDER BY seq DESC LIMIT 1").Scan(&seq, &prev)
		if err = s.wrap(err); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		seq++
		at = s.now().Truncate(time.Millisecond)
		cand := *ev
		cand.Seq, cand.Prev, cand.At = seq, prev, at
		hash = auditHash(&cand, detail)
		if _, err := q.ExecContext(ctx, s.sql("INSERT INTO audit (seq, at, actor, action, object, detail, prev, hash) VALUES (?, ?, ?, ?, ?, ?, ?, ?)"),
			seq, ms(at), ev.Actor, ev.Action, ev.Object, detail, prev, hash); err != nil {
			return s.wrap(err)
		}
		outTok = t
		outAgent = &row
		outAudit = ev
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	outAudit.Seq, outAudit.Prev, outAudit.At, outAudit.Hash = seq, prev, at, hash
	return outTok, outAgent, nil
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
func (s *Store) UpdateScaleSet(ctx context.Context, id string, fn func(*ScaleSet) error) (*ScaleSet, error) {
	return scaleSets.update(ctx, s, id, fn)
}
func (s *Store) DeleteScaleSet(ctx context.Context, id string) error {
	_, err := scaleSets.delete(ctx, s, s.db, "id = ?", id)
	return err
}

// Jobs.

// JobFilter narrows Jobs. Zero fields do not filter.
type JobFilter struct {
	States             []api.JobState
	ScaleSetID         string
	Repo               string
	TargetIDs          []string // when set (or IncludeEmptyTarget is true), match only these target IDs
	IncludeEmptyTarget bool     // also match jobs with empty/missing TargetID
	Limit              int      // default 100
	Oldest             bool     // oldest first instead of newest first
}

func (s *Store) Jobs(ctx context.Context, f JobFilter) ([]*Job, error) {
	where, args, err := s.jobFilterWhere(f)
	if err != nil {
		return nil, err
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
	rows, err := s.db.QueryContext(ctx,
		s.sql("SELECT scale_set_id, state, COUNT(*) FROM jobs WHERE state IN (?, ?, ?) GROUP BY scale_set_id, state"),
		string(api.JobQueued), string(api.JobAssigned), string(api.JobRunning),
	)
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

// RepoJobCounts summarizes open jobs for a set of repositories without a row limit.
type RepoJobCounts struct {
	// Queued counts queued and assigned jobs by scale set ID.
	Queued map[string]int
	// Running lists distinct running (scale_set_id, instance_id) pairs.
	Running []RepoRunningJob
}

// RepoRunningJob identifies a running job's scale set and VM.
type RepoRunningJob struct {
	ScaleSetID string
	InstanceID string
}

const repoQueryChunk = 500

// CountRepoJobs counts queued/assigned jobs and lists running VM references for
// the named repositories (case-insensitive, deduplicated) without capping rows.
func (s *Store) CountRepoJobs(ctx context.Context, repos []string) (RepoJobCounts, error) {
	out := RepoJobCounts{Queued: map[string]int{}}
	seenRepo := make(map[string]bool, len(repos))
	norm := make([]string, 0, len(repos))
	for _, r := range repos {
		key := strings.ToLower(r)
		if key == "" || seenRepo[key] {
			continue
		}
		seenRepo[key] = true
		norm = append(norm, key)
	}
	seenRunning := map[RepoRunningJob]bool{}
	for start := 0; start < len(norm); start += repoQueryChunk {
		chunk := norm[start:min(start+repoQueryChunk, len(norm))]
		in := marks(len(chunk))

		qArgs := make([]any, 0, 2+len(chunk))
		qArgs = append(qArgs, string(api.JobQueued), string(api.JobAssigned))
		for _, r := range chunk {
			qArgs = append(qArgs, r)
		}
		rows, err := s.db.QueryContext(ctx,
			s.sql("SELECT scale_set_id, COUNT(*) FROM jobs WHERE state IN (?, ?) AND LOWER(repo) IN ("+in+") GROUP BY scale_set_id"),
			qArgs...,
		)
		if err != nil {
			return RepoJobCounts{}, err
		}
		for rows.Next() {
			var setID string
			var n int
			if err := rows.Scan(&setID, &n); err != nil {
				rows.Close()
				return RepoJobCounts{}, err
			}
			out.Queued[setID] += n
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return RepoJobCounts{}, err
		}
		rows.Close()

		rArgs := make([]any, 0, 1+len(chunk))
		rArgs = append(rArgs, string(api.JobRunning))
		for _, r := range chunk {
			rArgs = append(rArgs, r)
		}
		rows, err = s.db.QueryContext(ctx,
			s.sql("SELECT DISTINCT scale_set_id, instance_id FROM jobs WHERE state = ? AND LOWER(repo) IN ("+in+") AND instance_id <> ''"),
			rArgs...,
		)
		if err != nil {
			return RepoJobCounts{}, err
		}
		for rows.Next() {
			var item RepoRunningJob
			if err := rows.Scan(&item.ScaleSetID, &item.InstanceID); err != nil {
				rows.Close()
				return RepoJobCounts{}, err
			}
			if !seenRunning[item] {
				seenRunning[item] = true
				out.Running = append(out.Running, item)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return RepoJobCounts{}, err
		}
		rows.Close()
	}
	return out, nil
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

// pruneBatch bounds the rows removed per transaction so cleanup does not stall
// other database work or lose all progress on cancellation.
const pruneBatch = 500

type corruptInstancesError struct {
	count    int
	firstID  string
	firstErr error
}

func (e *corruptInstancesError) Error() string {
	return fmt.Sprintf("skipped %d unreadable instance row(s) during prune (first: instance %s: %v)", e.count, e.firstID, e.firstErr)
}

func (e *corruptInstancesError) Unwrap() error { return e.firstErr }

// Prune drops finished jobs and instances older than before, and what has expired.
func (s *Store) Prune(ctx context.Context, before time.Time) error {
	// The index has no finished_at, but whatever was finished was queued before.
	if err := s.pruneTable(ctx, jobs.name, "state = ? AND queued_at < ? AND finished_at < ?", string(api.JobCompleted), ms(before), ms(before)); err != nil {
		return err
	}
	// The worker still needs the runner name until GitHub confirms removal,
	// and retention follows the latest lifecycle timestamp rather than creation.
	instErr := s.pruneInstances(ctx, before)
	if instErr != nil {
		var ce *corruptInstancesError
		if !errors.As(instErr, &ce) {
			return instErr
		}
	}
	now := ms(s.now())
	jtErr := s.pruneTable(ctx, joinTokens.name, "expires_at < ?", now)
	if jtErr != nil {
		return errors.Join(instErr, jtErr)
	}
	sessErr := s.pruneTable(ctx, sessions.name, "expires_at < ?", now)
	return errors.Join(instErr, sessErr)
}

func instanceEndedBefore(doc string, cutoff int64) (bool, error) {
	var times struct {
		CreatedAt  time.Time
		FinishedAt time.Time
		GoneAt     time.Time
	}
	if err := json.Unmarshal([]byte(doc), &times); err != nil {
		return false, err
	}
	last := times.CreatedAt
	if !times.FinishedAt.IsZero() && times.FinishedAt.After(last) {
		last = times.FinishedAt
	}
	if !times.GoneAt.IsZero() && times.GoneAt.After(last) {
		last = times.GoneAt
	}
	return ms(last) < cutoff, nil
}

// pruneInstances deletes gone, non-leftover instances whose latest known
// timestamp (CreatedAt, FinishedAt, GoneAt) is strictly before before.
// It scans in bounded keyset batches so rows retained due to a recent finish or
// gone time do not stall progress.
func (s *Store) pruneInstances(ctx context.Context, before time.Time) error {
	cutoff := ms(before)
	var cursorAt int64
	var cursorID string
	hasCursor := false
	var corruptCount int
	var firstCorruptID string
	var firstCorruptErr error
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		done := false
		var batchCorrupt int
		var batchFirstID string
		var batchFirstErr error
		err := s.tx(ctx, func(q querier) error {
			batchCorrupt, batchFirstID, batchFirstErr = 0, "", nil
			where := "state = ? AND leftover = 0 AND created_at < ?"
			args := []any{string(api.InstanceGone), cutoff}
			if hasCursor {
				where += " AND (created_at > ? OR (created_at = ? AND id > ?))"
				args = append(args, cursorAt, cursorAt, cursorID)
			}
			query := "SELECT id, doc, created_at FROM instances WHERE " + where + " ORDER BY created_at, id LIMIT ?"
			if s.postgres {
				query += " FOR UPDATE"
			}
			args = append(args, pruneBatch)
			rows, err := q.QueryContext(ctx, s.sql(query), args...)
			if err != nil {
				return s.wrap(err)
			}
			scanned := 0
			var toDelete []string
			var lastAt int64
			var lastID string
			for rows.Next() {
				var rowID, doc string
				var createdAt int64
				if err := rows.Scan(&rowID, &doc, &createdAt); err != nil {
					rows.Close()
					return s.wrap(err)
				}
				scanned++
				lastAt, lastID = createdAt, rowID
				drop, err := instanceEndedBefore(doc, cutoff)
				if err != nil {
					// Preserve unreadable rows rather than deleting unverified
					// data or blocking cleanup of valid rows and later tables.
					batchCorrupt++
					if batchFirstErr == nil {
						batchFirstID, batchFirstErr = rowID, err
					}
					continue
				}
				if drop {
					toDelete = append(toDelete, rowID)
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return s.wrap(err)
			}
			rows.Close()
			if len(toDelete) > 0 {
				delArgs := make([]any, 0, 2+len(toDelete))
				delArgs = append(delArgs, string(api.InstanceGone), 0)
				for _, rowID := range toDelete {
					delArgs = append(delArgs, rowID)
				}
				delSQL := s.sql("DELETE FROM instances WHERE state = ? AND leftover = ? AND id IN (" + marks(len(toDelete)) + ")")
				if _, err := q.ExecContext(ctx, delSQL, delArgs...); err != nil {
					return s.wrap(err)
				}
			}
			if scanned < pruneBatch {
				done = true
				return nil
			}
			cursorAt, cursorID, hasCursor = lastAt, lastID, true
			return nil
		})
		if err != nil {
			return err
		}
		if batchCorrupt > 0 {
			corruptCount += batchCorrupt
			if firstCorruptErr == nil {
				firstCorruptID, firstCorruptErr = batchFirstID, batchFirstErr
			}
		}
		if done {
			if corruptCount > 0 {
				return &corruptInstancesError{
					count:    corruptCount,
					firstID:  firstCorruptID,
					firstErr: firstCorruptErr,
				}
			}
			return nil
		}
	}
}

func (s *Store) pruneTable(ctx context.Context, name, where string, args ...any) error {
	batch := "SELECT id FROM " + name + " WHERE " + where + " LIMIT ?"
	if s.postgres {
		// Lock as we select so rows that changed while we waited do not
		// fill an entire batch and make the delete look finished.
		batch += " FOR UPDATE"
	}
	query := s.sql("DELETE FROM " + name + " WHERE id IN (" + batch + ") AND " + where)
	batchArgs := make([]any, 0, len(args)*2+1)
	batchArgs = append(batchArgs, args...)
	batchArgs = append(batchArgs, pruneBatch)
	batchArgs = append(batchArgs, args...)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var n int64
		err := s.tx(ctx, func(q querier) error {
			res, err := q.ExecContext(ctx, query, batchArgs...)
			if err != nil {
				return s.wrap(err)
			}
			n, err = res.RowsAffected()
			return err
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
	}
}
