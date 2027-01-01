package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

// MaxUsageScan bounds rows scanned per table in a single usage aggregation.
const MaxUsageScan = 100_000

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

// UsageInstance is the compact projection of an ended VM needed for usage reports.
type UsageInstance struct {
	ID         string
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
		Repository string `json:"Repository"`
		Refused    string `json:"Refused"`
	} `json:"Report"`
	CreatedAt  time.Time `json:"CreatedAt"`
	PlacedAt   time.Time `json:"PlacedAt"`
	ReadyAt    time.Time `json:"ReadyAt"`
	AssignedAt time.Time `json:"AssignedAt"`
	StartedAt  time.Time `json:"StartedAt"`
	FinishedAt time.Time `json:"FinishedAt"`
	GoneAt     time.Time `json:"GoneAt"`
}

// UsageJobs returns completed jobs with finished_at in [from, to], newest first,
// up to limit rows (capped to MaxUsageScan when limit <= 0). If more rows match,
// truncated is true and coveredFrom holds the oldest included job's finished_at.
// The database cursor is closed before returning.
func (s *Store) UsageJobs(ctx context.Context, from, to time.Time, limit int) (out []UsageJob, truncated bool, coveredFrom time.Time, err error) {
	if limit <= 0 {
		limit = MaxUsageScan
	}
	rows, err := s.db.QueryContext(ctx, s.sql(`
		SELECT id, doc, scale_set_id, repo, instance_id, queued_at, finished_at
		FROM jobs
		WHERE state = ? AND finished_at > 0 AND finished_at >= ? AND finished_at <= ?
		ORDER BY finished_at DESC
		LIMIT ?`),
		string(api.JobCompleted), ms(from), ms(to), limit+1,
	)
	if err != nil {
		return nil, false, time.Time{}, s.wrap(err)
	}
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
		if len(out) >= limit {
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

// UsageInstances returns gone instances with created_at >= createdFrom, newest
// first, up to limit rows (capped to MaxUsageScan when limit <= 0). If more
// rows match, truncated is true and coveredFrom holds the oldest included
// instance's created_at. The database cursor is closed before returning.
func (s *Store) UsageInstances(ctx context.Context, createdFrom time.Time, limit int) (out []UsageInstance, truncated bool, coveredFrom time.Time, err error) {
	if limit <= 0 {
		limit = MaxUsageScan
	}
	rows, err := s.db.QueryContext(ctx, s.sql(`
		SELECT id, doc, created_at
		FROM instances
		WHERE state = ? AND created_at >= ?
		ORDER BY created_at DESC
		LIMIT ?`),
		string(api.InstanceGone), ms(createdFrom), limit+1,
	)
	if err != nil {
		return nil, false, time.Time{}, s.wrap(err)
	}
	defer rows.Close()

	scanned := 0
	for rows.Next() {
		if scanned&1023 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, false, time.Time{}, err
			}
		}
		scanned++
		var id, doc string
		var createdMS int64
		if err := rows.Scan(&id, &doc, &createdMS); err != nil {
			return nil, false, time.Time{}, s.wrap(err)
		}
		if len(out) >= limit {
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
