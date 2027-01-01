package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

// MaxUsageScan bounds rows scanned per table in a single usage aggregation.
const MaxUsageScan = 100_000

const usageIDChunk = 500

// UsageJob is the compact projection of a completed job needed for usage reports.
type UsageJob struct {
	ID         string
	TargetID   string
	ScaleSetID string
	Repo       string
	Label      string
	Result     string
	InstanceID string
	QueuedAt   time.Time
	StartedAt  time.Time
	FinishedAt time.Time
	StartLocal bool
}

// UsageInstance is the compact projection of a VM needed for usage reports.
type UsageInstance struct {
	ID         string
	State      api.InstanceState
	Purpose    api.Purpose
	Size       string
	TargetID   string
	Group      string
	JobID      string
	Failed     bool
	Reason     string
	Repository string
	Refused    string
	CreatedAt  time.Time
	PlacedAt   time.Time
	ReadyAt    time.Time
	AssignedAt time.Time
	StartedAt  time.Time
	FinishedAt time.Time
	GoneAt     time.Time
}

// UsageInstanceFromStore converts an in-memory Instance into a UsageInstance.
func UsageInstanceFromStore(i Instance) UsageInstance {
	ui := UsageInstance{
		ID:         i.ID,
		State:      i.State,
		Purpose:    i.Purpose,
		Size:       i.Size,
		TargetID:   i.TargetID,
		Group:      i.Group,
		JobID:      i.JobID,
		Failed:     i.Failed,
		Reason:     i.Reason,
		CreatedAt:  i.CreatedAt.UTC(),
		PlacedAt:   i.PlacedAt.UTC(),
		ReadyAt:    i.ReadyAt.UTC(),
		AssignedAt: i.AssignedAt.UTC(),
		StartedAt:  i.StartedAt.UTC(),
		FinishedAt: i.FinishedAt.UTC(),
		GoneAt:     i.GoneAt.UTC(),
	}
	if i.Report != nil {
		ui.Repository = i.Report.Repository
		ui.Refused = i.Report.Refused
	}
	return ui
}

type jobUsageDoc struct {
	TargetID   string    `json:"TargetID"`
	Label      string    `json:"Label"`
	Result     string    `json:"Result"`
	QueuedAt   time.Time `json:"QueuedAt"`
	StartedAt  time.Time `json:"StartedAt"`
	FinishedAt time.Time `json:"FinishedAt"`
	StartLocal bool      `json:"StartLocal"`
}

type instanceUsageDoc struct {
	Purpose  api.Purpose `json:"Purpose"`
	Size     string      `json:"Size"`
	TargetID string      `json:"TargetID"`
	Group    string      `json:"Group"`
	JobID    string      `json:"JobID"`
	Failed   bool        `json:"Failed"`
	Reason   string      `json:"Reason"`
	Report   *struct {
		Repository string `json:"repository"`
		Refused    string `json:"refused"`
	} `json:"Report"`
	CreatedAt  time.Time `json:"CreatedAt"`
	PlacedAt   time.Time `json:"PlacedAt"`
	ReadyAt    time.Time `json:"ReadyAt"`
	AssignedAt time.Time `json:"AssignedAt"`
	StartedAt  time.Time `json:"StartedAt"`
	FinishedAt time.Time `json:"FinishedAt"`
	GoneAt     time.Time `json:"GoneAt"`
}

func (s *Store) encodeJSONTerm(v string) (string, error) {
	if !s.postgres {
		return v, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b[1 : len(b)-1]), nil
}

func (s *Store) instanceScopeExpressions() (targetExpr, repoExpr, repoAcctExpr, groupExpr, groupAcctExpr string) {
	if s.postgres {
		// Match encoded JSON fields directly without casting doc to json/jsonb,
		// which rejects a \u0000 escape in an unrelated field.
		targetExpr = `substring(doc FROM '"TargetID":"(([^"\\]|\\.)*)"')`
		repoExpr = `substring(doc FROM '"Report":\{"repository":"(([^"\\]|\\.)*)"')`
		repoAcctExpr = `LOWER(split_part(` + repoExpr + `, '/', 1))`
		groupExpr = `substring(doc FROM '"Group":"(([^"\\]|\\.)*)"')`
		groupAcctExpr = `LOWER(split_part(` + groupExpr + `, '/', 1))`
		return
	}
	targetExpr = `json_extract(doc, '$.TargetID')`
	repoExpr = `json_extract(doc, '$.Report.repository')`
	repoAcctExpr = `CASE WHEN instr(` + repoExpr + `, '/') > 0 THEN LOWER(substr(` + repoExpr + `, 1, instr(` + repoExpr + `, '/') - 1)) ELSE LOWER(` + repoExpr + `) END`
	groupExpr = `json_extract(doc, '$.Group')`
	groupAcctExpr = `CASE WHEN instr(` + groupExpr + `, '/') > 0 THEN LOWER(substr(` + groupExpr + `, 1, instr(` + groupExpr + `, '/') - 1)) ELSE LOWER(` + groupExpr + `) END`
	return
}

func (s *Store) scanUsageJobs(ctx context.Context, rows *sql.Rows, limit int) (out []UsageJob, truncated bool, coveredFrom time.Time, err error) {
	defer rows.Close()
	scanned := 0
	for rows.Next() {
		if scanned&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, false, time.Time{}, err
			}
		}
		scanned++
		var id, doc, scaleSetID, repo, instanceID string
		var queuedMS, finishedMS int64
		if err := rows.Scan(&id, &doc, &scaleSetID, &repo, &instanceID, &queuedMS, &finishedMS); err != nil {
			return nil, false, time.Time{}, s.wrap(err)
		}
		if limit > 0 && len(out) >= limit {
			truncated = true
			break
		}
		var d jobUsageDoc
		if err := json.Unmarshal([]byte(doc), &d); err != nil {
			return nil, false, time.Time{}, fmt.Errorf("job %s: %w", id, err)
		}
		queued := d.QueuedAt.UTC()
		if queued.IsZero() {
			queued = fromMS(queuedMS)
		}
		finished := d.FinishedAt.UTC()
		if finished.IsZero() {
			finished = fromMS(finishedMS)
		}
		out = append(out, UsageJob{
			ID:         id,
			TargetID:   d.TargetID,
			ScaleSetID: scaleSetID,
			Repo:       repo,
			Label:      d.Label,
			Result:     d.Result,
			InstanceID: instanceID,
			QueuedAt:   queued,
			StartedAt:  d.StartedAt.UTC(),
			FinishedAt: finished,
			StartLocal: d.StartLocal,
		})
		coveredFrom = finished
	}
	if err := rows.Err(); err != nil {
		return nil, false, time.Time{}, s.wrap(err)
	}
	if !truncated {
		coveredFrom = time.Time{}
	}
	return out, truncated, coveredFrom, nil
}

func (s *Store) scanUsageInstances(ctx context.Context, rows *sql.Rows, limit int) (out []UsageInstance, truncated bool, coveredFrom time.Time, err error) {
	defer rows.Close()
	scanned := 0
	for rows.Next() {
		if scanned&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, false, time.Time{}, err
			}
		}
		scanned++
		var id, state, doc string
		var createdMS int64
		if err := rows.Scan(&id, &state, &doc, &createdMS); err != nil {
			return nil, false, time.Time{}, s.wrap(err)
		}
		if limit > 0 && len(out) >= limit {
			truncated = true
			break
		}
		var d instanceUsageDoc
		if err := json.Unmarshal([]byte(doc), &d); err != nil {
			return nil, false, time.Time{}, fmt.Errorf("instance %s: %w", id, err)
		}
		created := d.CreatedAt.UTC()
		if created.IsZero() {
			created = fromMS(createdMS)
		}
		ui := UsageInstance{
			ID:         id,
			State:      api.InstanceState(state),
			Purpose:    d.Purpose,
			Size:       d.Size,
			TargetID:   d.TargetID,
			Group:      d.Group,
			JobID:      d.JobID,
			Failed:     d.Failed,
			Reason:     d.Reason,
			CreatedAt:  created,
			PlacedAt:   d.PlacedAt.UTC(),
			ReadyAt:    d.ReadyAt.UTC(),
			AssignedAt: d.AssignedAt.UTC(),
			StartedAt:  d.StartedAt.UTC(),
			FinishedAt: d.FinishedAt.UTC(),
			GoneAt:     d.GoneAt.UTC(),
		}
		if d.Report != nil {
			ui.Repository = d.Report.Repository
			ui.Refused = d.Report.Refused
		}
		out = append(out, ui)
		coveredFrom = created
	}
	if err := rows.Err(); err != nil {
		return nil, false, time.Time{}, s.wrap(err)
	}
	if !truncated {
		coveredFrom = time.Time{}
	}
	return out, truncated, coveredFrom, nil
}

// UsageJobs returns completed jobs with finished_at in [from, to], newest first,
// up to limit rows (capped to MaxUsageScan when limit <= 0). If more rows match,
// truncated is true and coveredFrom holds the oldest included job's finished_at.
// The database cursor is closed before returning.
func (s *Store) UsageJobs(ctx context.Context, from, to time.Time, limit int) ([]UsageJob, bool, time.Time, error) {
	if limit <= 0 {
		limit = MaxUsageScan
	}
	rows, err := s.db.QueryContext(ctx, s.sql(`
		SELECT id, doc, scale_set_id, repo, instance_id, queued_at, finished_at
		FROM jobs
		WHERE state = ? AND finished_at > 0 AND finished_at >= ? AND finished_at <= ?
		ORDER BY finished_at DESC, id DESC
		LIMIT ?`),
		string(api.JobCompleted), ms(from), ms(to), limit+1,
	)
	if err != nil {
		return nil, false, time.Time{}, s.wrap(err)
	}
	return s.scanUsageJobs(ctx, rows, limit)
}

// UsageJobsFor returns completed jobs in [from, to] matching any of targetIDs,
// repos, or accounts (matching JobsFor / auth.Identity.Sees), newest first, up
// to limit rows. This prevents another tenant's traffic from starving a scoped
// caller behind the global scan cap.
func (s *Store) UsageJobsFor(ctx context.Context, from, to time.Time, limit int, targetIDs, repos, accounts []string) ([]UsageJob, bool, time.Time, error) {
	targets := normalizeTerms(targetIDs, false)
	normRepos := normalizeTerms(repos, true)
	normAccounts := normalizeTerms(accounts, true)
	if len(targets) == 0 && len(normRepos) == 0 && len(normAccounts) == 0 {
		return nil, false, time.Time{}, nil
	}
	if limit <= 0 {
		limit = MaxUsageScan
	}
	targetExpr, acctExpr := s.jobScopeExpressions()
	args := []any{string(api.JobCompleted), ms(from), ms(to)}
	var conds []string
	if len(targets) > 0 {
		conds = append(conds, targetExpr+" IN ("+marks(len(targets))+")")
		for _, id := range targets {
			enc, err := s.encodeJSONTerm(id)
			if err != nil {
				return nil, false, time.Time{}, err
			}
			args = append(args, enc)
		}
	}
	if len(normRepos) > 0 {
		conds = append(conds, "LOWER(repo) IN ("+marks(len(normRepos))+")")
		for _, r := range normRepos {
			args = append(args, r)
		}
	}
	if len(normAccounts) > 0 {
		conds = append(conds, acctExpr+" IN ("+marks(len(normAccounts))+")")
		for _, a := range normAccounts {
			args = append(args, a)
		}
	}
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, s.sql(`
		SELECT id, doc, scale_set_id, repo, instance_id, queued_at, finished_at
		FROM jobs
		WHERE state = ? AND finished_at > 0 AND finished_at >= ? AND finished_at <= ?
		  AND (`+strings.Join(conds, " OR ")+`)
		ORDER BY finished_at DESC, id DESC
		LIMIT ?`),
		args...,
	)
	if err != nil {
		return nil, false, time.Time{}, s.wrap(err)
	}
	return s.scanUsageJobs(ctx, rows, limit)
}

// UsageInstances returns gone instances with created_at in [createdFrom, createdTo],
// newest first, up to limit rows (capped to MaxUsageScan when limit <= 0). If
// more rows match, truncated is true and coveredFrom holds the oldest included
// instance's created_at. The database cursor is closed before returning.
func (s *Store) UsageInstances(ctx context.Context, createdFrom, createdTo time.Time, limit int) ([]UsageInstance, bool, time.Time, error) {
	if limit <= 0 {
		limit = MaxUsageScan
	}
	rows, err := s.db.QueryContext(ctx, s.sql(`
		SELECT id, state, doc, created_at
		FROM instances
		WHERE state = ? AND created_at >= ? AND created_at <= ?
		ORDER BY created_at DESC, id DESC
		LIMIT ?`),
		string(api.InstanceGone), ms(createdFrom), ms(createdTo), limit+1,
	)
	if err != nil {
		return nil, false, time.Time{}, s.wrap(err)
	}
	return s.scanUsageInstances(ctx, rows, limit)
}

// UsageInstancesFor returns gone instances with created_at in [createdFrom, createdTo]
// matching any of targetIDs, repos, or accounts (via TargetID, Report.repository,
// or GitLab Group), newest first, up to limit rows.
func (s *Store) UsageInstancesFor(ctx context.Context, createdFrom, createdTo time.Time, limit int, targetIDs, repos, accounts []string) ([]UsageInstance, bool, time.Time, error) {
	targets := normalizeTerms(targetIDs, false)
	normRepos := normalizeTerms(repos, true)
	normAccounts := normalizeTerms(accounts, true)
	if len(targets) == 0 && len(normRepos) == 0 && len(normAccounts) == 0 {
		return nil, false, time.Time{}, nil
	}
	if limit <= 0 {
		limit = MaxUsageScan
	}
	targetExpr, repoExpr, repoAcctExpr, groupExpr, groupAcctExpr := s.instanceScopeExpressions()
	args := []any{string(api.InstanceGone), ms(createdFrom), ms(createdTo)}
	var conds []string
	if len(targets) > 0 {
		conds = append(conds, targetExpr+" IN ("+marks(len(targets))+")")
		for _, id := range targets {
			enc, err := s.encodeJSONTerm(id)
			if err != nil {
				return nil, false, time.Time{}, err
			}
			args = append(args, enc)
		}
	}
	if len(normRepos) > 0 {
		encRepos := make([]any, 0, len(normRepos))
		for _, r := range normRepos {
			enc, err := s.encodeJSONTerm(r)
			if err != nil {
				return nil, false, time.Time{}, err
			}
			encRepos = append(encRepos, enc)
		}
		m := marks(len(encRepos))
		conds = append(conds, "LOWER("+repoExpr+") IN ("+m+")")
		args = append(args, encRepos...)
		conds = append(conds, "LOWER("+groupExpr+") IN ("+m+")")
		args = append(args, encRepos...)
	}
	if len(normAccounts) > 0 {
		encAccts := make([]any, 0, len(normAccounts))
		for _, a := range normAccounts {
			enc, err := s.encodeJSONTerm(a)
			if err != nil {
				return nil, false, time.Time{}, err
			}
			encAccts = append(encAccts, enc)
		}
		m := marks(len(encAccts))
		conds = append(conds, repoAcctExpr+" IN ("+m+")")
		args = append(args, encAccts...)
		conds = append(conds, groupAcctExpr+" IN ("+m+")")
		args = append(args, encAccts...)
	}
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, s.sql(`
		SELECT id, state, doc, created_at
		FROM instances
		WHERE state = ? AND created_at >= ? AND created_at <= ?
		  AND (`+strings.Join(conds, " OR ")+`)
		ORDER BY created_at DESC, id DESC
		LIMIT ?`),
		args...,
	)
	if err != nil {
		return nil, false, time.Time{}, s.wrap(err)
	}
	return s.scanUsageInstances(ctx, rows, limit)
}

// UsageInstancesByIDs returns compact projections for the given instance IDs,
// regardless of state or age, queried in bounded chunks.
func (s *Store) UsageInstancesByIDs(ctx context.Context, ids []string) ([]UsageInstance, error) {
	ids = normalizeTerms(ids, false)
	if len(ids) == 0 {
		return nil, nil
	}
	var out []UsageInstance
	for start := 0; start < len(ids); start += usageIDChunk {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		chunk := ids[start:min(start+usageIDChunk, len(ids))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, s.sql(`
			SELECT id, state, doc, created_at
			FROM instances
			WHERE id IN (`+marks(len(chunk))+`)`),
			args...,
		)
		if err != nil {
			return nil, s.wrap(err)
		}
		part, _, _, err := s.scanUsageInstances(ctx, rows, 0)
		if err != nil {
			return nil, err
		}
		out = append(out, part...)
	}
	return out, nil
}
