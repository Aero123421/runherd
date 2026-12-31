package store

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Aero123421/runherd/internal/api"
)

const schemaCache = `
CREATE TABLE cache_entries (
	id SERIALKEY,
	kind TEXT NOT NULL, repo_id TEXT NOT NULL, scope TEXT NOT NULL, key BYTEORDER NOT NULL, version TEXT NOT NULL,
	repo TEXT NOT NULL, shared TEXT NOT NULL,
	digest TEXT NOT NULL, size BIGINT NOT NULL, meta TEXT NOT NULL,
	created_at BIGINT NOT NULL, used_at BIGINT NOT NULL, lost_since BIGINT NOT NULL,
	UNIQUE (kind, repo_id, scope, version, key)
);
CREATE INDEX cache_entries_shared ON cache_entries (shared, kind, version, key);
CREATE INDEX cache_entries_digest ON cache_entries (digest);
CREATE INDEX cache_entries_used ON cache_entries (used_at);

CREATE TABLE cache_uploads (
	id TEXT PRIMARY KEY, agent_id TEXT NOT NULL, instance_id TEXT NOT NULL,
	kind TEXT NOT NULL, repo_id TEXT NOT NULL, scope TEXT NOT NULL, key TEXT NOT NULL, version TEXT NOT NULL,
	repo TEXT NOT NULL, shared TEXT NOT NULL,
	meta TEXT NOT NULL, expires_at BIGINT NOT NULL,
	UNIQUE (kind, repo_id, scope, version, key)
);
CREATE INDEX cache_uploads_instance ON cache_uploads (instance_id);

CREATE TABLE cache_blobs (
	digest TEXT NOT NULL, agent_id TEXT NOT NULL,
	tier TEXT NOT NULL, size BIGINT NOT NULL,
	unused_since BIGINT NOT NULL,
	PRIMARY KEY (digest, agent_id)
);
CREATE INDEX cache_blobs_agent ON cache_blobs (agent_id);

CREATE TABLE cache_days (
	day TEXT NOT NULL, repo TEXT NOT NULL, hits BIGINT NOT NULL, misses BIGINT NOT NULL,
	PRIMARY KEY (day, repo)
);
`

const (
	// maxUploads bounds the reservations a VM can hold at the same time. Jobs
	// need a few.
	maxUploads = 200
	// unusedAnswer bounds one answer of UnusedBlobs. The rest is in the next one.
	unusedAnswer = 10_000
	// maxTries is how many entries a lookup tries for a key. One is enough unless
	// machines are off.
	maxTries = 100
)

// CacheScope is a place entries can be read from: what one ref of one
// repository wrote.
type CacheScope struct {
	RepoID string // see CacheUpload
	Ref    string
}

// CacheUpload is a reservation: the permission to save one entry.
type CacheUpload struct {
	ID string
	// Only Agent can commit it, and only for Instance. Objects may have none.
	Agent    string
	Instance string
	// RepoID is what entries are looked up by. The name in Entry.Repo is for
	// people: it can pass to another repository, and exists on several servers.
	RepoID string
	// Shared is the GitHub server whose other repositories may read the entry as
	// well where the configuration allows it. Only what the default branch writes
	// has one.
	Shared string
	Entry  api.CacheEntry // without ID, digest, size and times
	Until  time.Time

	// Replace lets the last one win, as with any object store.
	Replace bool
	// Lost is the digest of an entry that exists, but whose bytes no machine can
	// deliver. It is no obstacle either.
	Lost string
}

// ErrUploads means that a VM is saving too much at the same time.
var ErrUploads = errors.New("too many unfinished uploads")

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

// find returns the best entry for a key: an exact match before the newest entry
// whose key starts with it. allowed, if given, decides by the name of the
// repository that wrote an entry. An entry whose bytes nobody can deliver, which
// is when deliver fails with ErrNotFound, leaves its place to the next one.
func (s *Store) find(ctx context.Context, where string, args []any, key string, allowed func(repo string) bool, deliver func(digest string) error) (*api.CacheEntry, error) {
	for _, match := range []struct {
		where string
		args  []any
	}{
		{" AND key = ?", []any{key}},
		{" AND key > ? AND key < ?", []any{key, key + string(utf8.MaxRune)}}, // starts with it
	} {
		entries, err := s.newest(ctx, where+match.where, slices.Concat(args, match.args), allowed)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if err := deliver(e.Digest); !errors.Is(err, ErrNotFound) {
				return e, err
			}
		}
	}
	return nil, ErrNotFound
}

// newest returns the newest entries that are allowed, as many as a lookup tries.
func (s *Store) newest(ctx context.Context, where string, args []any, allowed func(repo string) bool) ([]*api.CacheEntry, error) {
	query := "SELECT " + entryColumns + " FROM cache_entries WHERE " + where + " ORDER BY created_at DESC, id DESC"
	if allowed == nil {
		query += " LIMIT " + strconv.Itoa(maxTries)
	}
	rows, err := s.db.QueryContext(ctx, s.sql(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*api.CacheEntry
	for len(out) < maxTries && rows.Next() {
		e, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		if allowed == nil || allowed(e.Repo) {
			out = append(out, e)
		}
	}
	return out, rows.Err()
}

// FindCache returns the best entry the way GitHub documents it: scopes in order,
// within a scope the keys in order, and for each key an exact match before the
// newest entry whose key starts with it. It passes over entries for which deliver
// fails with ErrNotFound, and marks the one it returns as used.
func (s *Store) FindCache(ctx context.Context, kind api.CacheKind, scopes []CacheScope, keys []string, version string, deliver func(digest string) error) (*api.CacheEntry, error) {
	for _, sc := range scopes {
		for _, key := range keys {
			e, err := s.find(ctx, "kind = ? AND repo_id = ? AND scope = ? AND version = ?", []any{string(kind), sc.RepoID, sc.Ref, version}, key, nil, deliver)
			if errors.Is(err, ErrNotFound) {
				continue
			} else if err != nil {
				return nil, err
			}
			return e, s.UseCache(ctx, e)
		}
	}
	return nil, ErrNotFound
}

// FindSharedCache is FindCache for what the default branches of other
// repositories on the same GitHub server wrote. allowed decides by the name of
// the repository.
func (s *Store) FindSharedCache(ctx context.Context, kind api.CacheKind, server, notRepoID string, keys []string, version string, allowed func(repo string) bool, deliver func(digest string) error) (*api.CacheEntry, error) {
	for _, key := range keys {
		e, err := s.find(ctx, "shared = ? AND kind = ? AND version = ? AND repo_id <> ?", []any{server, string(kind), version, notRepoID}, key, allowed, deliver)
		if errors.Is(err, ErrNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		return e, s.UseCache(ctx, e)
	}
	return nil, ErrNotFound
}

// CacheEntry returns the entry with exactly this key. It does not count as use.
func (s *Store) CacheEntry(ctx context.Context, kind api.CacheKind, sc CacheScope, key, version string) (*api.CacheEntry, error) {
	e, err := scanEntry(s.db.QueryRowContext(ctx, s.sql("SELECT "+entryColumns+" FROM cache_entries WHERE kind = ? AND repo_id = ? AND scope = ? AND version = ? AND key = ?"),
		string(kind), sc.RepoID, sc.Ref, version, key))
	return e, s.wrap(err)
}

// UseCache marks an entry as used, which keeps it longer. The time may be an hour
// off, because writing it for every job would slow all of them down.
func (s *Store) UseCache(ctx context.Context, e *api.CacheEntry) error {
	now := s.now()
	if now.Sub(e.UsedAt).Abs() < time.Hour {
		return nil
	}
	_, err := s.db.ExecContext(ctx, s.sql("UPDATE cache_entries SET used_at = ? WHERE id = ?"), ms(now), e.ID)
	return err
}

// ReserveCache allows one VM to save an entry. It fails with ErrExists when the
// entry is there already or another VM is saving it.
func (s *Store) ReserveCache(ctx context.Context, u *CacheUpload) error {
	e := &u.Entry
	meta, err := json.Marshal(e.Meta)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(q querier) error {
		// A VM can go while its request is under way, and then nobody has dropped the
		// reservation that it left.
		if _, err := q.ExecContext(ctx, s.sql(`DELETE FROM cache_uploads WHERE expires_at < ?
			OR EXISTS (SELECT 1 FROM instances WHERE instances.id = cache_uploads.instance_id AND instances.state = ?)`),
			ms(s.now()), string(api.InstanceGone)); err != nil {
			return err
		}
		where, args := " WHERE kind = ? AND repo_id = ? AND scope = ? AND version = ? AND key = ?", []any{string(e.Kind), u.RepoID, e.Scope, e.Version, e.Key}
		old, whose := "DELETE FROM cache_uploads"+where, args
		if !u.Replace {
			// The same VM asks again when it did not get the first answer.
			old, whose = old+" AND instance_id = ?", append(args, u.Instance)
		}
		if _, err := q.ExecContext(ctx, s.sql(old), whose...); err != nil {
			return err
		}
		var open int
		if err := q.QueryRowContext(ctx, s.sql("SELECT COUNT(*) FROM cache_uploads WHERE instance_id = ? AND agent_id = ?"), u.Instance, u.Agent).Scan(&open); err != nil {
			return err
		}
		if open >= maxUploads {
			return ErrUploads
		}
		_, err := q.ExecContext(ctx, s.sql("INSERT INTO cache_uploads (id, agent_id, instance_id, kind, repo_id, scope, key, version, repo, shared, meta, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"),
			u.ID, u.Agent, u.Instance, string(e.Kind), u.RepoID, e.Scope, e.Key, e.Version, e.Repo, u.Shared, string(meta), ms(u.Until))
		if err != nil || u.Replace {
			return s.wrap(err)
		}
		// This has to come last. Now that nobody else can have a reservation, no
		// entry can appear any more either.
		var n int
		if err := q.QueryRowContext(ctx, s.sql("SELECT COUNT(*) FROM cache_entries"+where+" AND digest <> ?"), append(args, u.Lost)...).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrExists
		}
		return nil
	})
}

// CommitCache turns a reservation into an entry and records that the agent has
// the bytes. A reservation serves once, and only those who hold it.
func (s *Store) CommitCache(ctx context.Context, upload, instance, agent, digest string, size int64) (*api.CacheEntry, error) {
	e := &api.CacheEntry{Digest: digest, Size: size}
	err := s.tx(ctx, func(q querier) error {
		var repoID, shared, meta string
		// Deleting comes first, so that of two commits at the same moment one
		// finds nothing.
		if err := q.QueryRowContext(ctx, s.sql(`DELETE FROM cache_uploads WHERE id = ? AND instance_id = ? AND agent_id = ? AND expires_at >= ?
			RETURNING kind, repo_id, scope, key, version, repo, shared, meta`), upload, instance, agent, ms(s.now())).
			Scan(&e.Kind, &repoID, &e.Scope, &e.Key, &e.Version, &e.Repo, &shared, &meta); err != nil {
			return s.wrap(err)
		}
		if err := json.Unmarshal([]byte(meta), &e.Meta); err != nil {
			return err
		}
		e.CreatedAt = s.now().Truncate(time.Millisecond)
		e.UsedAt = e.CreatedAt
		if err := q.QueryRowContext(ctx, s.sql(`INSERT INTO cache_entries (kind, repo_id, scope, key, version, repo, shared, digest, size, meta, created_at, used_at, lost_since) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)
			ON CONFLICT (kind, repo_id, scope, version, key) DO UPDATE SET repo = excluded.repo, shared = excluded.shared, digest = excluded.digest,
				size = excluded.size, meta = excluded.meta, created_at = excluded.created_at, used_at = excluded.used_at, lost_since = 0
			RETURNING id`),
			string(e.Kind), repoID, e.Scope, e.Key, e.Version, e.Repo, shared, digest, size, meta, ms(e.CreatedAt), ms(e.UsedAt)).Scan(&e.ID); err != nil {
			return err
		}
		// New data goes to an SSD. Where that is wrong the inventory corrects it.
		if _, err := q.ExecContext(ctx, s.sql("INSERT INTO cache_blobs (digest, agent_id, tier, size, unused_since) VALUES (?, ?, 'ssd', ?, 0) ON CONFLICT (digest, agent_id) DO NOTHING"),
			digest, agent, size); err != nil {
			return err
		}
		_, err := q.ExecContext(ctx, s.sql("UPDATE cache_blobs SET unused_since = 0 WHERE digest = ? AND unused_since > 0"), digest)
		return err
	})
	return e, err
}

// AbortCache gives a reservation back.
func (s *Store) AbortCache(ctx context.Context, upload, instance, agent string) error {
	_, err := s.db.ExecContext(ctx, s.sql("DELETE FROM cache_uploads WHERE id = ? AND instance_id = ? AND agent_id = ?"), upload, instance, agent)
	return err
}

// AbortUploads drops the reservations of an instance that is gone.
func (s *Store) AbortUploads(ctx context.Context, instance string) error {
	_, err := s.db.ExecContext(ctx, s.sql("DELETE FROM cache_uploads WHERE instance_id = ?"), instance)
	return err
}

// PutInventory records which blobs an agent has.
func (s *Store) PutInventory(ctx context.Context, agent string, in api.InventoryRequest) error {
	return s.tx(ctx, func(q querier) error {
		blobs, removed := in.Blobs, in.Removed
		if in.Full {
			known, err := s.blobs(ctx, q, agent, in.From, in.To)
			if err != nil {
				return err
			}
			// Agents repeat themselves. Writing only what is new keeps the
			// database free for others.
			var changed []api.BlobState
			for _, b := range blobs {
				if known[b.Digest] != b {
					changed = append(changed, b)
				}
				delete(known, b.Digest)
			}
			blobs, removed = changed, slices.Collect(maps.Keys(known))
		}
		for _, b := range blobs {
			if _, err := q.ExecContext(ctx, s.sql(`INSERT INTO cache_blobs (digest, agent_id, tier, size, unused_since) VALUES (?, ?, ?, ?, 0)
				ON CONFLICT (digest, agent_id) DO UPDATE SET tier = excluded.tier, size = excluded.size`), b.Digest, agent, b.Tier, b.Size); err != nil {
				return err
			}
		}
		for _, d := range removed {
			if _, err := q.ExecContext(ctx, s.sql("DELETE FROM cache_blobs WHERE digest = ? AND agent_id = ?"), d, agent); err != nil {
				return err
			}
		}
		return nil
	})
}

// blobs returns what an agent is believed to have, by digest. In hexadecimal
// digits every database has the same order.
func (s *Store) blobs(ctx context.Context, q querier, agent, from, to string) (map[string]api.BlobState, error) {
	where, args := "agent_id = ? AND digest >= ?", []any{agent, from}
	if to != "" {
		where, args = where+" AND digest < ?", append(args, to)
	}
	rows, err := q.QueryContext(ctx, s.sql("SELECT digest, tier, size FROM cache_blobs WHERE "+where), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]api.BlobState{}
	for rows.Next() {
		var b api.BlobState
		if err := rows.Scan(&b.Digest, &b.Tier, &b.Size); err != nil {
			return nil, err
		}
		out[b.Digest] = b
	}
	return out, rows.Err()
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

// UnusedBlobs returns blobs of an agent that no entry has referred to since
// before. ExpireCache is what notices that, so without it there are none. Younger
// ones are left alone: their entry may be about to appear. One that appeared
// while ExpireCache was at work is why entries are looked at again.
func (s *Store) UnusedBlobs(ctx context.Context, agent string, before time.Time) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, s.sql(`SELECT digest FROM cache_blobs b WHERE agent_id = ? AND unused_since > 0 AND unused_since <= ?
		AND NOT EXISTS (SELECT 1 FROM cache_entries e WHERE e.digest = b.digest) ORDER BY unused_since, digest LIMIT ?`), agent, ms(before), unusedAnswer)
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
// no agent has had for an hour, and the least recently used entries of every
// repository above maxBytes or maxEntries. Then it notes which blobs have become
// unused.
func (s *Store) ExpireCache(ctx context.Context, before time.Time, maxBytes, maxEntries int64) (dropped int64, err error) {
	now := s.now()
	err = s.tx(ctx, func(q querier) error {
		for _, step := range []struct {
			query string
			args  []any
		}{
			{"DELETE FROM cache_entries WHERE used_at < ?", []any{ms(before)}},
			// An agent that is away keeps its blobs here, so lost ones were deleted.
			// Or their disk was not mounted when the agent looked: then they return.
			{"UPDATE cache_entries SET lost_since = 0 WHERE lost_since > 0 AND EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest)", nil},
			{"DELETE FROM cache_entries WHERE lost_since > 0 AND lost_since <= ?", []any{ms(now.Add(-time.Hour))}},
			{"UPDATE cache_entries SET lost_since = ? WHERE lost_since = 0 AND NOT EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest)", []any{ms(now)}},
			{`DELETE FROM cache_entries WHERE id IN (SELECT id FROM (
				SELECT id, SUM(size) OVER latest AS total, ROW_NUMBER() OVER latest AS n FROM cache_entries WINDOW latest AS (PARTITION BY repo_id ORDER BY used_at DESC, id DESC)
			) AS sums WHERE total > ? OR n > ?)`, []any{maxBytes, maxEntries}},
			{"UPDATE cache_blobs SET unused_since = ? WHERE unused_since = 0 AND NOT EXISTS (SELECT 1 FROM cache_entries e WHERE e.digest = cache_blobs.digest)", []any{ms(now)}},
			{"DELETE FROM cache_days WHERE day < ?", []any{now.Add(-90 * 24 * time.Hour).Format(time.DateOnly)}},
		} {
			res, err := q.ExecContext(ctx, s.sql(step.query), step.args...)
			if err != nil {
				return err
			}
			if strings.HasPrefix(step.query, "DELETE FROM cache_entries") {
				n, _ := res.RowsAffected()
				dropped += n
			}
		}
		return nil
	})
	return dropped, err
}

// PurgeCache deletes entries of a repository, or of all if repo is empty, and of
// one key prefix if given.
func (s *Store) PurgeCache(ctx context.Context, repo, keyPrefix string) (int64, error) {
	res, err := s.db.ExecContext(ctx, s.sql("DELETE FROM cache_entries WHERE (repo = ? OR ? = '') AND substr(key, 1, ?) = ?"), repo, repo, len([]rune(keyPrefix)), keyPrefix)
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

// CacheCount is how many lookups found something, and how many did not.
type CacheCount struct{ Hits, Misses int64 }

// CountCache adds lookups to the day of each repository.
func (s *Store) CountCache(ctx context.Context, repos map[string]CacheCount) error {
	day := s.now().Format(time.DateOnly)
	return s.tx(ctx, func(q querier) error {
		for repo, n := range repos {
			if _, err := q.ExecContext(ctx, s.sql(`INSERT INTO cache_days (day, repo, hits, misses) VALUES (?, ?, ?, ?)
				ON CONFLICT (day, repo) DO UPDATE SET hits = cache_days.hits + excluded.hits, misses = cache_days.misses + excluded.misses`),
				day, repo, n.Hits, n.Misses); err != nil {
				return err
			}
		}
		return nil
	})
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
