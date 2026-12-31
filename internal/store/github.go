package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// GitHubTargetInput describes a GitHub organization or repository observed
// during discovery. Key identifies the immutable GitHub object.
type GitHubTargetInput struct {
	Key            string
	App            string
	Name           string
	URL            string
	InstallationID int64
	NewID          string
	CreatedAt      time.Time
	// Served lists target IDs already claimed by another App in this round.
	// A target in Served is neither returned nor retired for a different ID.
	Served map[string]bool
}

// ResolveGitHubTarget resolves and persists a GitHub target together with its
// immutable GitHub ID mapping in a single transaction.
//
// It returns (nil, "", nil) when the target is already in Served. When another
// target bound to a different immutable GitHub ID already occupies in.URL
// (for example, a deleted and recreated repository with the same name), that
// old target is marked Gone with its unique URL column retired so its ID,
// scale sets, and history are never reused; retiredID reports its ID.
func (s *Store) ResolveGitHubTarget(ctx context.Context, in GitHubTargetInput) (target *Target, retiredID string, err error) {
	err = s.tx(ctx, func(q querier) error {
		lock := ""
		if s.postgres {
			lock = " FOR UPDATE"
		}
		var known []byte
		kvErr := q.QueryRowContext(ctx, s.sql("SELECT value FROM kv WHERE id = ?"+lock), in.Key).Scan(&known)
		if kvErr != nil && !errors.Is(kvErr, sql.ErrNoRows) {
			return s.wrap(kvErr)
		}

		var t *Target
		if kvErr == nil {
			t, err = targets.get(ctx, s, q, "id = ?"+lock, string(known))
			if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
		}

		if t != nil {
			if t.Kind != "github" {
				return fmt.Errorf("%w: target %s is %s, not github", ErrExists, t.ID, t.Kind)
			}
			if in.Served[t.ID] {
				return nil
			}
			if t.URL == in.URL && t.App == in.App && t.Name == in.Name && t.InstallationID == in.InstallationID && !t.Gone {
				target = t
				return nil
			}
			if t.URL != in.URL {
				other, err := targets.get(ctx, s, q, "url = ?"+lock, in.URL)
				if err != nil && !errors.Is(err, ErrNotFound) {
					return err
				}
				if other != nil && other.ID != t.ID {
					if in.Served[other.ID] {
						return nil
					}
					if other.Kind != "github" {
						return fmt.Errorf("%w: target URL %s belongs to %s target %s", ErrExists, in.URL, other.Kind, other.ID)
					}
					retiredID = other.ID
					other.Gone = true
					other.URL = retiredTargetURL(other.URL, other.ID)
					if err := targets.put(ctx, s, q, other); err != nil {
						return err
					}
				}
			}
			t.App, t.Name, t.URL, t.InstallationID, t.Gone = in.App, in.Name, in.URL, in.InstallationID, false
			if err := targets.put(ctx, s, q, t); err != nil {
				return err
			}
			if err := putKV(ctx, s, q, in.Key, []byte(t.ID)); err != nil {
				return err
			}
			target = t
			return nil
		}

		// No target found by immutable ID; check URL only to adopt legacy rows
		// that have no github.target/... mapping yet.
		other, err := targets.get(ctx, s, q, "url = ?"+lock, in.URL)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if other != nil {
			if other.Kind != "github" {
				return fmt.Errorf("%w: target URL %s belongs to %s target %s", ErrExists, in.URL, other.Kind, other.ID)
			}
			var existingKey string
			revErr := q.QueryRowContext(ctx, s.sql("SELECT id FROM kv WHERE id LIKE ? AND value = ? LIMIT 1"), "github.target/%", []byte(other.ID)).Scan(&existingKey)
			if revErr != nil && !errors.Is(revErr, sql.ErrNoRows) {
				return s.wrap(revErr)
			}
			if in.Served[other.ID] {
				return nil
			}
			if errors.Is(revErr, sql.ErrNoRows) {
				// Legacy target with no immutable GitHub ID recorded: adopt and bind it.
				other.App, other.Name, other.URL, other.InstallationID, other.Gone = in.App, in.Name, in.URL, in.InstallationID, false
				if err := targets.put(ctx, s, q, other); err != nil {
					return err
				}
				if err := putKV(ctx, s, q, in.Key, []byte(other.ID)); err != nil {
					return err
				}
				target = other
				return nil
			}
			// Bound to a different immutable GitHub ID: retire its unique URL
			// while keeping its ID, scale sets, and history separate.
			retiredID = other.ID
			other.Gone = true
			other.URL = retiredTargetURL(other.URL, other.ID)
			if err := targets.put(ctx, s, q, other); err != nil {
				return err
			}
		}

		fresh := &Target{
			ID:             in.NewID,
			Kind:           "github",
			App:            in.App,
			Name:           in.Name,
			URL:            in.URL,
			InstallationID: in.InstallationID,
			CreatedAt:      in.CreatedAt,
		}
		if err := targets.put(ctx, s, q, fresh); err != nil {
			return err
		}
		if err := putKV(ctx, s, q, in.Key, []byte(fresh.ID)); err != nil {
			return err
		}
		target = fresh
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return target, retiredID, nil
}

func putKV(ctx context.Context, s *Store, q querier, key string, value []byte) error {
	_, err := q.ExecContext(ctx, s.sql("INSERT INTO kv (id, value) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET value = excluded.value"), key, value)
	return s.wrap(err)
}

func retiredTargetURL(rawURL, id string) string {
	return rawURL + "#deleted-" + id
}
