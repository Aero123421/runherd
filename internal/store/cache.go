package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"runherd/internal/api"
)

const schemaCache = `
CREATE TABLE cache_entries (
	id SERIALKEY,
	kind TEXT NOT NULL, repo TEXT NOT NULL, scope TEXT NOT NULL, key TEXT NOT NULL, version TEXT NOT NULL,
	digest TEXT NOT NULL, size BIGINT NOT NULL, meta TEXT NOT NULL,
	created_at BIGINT NOT NULL, used_at BIGINT NOT NULL,
	UNIQUE (kind, repo, scope, version, key)
);
CREATE INDEX cache_entries_digest ON cache_entries (digest);
CREATE INDEX cache_entries_used ON cache_entries (used_at);

CREATE TABLE cache_uploads (
	id TEXT PRIMARY KEY, instance_id TEXT NOT NULL,
	kind TEXT NOT NULL, repo TEXT NOT NULL, scope TEXT NOT NULL, key TEXT NOT NULL, version TEXT NOT NULL,
	meta TEXT NOT NULL, expires_at BIGINT NOT NULL,
	UNIQUE (kind, repo, scope, version, key)
);

CREATE TABLE cache_blobs (
	digest TEXT NOT NULL, agent_id TEXT NOT NULL,
	tier TEXT NOT NULL, size BIGINT NOT NULL, added_at BIGINT NOT NULL,
	PRIMARY KEY (digest, agent_id)
);
CREATE INDEX cache_blobs_agent ON cache_blobs (agent_id);

CREATE TABLE cache_days (
	day TEXT NOT NULL, repo TEXT NOT NULL, hits BIGINT NOT NULL, misses BIGINT NOT NULL,
	PRIMARY KEY (day, repo)
);
`

// CacheScope is a place entries can be read from: what one ref of one
// repository wrote.
type CacheScope struct {
	Repo string
	Ref  string
}

const entryColumns = "id, kind, repo, scope, key, version, digest, size, meta, created_at, used_at"

func scanEntry(row interface{ Scan(...any) error }) (*api.CacheEntry, error) {
	e := &api.CacheEntry{}
	var meta string
	var created, used int64
	if err := row.Scan(&e.ID, &e.Kind, &e.Repo, &e.Scope, &e.Key, &e.Version, &e.Digest, &e.Size, &meta, &created, &used); err != nil {
		return nil, err
	}
	e.CreatedAt, e.UsedAt = fromMS(created), fromMS(used)
	return e, json.Unmarshal([]byte(meta), &e.Meta)
}

// FindCache returns the best entry the way GitHub documents it: scopes in order,
// within a scope the keys in order, and for each key an exact match before the
// newest entry whose key starts with it. It marks the entry as used.
func (s *Store) FindCache(ctx context.Context, kind api.CacheKind, scopes []CacheScope, keys []string, version string) (*api.CacheEntry, error) {
	for _, sc := range scopes {
		for _, key := range keys {
			row := s.db.QueryRowContext(ctx, s.sql("SELECT "+entryColumns+` FROM cache_entries
				WHERE kind = ? AND repo = ? AND scope = ? AND version = ? AND substr(key, 1, ?) = ?
				ORDER BY CASE WHEN key = ? THEN 0 ELSE 1 END, created_at DESC, id DESC LIMIT 1`),
				string(kind), sc.Repo, sc.Ref, version, len([]rune(key)), key, key)
			e, err := scanEntry(row)
			if err = s.wrap(err); errors.Is(err, ErrNotFound) {
				continue
			} else if err != nil {
				return nil, err
			}
			_, err = s.db.ExecContext(ctx, s.sql("UPDATE cache_entries SET used_at = ? WHERE id = ?"), ms(s.now()), e.ID)
			return e, err
		}
	}
	return nil, ErrNotFound
}

// ReserveCache allows one job to save an entry. It fails with ErrExists when the
// entry is there already or another job is saving it. With replace, an existing
// entry is no obstacle.
func (s *Store) ReserveCache(ctx context.Context, upload, instance string, e *api.CacheEntry, replace bool, until time.Time) error {
	meta, err := json.Marshal(e.Meta)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(q querier) error {
		if _, err := q.ExecContext(ctx, s.sql("DELETE FROM cache_uploads WHERE expires_at < ?"), ms(s.now())); err != nil {
			return err
		}
		if replace {
			// The last writer wins, as with any object store.
			if _, err := q.ExecContext(ctx, s.sql("DELETE FROM cache_uploads WHERE kind = ? AND repo = ? AND scope = ? AND version = ? AND key = ?"),
				string(e.Kind), e.Repo, e.Scope, e.Version, e.Key); err != nil {
				return err
			}
		} else {
			var n int
			if err := q.QueryRowContext(ctx, s.sql("SELECT COUNT(*) FROM cache_entries WHERE kind = ? AND repo = ? AND scope = ? AND version = ? AND key = ?"),
				string(e.Kind), e.Repo, e.Scope, e.Version, e.Key).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return ErrExists
			}
		}
		_, err := q.ExecContext(ctx, s.sql("INSERT INTO cache_uploads (id, instance_id, kind, repo, scope, key, version, meta, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)"),
			upload, instance, string(e.Kind), e.Repo, e.Scope, e.Key, e.Version, string(meta), ms(until))
		return s.wrap(err)
	})
}

// CommitCache turns a reservation into an entry and records which agent has the
// bytes.
func (s *Store) CommitCache(ctx context.Context, upload, instance, agent, digest string, size int64) (*api.CacheEntry, error) {
	e := &api.CacheEntry{Digest: digest, Size: size}
	err := s.tx(ctx, func(q querier) error {
		var meta string
		err := q.QueryRowContext(ctx, s.sql("SELECT kind, repo, scope, key, version, meta FROM cache_uploads WHERE id = ? AND instance_id = ? AND expires_at >= ?"),
			upload, instance, ms(s.now())).Scan(&e.Kind, &e.Repo, &e.Scope, &e.Key, &e.Version, &meta)
		if err != nil {
			return s.wrap(err)
		}
		if err := json.Unmarshal([]byte(meta), &e.Meta); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, s.sql("DELETE FROM cache_uploads WHERE id = ?"), upload); err != nil {
			return err
		}
		e.CreatedAt = s.now().Truncate(time.Millisecond)
		e.UsedAt = e.CreatedAt
		if err := q.QueryRowContext(ctx, s.sql(`INSERT INTO cache_entries (kind, repo, scope, key, version, digest, size, meta, created_at, used_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (kind, repo, scope, version, key) DO UPDATE SET digest = excluded.digest, size = excluded.size, meta = excluded.meta, created_at = excluded.created_at, used_at = excluded.used_at
			RETURNING id`),
			string(e.Kind), e.Repo, e.Scope, e.Key, e.Version, digest, size, meta, ms(e.CreatedAt), ms(e.UsedAt)).Scan(&e.ID); err != nil {
			return s.wrap(err)
		}
		return s.putBlob(ctx, q, agent, api.BlobState{Digest: digest, Size: size, Tier: "ssd"})
	})
	return e, err
}

// AbortUploads drops the reservations of an instance that is gone.
func (s *Store) AbortUploads(ctx context.Context, instance string) error {
	_, err := s.db.ExecContext(ctx, s.sql("DELETE FROM cache_uploads WHERE instance_id = ?"), instance)
	return err
}

func (s *Store) putBlob(ctx context.Context, q querier, agent string, b api.BlobState) error {
	_, err := q.ExecContext(ctx, s.sql(`INSERT INTO cache_blobs (digest, agent_id, tier, size, added_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (digest, agent_id) DO UPDATE SET tier = excluded.tier, size = excluded.size`),
		b.Digest, agent, b.Tier, b.Size, ms(s.now()))
	return err
}

// PutInventory records which blobs an agent has. With full, everything else it
// was believed to have is forgotten.
func (s *Store) PutInventory(ctx context.Context, agent string, full bool, blobs []api.BlobState, removed []string) error {
	return s.tx(ctx, func(q querier) error {
		if full {
			if _, err := q.ExecContext(ctx, s.sql("DELETE FROM cache_blobs WHERE agent_id = ?"), agent); err != nil {
				return err
			}
		}
		for _, b := range blobs {
			if err := s.putBlob(ctx, q, agent, b); err != nil {
				return err
			}
		}
		for _, d := range removed {
			if _, err := q.ExecContext(ctx, s.sql("DELETE FROM cache_blobs WHERE agent_id = ? AND digest = ?"), agent, d); err != nil {
				return err
			}
		}
		return nil
	})
}

// BlobHolder is an agent that has a blob.
type BlobHolder struct {
	Agent string
	Tier  string
}

// BlobHolders returns the agents that have a blob, SSD first.
func (s *Store) BlobHolders(ctx context.Context, digest string) ([]BlobHolder, error) {
	rows, err := s.db.QueryContext(ctx, s.sql("SELECT agent_id, tier FROM cache_blobs WHERE digest = ? ORDER BY CASE tier WHEN 'ssd' THEN 0 ELSE 1 END, agent_id"), digest)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BlobHolder
	for rows.Next() {
		var h BlobHolder
		if err := rows.Scan(&h.Agent, &h.Tier); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// UnusedBlobs returns blobs of an agent that no entry refers to. Blobs that
// arrived after before are left alone: their entry may be about to appear.
func (s *Store) UnusedBlobs(ctx context.Context, agent string, before time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, s.sql(`SELECT digest FROM cache_blobs b WHERE agent_id = ? AND added_at < ?
		AND NOT EXISTS (SELECT 1 FROM cache_entries e WHERE e.digest = b.digest)`), agent, ms(before))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ExpireCache drops entries that nobody used since before, entries whose bytes
// no agent has any more, and the least recently used entries of every repository
// above maxBytes.
func (s *Store) ExpireCache(ctx context.Context, before time.Time, maxBytes int64) (dropped int64, err error) {
	err = s.tx(ctx, func(q querier) error {
		for _, step := range []struct {
			query string
			args  []any
		}{
			{"DELETE FROM cache_entries WHERE used_at < ?", []any{ms(before)}},
			// An agent that is away keeps its rows, so this only hits bytes that
			// were really deleted. A grace period covers an upload in flight.
			{"DELETE FROM cache_entries WHERE created_at < ? AND NOT EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest)", []any{ms(s.now().Add(-time.Hour))}},
			{`DELETE FROM cache_entries WHERE id IN (
				SELECT id FROM (SELECT id, SUM(size) OVER (PARTITION BY repo ORDER BY used_at DESC, id DESC) AS total FROM cache_entries) AS sums
				WHERE total > ?)`, []any{maxBytes}},
			{"DELETE FROM cache_days WHERE day < ?", []any{s.now().Add(-90 * 24 * time.Hour).Format(time.DateOnly)}},
		} {
			res, err := q.ExecContext(ctx, s.sql(step.query), step.args...)
			if err != nil {
				return err
			}
			if strings.Contains(step.query, "cache_entries") {
				n, _ := res.RowsAffected()
				dropped += n
			}
		}
		return nil
	})
	return dropped, err
}

// PurgeCache deletes entries of a repository, of one key prefix if given.
func (s *Store) PurgeCache(ctx context.Context, repo, keyPrefix string) (int64, error) {
	res, err := s.db.ExecContext(ctx, s.sql("DELETE FROM cache_entries WHERE repo = ? AND substr(key, 1, ?) = ?"), repo, len([]rune(keyPrefix)), keyPrefix)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// CacheEntries lists a repository's entries, most recently used first.
func (s *Store) CacheEntries(ctx context.Context, repo string, limit int) ([]*api.CacheEntry, error) {
	rows, err := s.db.QueryContext(ctx, s.sql("SELECT "+entryColumns+" FROM cache_entries WHERE repo = ? ORDER BY used_at DESC, id DESC LIMIT ?"), repo, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*api.CacheEntry
	for rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// CountCache adds a hit or a miss to a repository's day.
func (s *Store) CountCache(ctx context.Context, repo string, hit bool) error {
	hits, misses := 0, 1
	if hit {
		hits, misses = 1, 0
	}
	_, err := s.db.ExecContext(ctx, s.sql(`INSERT INTO cache_days (day, repo, hits, misses) VALUES (?, ?, ?, ?)
		ON CONFLICT (day, repo) DO UPDATE SET hits = cache_days.hits + excluded.hits, misses = cache_days.misses + excluded.misses`),
		s.now().Format(time.DateOnly), repo, hits, misses)
	return err
}

// CacheSummary adds up the cache, with hits and misses of the last days.
func (s *Store) CacheSummary(ctx context.Context, days int) (*api.CacheSummary, error) {
	out := &api.CacheSummary{}
	rows, err := s.db.QueryContext(ctx, "SELECT repo, COUNT(*), CAST(SUM(size) AS BIGINT), MAX(used_at) FROM cache_entries GROUP BY repo ORDER BY SUM(size) DESC, repo")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r api.CacheRepo
		var used int64
		if err := rows.Scan(&r.Repo, &r.Entries, &r.Bytes, &used); err != nil {
			return nil, err
		}
		r.UsedAt = fromMS(used)
		out.Entries += r.Entries
		out.Bytes += r.Bytes
		out.Repos = append(out.Repos, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	err = s.db.QueryRowContext(ctx, s.sql("SELECT CAST(COALESCE(SUM(hits), 0) AS BIGINT), CAST(COALESCE(SUM(misses), 0) AS BIGINT) FROM cache_days WHERE day > ?"),
		s.now().Add(-time.Duration(days)*24*time.Hour).Format(time.DateOnly)).Scan(&out.Hits, &out.Misses)
	return out, err
}

func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?, ", n), ", ") }
