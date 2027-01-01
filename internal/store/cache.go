package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
	// sqliteInventoryUpsertBatch bounds multi-row VALUES upserts (4 params/row ->
	// 4,000 params, well below SQLite's 32,766 variable limit).
	sqliteInventoryUpsertBatch = 1000
	// sqliteInventoryDeleteBatch bounds IN (...) deletes (1 + 1,000 = 1,001 params).
	sqliteInventoryDeleteBatch = 1000
	// pgInventoryBatch bounds array size per UNNEST/ANY statement so memory and
	// cancellation latency stay bounded (2-4 params per statement).
	pgInventoryBatch = 5000
	// inventoryCancelCheckEvery controls how often diffInventory polls ctx.Err()
	// while scanning existing rows. Must be a power of two.
	inventoryCancelCheckEvery = 1024
	// lockCacheExpire serializes concurrent ExpireCache transactions on PostgreSQL
	// so lost-entry deletion (ORDER BY id) and capacity eviction cannot deadlock
	// each other. It shares the "rher" prefix with lockLead, lockMigrate, and lockAudit.
	lockCacheExpire = 0x7268657200000004
	// cacheCommitPrefix stores short-lived idempotency receipts in kv so a
	// retried CommitCache after a lost response or leader failover returns the
	// same entry ID without altering the existing schema.
	cacheCommitPrefix = "cache.commit/"
	// cacheCommitReceiptTTL bounds how long commit receipts stay valid for retries.
	cacheCommitReceiptTTL = 5 * time.Minute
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
	e, _, err := scanEntryRaw(row)
	return e, err
}

func scanEntryRaw(row interface{ Scan(...any) error }) (*api.CacheEntry, int64, error) {
	e := &api.CacheEntry{}
	var meta string
	var created, used int64
	if err := row.Scan(&e.ID, &e.Kind, &e.Repo, &e.Scope, &e.Key, &e.Version, &e.Digest, &e.Size, &meta, &created, &used); err != nil {
		return nil, 0, err
	}
	e.CreatedAt, e.UsedAt = fromMS(created), fromMS(used)
	return e, created, json.Unmarshal([]byte(meta), &e.Meta)
}

type cacheCursor struct {
	created int64
	id      int64
	set     bool
}

// find returns the best entry for a key: an exact match before the newest entry
// whose key starts with it. allowed, if given, decides by the name of the
// repository that wrote an entry. An entry whose bytes nobody can deliver, which
// is when deliver fails with ErrNotFound, leaves its place to the next one.
func (s *Store) find(ctx context.Context, where string, args []any, key string, allowed func(repo string) bool, deliver func(digest string) error) (*api.CacheEntry, error) {
	var tried map[string]struct{}
	for _, match := range []struct {
		where string
		args  []any
	}{
		{" AND key = ?", []any{key}},
		{" AND key > ? AND key < ?", []any{key, key + string(utf8.MaxRune)}}, // starts with it
	} {
		matchWhere := where + match.where
		matchArgs := slices.Concat(args, match.args)
		var cur cacheCursor
		for {
			entries, next, more, err := s.newest(ctx, matchWhere, matchArgs, allowed, cur)
			if err != nil {
				return nil, err
			}
			for _, e := range entries {
				if _, seen := tried[e.Digest]; seen {
					continue
				}
				if err := deliver(e.Digest); !errors.Is(err, ErrNotFound) {
					return e, err
				}
				if tried == nil {
					tried = map[string]struct{}{}
				}
				tried[e.Digest] = struct{}{}
			}
			if !more {
				break
			}
			cur = next
		}
	}
	return nil, ErrNotFound
}

// newest returns up to a page of allowed entries starting strictly after cur
// in (created_at DESC, id DESC) order. It closes the DB cursor before returning
// so callers can run deliver lookups without holding an open result set.
func (s *Store) newest(ctx context.Context, where string, args []any, allowed func(repo string) bool, cur cacheCursor) ([]*api.CacheEntry, cacheCursor, bool, error) {
	var out []*api.CacheEntry
	for len(out) < maxTries {
		if err := ctx.Err(); err != nil {
			return nil, cur, false, err
		}
		queryWhere, queryArgs := where, args
		if cur.set {
			queryWhere += " AND (created_at < ? OR (created_at = ? AND id < ?))"
			queryArgs = append(slices.Clone(args), cur.created, cur.created, cur.id)
		}
		query := "SELECT " + entryColumns + " FROM cache_entries WHERE " + queryWhere + " ORDER BY created_at DESC, id DESC LIMIT " + strconv.Itoa(maxTries)
		rows, err := s.db.QueryContext(ctx, s.sql(query), queryArgs...)
		if err != nil {
			return nil, cur, false, err
		}
		scanned := 0
		for rows.Next() {
			scanned++
			if err := ctx.Err(); err != nil {
				rows.Close()
				return nil, cur, false, err
			}
			e, created, err := scanEntryRaw(rows)
			if err != nil {
				rows.Close()
				return nil, cur, false, err
			}
			cur = cacheCursor{created: created, id: e.ID, set: true}
			if allowed == nil || allowed(e.Repo) {
				out = append(out, e)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, cur, false, err
		}
		if scanned < maxTries {
			return out, cur, false, nil
		}
	}
	return out, cur, true, nil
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
	_, err := s.exec(ctx, s.sql("UPDATE cache_entries SET used_at = ? WHERE id = ?"), ms(now), e.ID)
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
		// Concurrent object PUTs share no reservation slot so an aborted later PUT
		// never deletes an earlier in-flight upload; CommitCache normalizes scope and
		// version back to empty strings so the last committed upload wins.
		concurrentObject := u.Replace && e.Kind == api.CacheObject
		uploadScope := e.Scope
		if concurrentObject {
			uploadScope = u.ID
		} else {
			old, whose := "DELETE FROM cache_uploads"+where, args
			if !u.Replace {
				// The same VM asks again when it did not get the first answer.
				old, whose = old+" AND instance_id = ?", append(args, u.Instance)
			}
			if _, err := q.ExecContext(ctx, s.sql(old), whose...); err != nil {
				return err
			}
		}
		var open int
		if err := q.QueryRowContext(ctx, s.sql("SELECT COUNT(*) FROM cache_uploads WHERE instance_id = ? AND agent_id = ?"), u.Instance, u.Agent).Scan(&open); err != nil {
			return err
		}
		if open >= maxUploads {
			return ErrUploads
		}
		_, err := q.ExecContext(ctx, s.sql("INSERT INTO cache_uploads (id, agent_id, instance_id, kind, repo_id, scope, key, version, repo, shared, meta, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"),
			u.ID, u.Agent, u.Instance, string(e.Kind), u.RepoID, uploadScope, e.Key, e.Version, e.Repo, u.Shared, string(meta), ms(u.Until))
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

type cacheCommitReceipt struct {
	Agent     string        `json:"agent"`
	Instance  string        `json:"instance"`
	Digest    string        `json:"digest"`
	Size      int64         `json:"size"`
	EntryID   int64         `json:"entry_id"`
	Kind      api.CacheKind `json:"kind"`
	ExpiresAt int64         `json:"expires_at"`
}

// CommitCache turns a reservation into an entry and records that the agent has
// the bytes. A reservation serves once, and only those who hold it. Retrying a
// committed upload with identical parameters returns the original entry ID and
// kind while its short-lived receipt remains valid.
func (s *Store) CommitCache(ctx context.Context, upload, instance, agent, digest string, size int64) (*api.CacheEntry, error) {
	e := &api.CacheEntry{Digest: digest, Size: size}
	err := s.tx(ctx, func(q querier) error {
		now := s.now()
		var repoID, shared, meta string
		// Deleting comes first, so that of two commits at the same moment one
		// finds nothing.
		err := q.QueryRowContext(ctx, s.sql(`DELETE FROM cache_uploads WHERE id = ? AND instance_id = ? AND agent_id = ? AND expires_at >= ?
			RETURNING kind, repo_id, scope, key, version, repo, shared, meta`), upload, instance, agent, ms(now)).
			Scan(&e.Kind, &repoID, &e.Scope, &e.Key, &e.Version, &e.Repo, &shared, &meta)
		if errors.Is(err, sql.ErrNoRows) {
			if upload != "" {
				var raw []byte
				if rErr := q.QueryRowContext(ctx, s.sql("SELECT value FROM kv WHERE id = ?"), cacheCommitPrefix+upload).Scan(&raw); rErr == nil {
					var r cacheCommitReceipt
					if json.Unmarshal(raw, &r) == nil && r.ExpiresAt >= ms(now) &&
						r.Agent == agent && r.Instance == instance && r.Digest == digest && r.Size == size {
						e.ID, e.Kind = r.EntryID, r.Kind
						return nil
					}
				} else if !errors.Is(rErr, sql.ErrNoRows) {
					return rErr
				}
			}
			return ErrNotFound
		}
		if err != nil {
			return s.wrap(err)
		}
		if e.Kind == api.CacheObject {
			e.Scope, e.Version = "", ""
		}
		if err := json.Unmarshal([]byte(meta), &e.Meta); err != nil {
			return err
		}
		e.CreatedAt = now.Truncate(time.Millisecond)
		e.UsedAt = e.CreatedAt
		if s.postgres {
			// Lock both lost entries sharing this digest and any existing entry
			// for this key together in id order, matching expireCachePG's ORDER BY id
			// locking so concurrent commits and expiry cannot deadlock.
			if _, err := q.ExecContext(ctx,
				`SELECT id FROM cache_entries
					WHERE (digest = $1 AND lost_since > 0)
						OR (kind = $2 AND repo_id = $3 AND scope = $4 AND version = $5 AND key = $6)
					ORDER BY id
					FOR NO KEY UPDATE`,
				digest, string(e.Kind), repoID, e.Scope, e.Version, e.Key); err != nil {
				return err
			}
		}
		if err := q.QueryRowContext(ctx, s.sql(`INSERT INTO cache_entries (kind, repo_id, scope, key, version, repo, shared, digest, size, meta, created_at, used_at, lost_since) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)
			ON CONFLICT (kind, repo_id, scope, version, key) DO UPDATE SET repo = excluded.repo, shared = excluded.shared, digest = excluded.digest,
				size = excluded.size, meta = excluded.meta, created_at = excluded.created_at, used_at = excluded.used_at, lost_since = 0
			RETURNING id`),
			string(e.Kind), repoID, e.Scope, e.Key, e.Version, e.Repo, shared, digest, size, meta, ms(e.CreatedAt), ms(e.UsedAt)).Scan(&e.ID); err != nil {
			return err
		}
		// New data goes to an SSD. Where that is wrong the inventory corrects it.
		if s.postgres {
			// Lock existing blob rows for this digest in (digest, agent_id) order,
			// matching expireCachePG and PutInventory so concurrent updates cannot
			// deadlock on cache_blobs.
			if _, err := q.ExecContext(ctx,
				"SELECT agent_id FROM cache_blobs WHERE digest = $1 ORDER BY agent_id FOR NO KEY UPDATE",
				digest); err != nil {
				return err
			}
		}
		if _, err := q.ExecContext(ctx, s.sql("INSERT INTO cache_blobs (digest, agent_id, tier, size, unused_since) VALUES (?, ?, 'ssd', ?, 0) ON CONFLICT (digest, agent_id) DO NOTHING"),
			digest, agent, size); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, s.sql("UPDATE cache_blobs SET unused_since = 0 WHERE digest = ? AND unused_since > 0"), digest); err != nil {
			return err
		}
		if upload != "" {
			receipt, err := json.Marshal(cacheCommitReceipt{
				Agent: agent, Instance: instance, Digest: digest, Size: size,
				EntryID: e.ID, Kind: e.Kind, ExpiresAt: ms(now.Add(cacheCommitReceiptTTL)),
			})
			if err != nil {
				return err
			}
			if _, err := q.ExecContext(ctx, s.sql("INSERT INTO kv (id, value) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET value = excluded.value"),
				cacheCommitPrefix+upload, receipt); err != nil {
				return err
			}
		}
		return nil
	})
	return e, err
}

// AbortCache gives a reservation back.
func (s *Store) AbortCache(ctx context.Context, upload, instance, agent string) error {
	_, err := s.exec(ctx, s.sql("DELETE FROM cache_uploads WHERE id = ? AND instance_id = ? AND agent_id = ?"), upload, instance, agent)
	return err
}

// AbortUploads drops the reservations of an instance that is gone.
func (s *Store) AbortUploads(ctx context.Context, instance string) error {
	_, err := s.exec(ctx, s.sql("DELETE FROM cache_uploads WHERE instance_id = ?"), instance)
	return err
}

type preparer interface {
	PrepareContext(ctx context.Context, query string) (*sql.Stmt, error)
}

func compareBlobDigest(a, b api.BlobState) int {
	return cmp.Compare(a.Digest, b.Digest)
}

// blobRange returns the WHERE predicate and arguments for an agent's digest
// range [from, to). In hexadecimal digits every database has the same order.
func blobRange(agent, from, to string) (string, []any) {
	where, args := "agent_id = ? AND digest >= ?", []any{agent, from}
	if to != "" {
		where, args = where+" AND digest < ?", append(args, to)
	}
	return where, args
}

// PutInventory records which blobs an agent has.
func (s *Store) PutInventory(ctx context.Context, agent string, in api.InventoryRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if in.Full {
		if len(in.Blobs) == 0 {
			return s.tx(ctx, func(q querier) error {
				where, args := blobRange(agent, in.From, in.To)
				if s.postgres {
					digests, err := queryStrings(ctx, q, s.sql("SELECT digest FROM cache_blobs WHERE "+where+" ORDER BY digest FOR UPDATE"), args...)
					if err != nil {
						return err
					}
					return s.deleteBlobs(ctx, q, agent, digests)
				}
				_, err := q.ExecContext(ctx, s.sql("DELETE FROM cache_blobs WHERE "+where), args...)
				return err
			})
		}
		// Deduplicate outside the transaction so the write lock and PostgreSQL
		// leader fence are not held while building the target map. Last entry wins.
		want := make(map[string]api.BlobState, len(in.Blobs))
		for _, b := range in.Blobs {
			want[b.Digest] = b
		}
		return s.tx(ctx, func(q querier) error {
			changed, removed, err := s.diffInventory(ctx, q, agent, in.From, in.To, want)
			if err != nil {
				return err
			}
			if len(changed) == 0 && len(removed) == 0 {
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if len(changed) > 1 {
				slices.SortFunc(changed, compareBlobDigest)
			}
			if len(removed) > 1 {
				slices.Sort(removed)
			}
			if s.postgres {
				if err := s.lockLostEntriesPG(ctx, q, changed); err != nil {
					return err
				}
				if err := s.lockBlobsPG(ctx, q, agent, mergeSortedDigests(changed, removed), len(removed) > 0); err != nil {
					return err
				}
			}
			if err := s.upsertBlobs(ctx, q, agent, changed); err != nil {
				return err
			}
			return s.deleteBlobs(ctx, q, agent, removed)
		})
	}
	blobs, removed := normalizeInventoryDelta(in.Blobs, in.Removed)
	return s.tx(ctx, func(q querier) error {
		if len(blobs) == 0 && len(removed) == 0 {
			return nil
		}
		if s.postgres {
			if err := s.lockLostEntriesPG(ctx, q, blobs); err != nil {
				return err
			}
			if err := s.lockBlobsPG(ctx, q, agent, mergeSortedDigests(blobs, removed), len(removed) > 0); err != nil {
				return err
			}
		}
		if err := s.upsertBlobs(ctx, q, agent, blobs); err != nil {
			return err
		}
		return s.deleteBlobs(ctx, q, agent, removed)
	})
}

// diffInventory streams an agent's current blobs in [from, to) and computes the
// minimal upsert and delete sets against want, consuming want in place.
func (s *Store) diffInventory(ctx context.Context, q querier, agent, from, to string, want map[string]api.BlobState) (changed []api.BlobState, removed []string, err error) {
	where, args := blobRange(agent, from, to)
	rows, err := q.QueryContext(ctx, s.sql("SELECT digest, tier, size FROM cache_blobs WHERE "+where), args...)
	if err != nil {
		return nil, nil, err
	}
	for i := 0; rows.Next(); i++ {
		if i&(inventoryCancelCheckEvery-1) == 0 {
			if err := ctx.Err(); err != nil {
				rows.Close()
				return nil, nil, err
			}
		}
		var b api.BlobState
		if err := rows.Scan(&b.Digest, &b.Tier, &b.Size); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if w, ok := want[b.Digest]; ok {
			delete(want, b.Digest)
			if w != b {
				changed = append(changed, w)
			}
		} else {
			removed = append(removed, b.Digest)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, nil, err
	}
	for _, w := range want {
		// Match previous known[b.Digest] != b behavior for an absent zero entry.
		if w != (api.BlobState{}) {
			changed = append(changed, w)
		}
	}
	return changed, removed, nil
}

// normalizeInventoryDelta deduplicates and sorts incremental inventory changes
// without mutating the caller's slices. Because deletes apply after upserts,
// digests present in both sets are only deleted; for duplicate blobs the last
// entry wins.
func normalizeInventoryDelta(inBlobs []api.BlobState, inRemoved []string) ([]api.BlobState, []string) {
	if len(inBlobs) == 0 && len(inRemoved) == 0 {
		return nil, nil
	}
	var removed []string
	var drop map[string]struct{}
	switch len(inRemoved) {
	case 0:
	case 1:
		removed = inRemoved
	default:
		drop = make(map[string]struct{}, len(inRemoved))
		removed = make([]string, 0, len(inRemoved))
		for _, d := range inRemoved {
			if _, dup := drop[d]; dup {
				continue
			}
			drop[d] = struct{}{}
			removed = append(removed, d)
		}
		if len(removed) > 1 {
			slices.Sort(removed)
		}
	}
	isRemoved := func(d string) bool {
		if len(removed) == 1 {
			return removed[0] == d
		}
		if drop != nil {
			_, ok := drop[d]
			return ok
		}
		return false
	}
	var blobs []api.BlobState
	switch len(inBlobs) {
	case 0:
	case 1:
		if !isRemoved(inBlobs[0].Digest) {
			blobs = inBlobs
		}
	default:
		byDigest := make(map[string]api.BlobState, len(inBlobs))
		for _, b := range inBlobs {
			if isRemoved(b.Digest) {
				continue
			}
			byDigest[b.Digest] = b
		}
		if len(byDigest) > 0 {
			blobs = make([]api.BlobState, 0, len(byDigest))
			for _, b := range byDigest {
				blobs = append(blobs, b)
			}
			if len(blobs) > 1 {
				slices.SortFunc(blobs, compareBlobDigest)
			}
		}
	}
	return blobs, removed
}

// lockLostEntriesPG serializes blob revival against ExpireCache's lost-entry
// deletion on PostgreSQL before locking any cache_blobs row. FOR KEY SHARE does
// not block UseCache or CommitCache non-key updates.
func (s *Store) lockLostEntriesPG(ctx context.Context, q querier, blobs []api.BlobState) error {
	if len(blobs) == 0 {
		return nil
	}
	allDigests := make([]string, len(blobs))
	for i, b := range blobs {
		allDigests[i] = b.Digest
	}
	_, err := q.ExecContext(ctx,
		"SELECT id FROM cache_entries WHERE digest = ANY($1::text[]) AND lost_since > 0 ORDER BY id FOR KEY SHARE",
		allDigests)
	return err
}

// mergeSortedDigests merges two sorted, disjoint digest slices into a single
// sorted slice so cache_blobs row locks are acquired in deterministic order
// across both upserts and deletes.
func mergeSortedDigests(blobs []api.BlobState, removed []string) []string {
	if len(blobs) == 0 {
		return removed
	}
	out := make([]string, 0, len(blobs)+len(removed))
	i, j := 0, 0
	for i < len(blobs) && j < len(removed) {
		switch c := cmp.Compare(blobs[i].Digest, removed[j]); {
		case c < 0:
			out = append(out, blobs[i].Digest)
			i++
		case c > 0:
			out = append(out, removed[j])
			j++
		default:
			out = append(out, removed[j])
			i++
			j++
		}
	}
	for ; i < len(blobs); i++ {
		out = append(out, blobs[i].Digest)
	}
	out = append(out, removed[j:]...)
	return out
}

// lockBlobsPG locks existing cache_blobs rows for agent in ascending digest
// order, matching expireCachePG and CommitCache.
func (s *Store) lockBlobsPG(ctx context.Context, q querier, agent string, digests []string, forUpdate bool) error {
	if len(digests) == 0 {
		return nil
	}
	query := "SELECT digest FROM cache_blobs WHERE agent_id = $1 AND digest = ANY($2::text[]) ORDER BY digest FOR NO KEY UPDATE"
	if forUpdate {
		query = "SELECT digest FROM cache_blobs WHERE agent_id = $1 AND digest = ANY($2::text[]) ORDER BY digest FOR UPDATE"
	}
	for len(digests) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(len(digests), pgInventoryBatch)
		chunk := digests[:n]
		digests = digests[n:]
		if _, err := q.ExecContext(ctx, query, agent, chunk); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) upsertBlobs(ctx context.Context, q querier, agent string, blobs []api.BlobState) error {
	if len(blobs) == 0 {
		return nil
	}
	if s.postgres {
		const pgUpsert = `INSERT INTO cache_blobs (digest, agent_id, tier, size, unused_since)
SELECT u.digest, $1, u.tier, u.size, 0
FROM unnest($2::text[], $3::text[], $4::bigint[]) AS u(digest, tier, size)
ORDER BY u.digest
ON CONFLICT (digest, agent_id) DO UPDATE SET tier = excluded.tier, size = excluded.size
WHERE cache_blobs.tier <> excluded.tier OR cache_blobs.size <> excluded.size`
		capN := min(len(blobs), pgInventoryBatch)
		digests := make([]string, 0, capN)
		tiers := make([]string, 0, capN)
		sizes := make([]int64, 0, capN)
		for len(blobs) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			n := min(len(blobs), pgInventoryBatch)
			chunk := blobs[:n]
			blobs = blobs[n:]
			digests, tiers, sizes = digests[:0], tiers[:0], sizes[:0]
			for _, b := range chunk {
				digests = append(digests, b.Digest)
				tiers = append(tiers, b.Tier)
				sizes = append(sizes, b.Size)
			}
			if _, err := q.ExecContext(ctx, pgUpsert, agent, digests, tiers, sizes); err != nil {
				return err
			}
		}
		return nil
	}
	var stmt *sql.Stmt
	if len(blobs) >= 2*sqliteInventoryUpsertBatch {
		if p, ok := q.(preparer); ok {
			var err error
			stmt, err = p.PrepareContext(ctx, blobUpsertSQL(sqliteInventoryUpsertBatch))
			if err != nil {
				return err
			}
			defer stmt.Close()
		}
	}
	args := make([]any, 0, min(len(blobs), sqliteInventoryUpsertBatch)*4)
	for len(blobs) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(len(blobs), sqliteInventoryUpsertBatch)
		chunk := blobs[:n]
		blobs = blobs[n:]
		args = args[:0]
		for _, b := range chunk {
			args = append(args, b.Digest, agent, b.Tier, b.Size)
		}
		var err error
		if n == sqliteInventoryUpsertBatch && stmt != nil {
			_, err = stmt.ExecContext(ctx, args...)
		} else {
			_, err = q.ExecContext(ctx, blobUpsertSQL(n), args...)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) deleteBlobs(ctx context.Context, q querier, agent string, removed []string) error {
	if len(removed) == 0 {
		return nil
	}
	if s.postgres {
		const pgDelete = "DELETE FROM cache_blobs WHERE agent_id = $1 AND digest = ANY($2::text[])"
		for len(removed) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			n := min(len(removed), pgInventoryBatch)
			chunk := removed[:n]
			removed = removed[n:]
			if _, err := q.ExecContext(ctx, pgDelete, agent, chunk); err != nil {
				return err
			}
		}
		return nil
	}
	var stmt *sql.Stmt
	if len(removed) >= 2*sqliteInventoryDeleteBatch {
		if p, ok := q.(preparer); ok {
			var err error
			stmt, err = p.PrepareContext(ctx, blobDeleteSQL(sqliteInventoryDeleteBatch))
			if err != nil {
				return err
			}
			defer stmt.Close()
		}
	}
	args := make([]any, 0, min(len(removed), sqliteInventoryDeleteBatch)+1)
	for len(removed) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(len(removed), sqliteInventoryDeleteBatch)
		chunk := removed[:n]
		removed = removed[n:]
		args = append(args[:0], agent)
		for _, d := range chunk {
			args = append(args, d)
		}
		var err error
		if n == sqliteInventoryDeleteBatch && stmt != nil {
			_, err = stmt.ExecContext(ctx, args...)
		} else {
			_, err = q.ExecContext(ctx, blobDeleteSQL(n), args...)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func blobUpsertSQL(n int) string {
	var b strings.Builder
	b.WriteString("INSERT INTO cache_blobs (digest, agent_id, tier, size, unused_since) VALUES ")
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString("(?, ?, ?, ?, 0)")
	}
	b.WriteString(" ON CONFLICT (digest, agent_id) DO UPDATE SET tier = excluded.tier, size = excluded.size WHERE cache_blobs.tier <> excluded.tier OR cache_blobs.size <> excluded.size")
	return b.String()
}

func blobDeleteSQL(n int) string {
	return "DELETE FROM cache_blobs WHERE agent_id = ? AND digest IN (" + marks(n) + ")"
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

// SharedOnlyBlobs returns up to limit live cache blobs (lost_since = 0) with
// MAX(size) in [0, maxSize] held by at least one agent in sharedAgents and zero
// agents in dedicatedAgents, newest used_at first.
func (s *Store) SharedOnlyBlobs(ctx context.Context, sharedAgents, dedicatedAgents []string, maxSize int64, limit int) ([]api.BlobState, error) {
	if limit <= 0 || maxSize < 0 {
		return nil, nil
	}
	shared := cleanAgentList(sharedAgents)
	if len(shared) == 0 {
		return nil, nil
	}
	dedicated := cleanAgentList(dedicatedAgents)
	args := make([]any, 0, len(shared)+len(dedicated)+2)
	var b strings.Builder
	b.WriteString(`SELECT e.digest, MAX(e.size) AS size, MAX(e.used_at) AS last_used FROM cache_entries e WHERE e.lost_since = 0 AND EXISTS (SELECT 1 FROM cache_blobs sb WHERE sb.digest = e.digest AND sb.agent_id IN (`)
	b.WriteString(marks(len(shared)))
	b.WriteString(`))`)
	for _, id := range shared {
		args = append(args, id)
	}
	if len(dedicated) > 0 {
		b.WriteString(` AND NOT EXISTS (SELECT 1 FROM cache_blobs db WHERE db.digest = e.digest AND db.agent_id IN (`)
		b.WriteString(marks(len(dedicated)))
		b.WriteString(`))`)
		for _, id := range dedicated {
			args = append(args, id)
		}
	}
	b.WriteString(` GROUP BY e.digest HAVING MAX(e.size) >= 0 AND MAX(e.size) <= ? ORDER BY last_used DESC, e.digest ASC LIMIT ?`)
	args = append(args, maxSize, limit)

	rows, err := s.db.QueryContext(ctx, s.sql(b.String()), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.BlobState
	for rows.Next() {
		var bs api.BlobState
		var lastUsed int64
		if err := rows.Scan(&bs.Digest, &bs.Size, &lastUsed); err != nil {
			return nil, err
		}
		out = append(out, bs)
	}
	return out, rows.Err()
}

func cleanAgentList(ids []string) []string {
	var out []string
	for _, id := range ids {
		if id != "" {
			out = append(out, id)
		}
	}
	if len(out) <= 1 {
		return out
	}
	slices.Sort(out)
	return slices.Compact(out)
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
	if s.postgres {
		return s.expireCachePG(ctx, now, before, maxBytes, maxEntries)
	}
	var total int64
	err = s.tx(ctx, func(q querier) error {
		for _, step := range []struct {
			query string
			args  []any
		}{
			{"DELETE FROM cache_entries WHERE used_at < ?", []any{ms(before)}},
			// An agent that is away keeps its blobs here, so lost ones were deleted.
			// Or their disk was not mounted when the agent looked: then they return.
			{"UPDATE cache_entries SET lost_since = 0 WHERE lost_since > 0 AND EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest)", nil},
			// Re-check blob absence here so a blob revived after the UPDATE above
			// cannot be deleted.
			{"DELETE FROM cache_entries WHERE lost_since > 0 AND lost_since <= ? AND NOT EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest)", []any{ms(now.Add(-time.Hour))}},
			{"UPDATE cache_entries SET lost_since = ? WHERE lost_since = 0 AND NOT EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest)", []any{ms(now)}},
			{`DELETE FROM cache_entries WHERE id IN (SELECT id FROM (
				SELECT id, SUM(size) OVER latest AS total, ROW_NUMBER() OVER latest AS n FROM cache_entries WINDOW latest AS (PARTITION BY repo_id ORDER BY used_at DESC, id DESC)
			) AS sums WHERE total > ? OR n > ?)`, []any{maxBytes, maxEntries}},
			{"UPDATE cache_blobs SET unused_since = ? WHERE unused_since = 0 AND NOT EXISTS (SELECT 1 FROM cache_entries e WHERE e.digest = cache_blobs.digest)", []any{ms(now)}},
			{"DELETE FROM cache_days WHERE day < ?", []any{now.UTC().Add(-90 * 24 * time.Hour).Format(time.DateOnly)}},
		} {
			if err := ctx.Err(); err != nil {
				return err
			}
			res, err := q.ExecContext(ctx, s.sql(step.query), step.args...)
			if err != nil {
				return err
			}
			if strings.HasPrefix(step.query, "DELETE FROM cache_entries") {
				n, err := res.RowsAffected()
				if err != nil {
					return err
				}
				total += n
			}
		}
		return s.pruneCommitReceipts(ctx, q, now)
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

type cacheEntryRow struct {
	id     int64
	repoID string
	size   int64
	usedAt int64
}

func pickEvictionIDs(entries []cacheEntryRow, maxBytes, maxEntries int64) []int64 {
	slices.SortFunc(entries, func(a, b cacheEntryRow) int {
		if c := cmp.Compare(b.usedAt, a.usedAt); c != 0 {
			return c
		}
		return cmp.Compare(b.id, a.id)
	})
	var totalBytes, count int64
	over := maxBytes < 0
	var victims []int64
	for _, e := range entries {
		count++
		if !over {
			if e.size > maxBytes-totalBytes {
				over = true
			} else {
				totalBytes += e.size
			}
		}
		if over || count > maxEntries {
			victims = append(victims, e.id)
		}
	}
	return victims
}

func queryInt64s(ctx context.Context, q querier, query string, args ...any) ([]int64, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func queryStrings(ctx context.Context, q querier, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func queryCandidateIDs(ctx context.Context, q querier, candidates []int64, query string, args ...any) ([]int64, error) {
	var out []int64
	for len(candidates) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n := min(len(candidates), pgInventoryBatch)
		chunk := candidates[:n]
		candidates = candidates[n:]
		ids, err := queryInt64s(ctx, q, query, append([]any{chunk}, args...)...)
		if err != nil {
			return nil, err
		}
		out = append(out, ids...)
	}
	return out, nil
}

// expireCachePG runs ExpireCache under PostgreSQL READ COMMITTED with a single
// global ORDER BY id lock pass across all cache_entries phases, deterministic
// (digest, agent_id) locking on cache_blobs, and fresh-snapshot revalidation so
// concurrent CommitCache, PutInventory, and same-ID refreshes cannot deadlock
// or be lost.
func (s *Store) expireCachePG(ctx context.Context, now, before time.Time, maxBytes, maxEntries int64) (int64, error) {
	var total int64
	err := s.txOpts(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(t querier) error {
		total = 0
		if _, err := t.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", int64(lockCacheExpire)); err != nil {
			return err
		}
		lostCutoff := ms(now.Add(-time.Hour))
		// Lock all candidate cache_entries rows across every phase up front in
		// global id order so later phases never acquire lower-id locks after an
		// earlier phase already holds higher-id locks (which would deadlock
		// against CommitCache or PutInventory).
		candidates, err := queryInt64s(ctx, t, `SELECT id FROM cache_entries
		WHERE used_at < $1
			OR (lost_since > 0 AND (lost_since <= $2 OR EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest)))
			OR (lost_since = 0 AND NOT EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest))
			OR repo_id IN (
				SELECT repo_id FROM cache_entries
				GROUP BY repo_id
				HAVING SUM(size) > $3 OR COUNT(*) > $4
			)
		ORDER BY id
		FOR UPDATE`, ms(before), lostCutoff, maxBytes, maxEntries)
		if err != nil {
			return err
		}

		// Phases 1-5 restrict selection and mutation strictly to the already
		// locked candidate IDs while re-evaluating predicates against a fresh
		// READ COMMITTED snapshot.
		if len(candidates) > 0 {
			expired, err := queryCandidateIDs(ctx, t, candidates, `SELECT id FROM cache_entries
			WHERE id = ANY($1::bigint[]) AND used_at < $2
			ORDER BY id
			FOR UPDATE`, ms(before))
			if err != nil {
				return err
			}
			for len(expired) > 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
				batch := min(len(expired), pgInventoryBatch)
				chunk := expired[:batch]
				expired = expired[batch:]
				res, err := t.ExecContext(ctx, "DELETE FROM cache_entries WHERE id = ANY($1::bigint[]) AND used_at < $2", chunk, ms(before))
				if err != nil {
					return err
				}
				n, err := res.RowsAffected()
				if err != nil {
					return err
				}
				total += n
			}

			if err := ctx.Err(); err != nil {
				return err
			}
			revived, err := queryCandidateIDs(ctx, t, candidates, `SELECT id FROM cache_entries
			WHERE id = ANY($1::bigint[]) AND lost_since > 0 AND EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest)
			ORDER BY id
			FOR UPDATE`)
			if err != nil {
				return err
			}
			for len(revived) > 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
				batch := min(len(revived), pgInventoryBatch)
				chunk := revived[:batch]
				revived = revived[batch:]
				if _, err := t.ExecContext(ctx, `UPDATE cache_entries SET lost_since = 0
				WHERE id = ANY($1::bigint[])
					AND lost_since > 0
					AND EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest)`, chunk); err != nil {
					return err
				}
			}

			if err := ctx.Err(); err != nil {
				return err
			}
			locked, err := queryCandidateIDs(ctx, t, candidates, `SELECT id FROM cache_entries
			WHERE id = ANY($1::bigint[])
				AND lost_since > 0 AND lost_since <= $2
				AND NOT EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest)
			ORDER BY id
			FOR UPDATE`, lostCutoff)
			if err != nil {
				return err
			}
			for len(locked) > 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
				batch := min(len(locked), pgInventoryBatch)
				chunk := locked[:batch]
				locked = locked[batch:]
				res, err := t.ExecContext(ctx, `DELETE FROM cache_entries
				WHERE id = ANY($1::bigint[])
					AND lost_since > 0 AND lost_since <= $2
					AND NOT EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest)`,
					chunk, lostCutoff)
				if err != nil {
					return err
				}
				deleted, err := res.RowsAffected()
				if err != nil {
					return err
				}
				total += deleted
				if deleted < int64(len(chunk)) {
					if _, err := t.ExecContext(ctx, `UPDATE cache_entries SET lost_since = 0
					WHERE id = ANY($1::bigint[])
						AND lost_since > 0
						AND EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest)`,
						chunk); err != nil {
						return err
					}
				}
			}

			if err := ctx.Err(); err != nil {
				return err
			}
			newlyLost, err := queryCandidateIDs(ctx, t, candidates, `SELECT id FROM cache_entries
			WHERE id = ANY($1::bigint[]) AND lost_since = 0 AND NOT EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest)
			ORDER BY id
			FOR UPDATE`)
			if err != nil {
				return err
			}
			for len(newlyLost) > 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
				batch := min(len(newlyLost), pgInventoryBatch)
				chunk := newlyLost[:batch]
				newlyLost = newlyLost[batch:]
				if _, err := t.ExecContext(ctx, `UPDATE cache_entries SET lost_since = $2
				WHERE id = ANY($1::bigint[])
					AND lost_since = 0
					AND NOT EXISTS (SELECT 1 FROM cache_blobs b WHERE b.digest = cache_entries.digest)`, chunk, ms(now)); err != nil {
					return err
				}
			}

			// Phase 5 recomputes eviction victims strictly from the surviving locked
			// candidates using post-lock committed values so no new row locks are
			// acquired after Phase 1 and a concurrent same-ID refresh (UseCache or
			// CommitCache) is never deleted using a stale rank.
			if err := ctx.Err(); err != nil {
				return err
			}
			byRepo := make(map[string][]cacheEntryRow)
			var repos []string
			remaining := candidates
			for len(remaining) > 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
				n := min(len(remaining), pgInventoryBatch)
				chunk := remaining[:n]
				remaining = remaining[n:]
				rows, err := t.QueryContext(ctx, `SELECT id, repo_id, size, used_at FROM cache_entries
				WHERE id = ANY($1::bigint[])
				ORDER BY id`, chunk)
				if err != nil {
					return err
				}
				for rows.Next() {
					var e cacheEntryRow
					if err := rows.Scan(&e.id, &e.repoID, &e.size, &e.usedAt); err != nil {
						rows.Close()
						return err
					}
					if _, ok := byRepo[e.repoID]; !ok {
						repos = append(repos, e.repoID)
					}
					byRepo[e.repoID] = append(byRepo[e.repoID], e)
				}
				err = rows.Err()
				rows.Close()
				if err != nil {
					return err
				}
			}
			slices.Sort(repos)
			var victims []int64
			for _, repoID := range repos {
				victims = append(victims, pickEvictionIDs(byRepo[repoID], maxBytes, maxEntries)...)
			}
			if len(victims) > 1 {
				slices.Sort(victims)
			}
			for len(victims) > 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
				batch := min(len(victims), pgInventoryBatch)
				chunk := victims[:batch]
				victims = victims[batch:]
				res, err := t.ExecContext(ctx, "DELETE FROM cache_entries WHERE id = ANY($1::bigint[])", chunk)
				if err != nil {
					return err
				}
				deleted, err := res.RowsAffected()
				if err != nil {
					return err
				}
				total += deleted
			}
		}

		// Lock unused blob rows in deterministic (digest, agent_id) order before
		// updating so concurrent CommitCache and PutInventory cannot deadlock on
		// cache_blobs, then re-check unused_since and NOT EXISTS on a fresh
		// READ COMMITTED snapshot.
		if err := ctx.Err(); err != nil {
			return err
		}
		type blobKey struct {
			digest string
			agent  string
		}
		blobRows, err := t.QueryContext(ctx, `SELECT digest, agent_id FROM cache_blobs
		WHERE unused_since = 0
			AND NOT EXISTS (SELECT 1 FROM cache_entries e WHERE e.digest = cache_blobs.digest)
		ORDER BY digest, agent_id
		FOR NO KEY UPDATE`)
		if err != nil {
			return err
		}
		var unused []blobKey
		for blobRows.Next() {
			if err := ctx.Err(); err != nil {
				blobRows.Close()
				return err
			}
			var k blobKey
			if err := blobRows.Scan(&k.digest, &k.agent); err != nil {
				blobRows.Close()
				return err
			}
			unused = append(unused, k)
		}
		err = blobRows.Err()
		blobRows.Close()
		if err != nil {
			return err
		}
		if len(unused) > 0 {
			capN := min(len(unused), pgInventoryBatch)
			digests := make([]string, 0, capN)
			agents := make([]string, 0, capN)
			nowMS := ms(now)
			for len(unused) > 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
				n := min(len(unused), pgInventoryBatch)
				chunk := unused[:n]
				unused = unused[n:]
				digests, agents = digests[:0], agents[:0]
				for _, k := range chunk {
					digests = append(digests, k.digest)
					agents = append(agents, k.agent)
				}
				if _, err := t.ExecContext(ctx, `UPDATE cache_blobs b SET unused_since = $1
				FROM unnest($2::text[], $3::text[]) AS u(digest, agent_id)
				WHERE b.digest = u.digest AND b.agent_id = u.agent_id
					AND b.unused_since = 0
					AND NOT EXISTS (SELECT 1 FROM cache_entries e WHERE e.digest = b.digest)`,
					nowMS, digests, agents); err != nil {
					return err
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, "DELETE FROM cache_days WHERE day < $1", now.UTC().Add(-90*24*time.Hour).Format(time.DateOnly)); err != nil {
			return err
		}
		return s.pruneCommitReceipts(ctx, t, now)
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

func (s *Store) pruneCommitReceipts(ctx context.Context, q querier, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cutoff := ms(now)
	rows, err := q.QueryContext(ctx, s.sql("SELECT id, value FROM kv WHERE id LIKE ?"), cacheCommitPrefix+"%")
	if err != nil {
		return err
	}
	var expired []string
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			rows.Close()
			return err
		}
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		var r cacheCommitReceipt
		if json.Unmarshal(raw, &r) != nil || r.ExpiresAt < cutoff {
			expired = append(expired, id)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(expired) == 0 {
		return err
	}
	if s.postgres {
		for len(expired) > 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			n := min(len(expired), pgInventoryBatch)
			chunk := expired[:n]
			expired = expired[n:]
			if _, err := q.ExecContext(ctx, "DELETE FROM kv WHERE id = ANY($1::text[])", chunk); err != nil {
				return err
			}
		}
		return nil
	}
	for len(expired) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(len(expired), sqliteInventoryDeleteBatch)
		chunk := expired[:n]
		expired = expired[n:]
		args := make([]any, n)
		for i, id := range chunk {
			args[i] = id
		}
		if _, err := q.ExecContext(ctx, "DELETE FROM kv WHERE id IN ("+marks(n)+")", args...); err != nil {
			return err
		}
	}
	return nil
}

// PurgeCache deletes entries of a repository, or of all if repo is empty, and of
// one key prefix if given.
func (s *Store) PurgeCache(ctx context.Context, repo, keyPrefix string) (int64, error) {
	res, err := s.exec(ctx, s.sql("DELETE FROM cache_entries WHERE (repo = ? OR ? = '') AND substr(key, 1, ?) = ?"), repo, repo, utf8.RuneCountInString(keyPrefix), keyPrefix)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// CacheEntries lists a repository's entries, most recently used first,
// optionally restricted to keys starting with prefix (byte-exact comparison).
func (s *Store) CacheEntries(ctx context.Context, repo, prefix string, limit int) ([]*api.CacheEntry, error) {
	where := "repo = ?"
	args := []any{repo}
	if prefix != "" {
		where += " AND substr(key, 1, ?) = ?"
		args = append(args, utf8.RuneCountInString(prefix), prefix)
	}
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, s.sql("SELECT "+entryColumns+" FROM cache_entries WHERE "+where+" ORDER BY used_at DESC, id DESC LIMIT ?"), args...)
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

// CountCache adds lookups to the current UTC day of each repository.
func (s *Store) CountCache(ctx context.Context, repos map[string]CacheCount) error {
	if len(repos) == 0 {
		return nil
	}
	day := s.now().UTC().Format(time.DateOnly)
	return s.CountCacheByDay(ctx, map[string]map[string]CacheCount{day: repos})
}

// CountCacheByDay adds lookups to the specified UTC days of each repository.
func (s *Store) CountCacheByDay(ctx context.Context, days map[string]map[string]CacheCount) error {
	return s.tx(ctx, func(q querier) error {
		for day, repos := range days {
			for repo, n := range repos {
				if _, err := q.ExecContext(ctx, s.sql(`INSERT INTO cache_days (day, repo, hits, misses) VALUES (?, ?, ?, ?)
					ON CONFLICT (day, repo) DO UPDATE SET hits = cache_days.hits + excluded.hits, misses = cache_days.misses + excluded.misses`),
					day, repo, n.Hits, n.Misses); err != nil {
					return err
				}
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
		s.now().UTC().Add(-time.Duration(days)*24*time.Hour).Format(time.DateOnly)).Scan(&out.Hits, &out.Misses)
	return out, err
}

func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?, ", n), ", ") }
