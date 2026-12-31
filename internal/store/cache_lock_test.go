package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

type cacheLockRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *cacheLockRows) Columns() []string { return r.cols }
func (r *cacheLockRows) Close() error      { return nil }
func (r *cacheLockRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

type recordedQuery struct {
	query string
	args  []driver.Value
}

type recordingLockConn struct {
	log      *[]recordedQuery
	rowsFn   func(query string, args []driver.Value) driver.Rows
	execFunc func(query string, args []driver.Value) (driver.Result, error)
}

func (c *recordingLockConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *recordingLockConn) Close() error                        { return nil }
func (c *recordingLockConn) Begin() (driver.Tx, error)           { return &queryLogTx{}, nil }
func (c *recordingLockConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &queryLogTx{}, nil
}
func (c *recordingLockConn) CheckNamedValue(*driver.NamedValue) error { return nil }
func (c *recordingLockConn) record(query string, nvals []driver.NamedValue) []driver.Value {
	args := make([]driver.Value, len(nvals))
	for i, v := range nvals {
		args[i] = v.Value
	}
	*c.log = append(*c.log, recordedQuery{query: query, args: args})
	return args
}
func (c *recordingLockConn) ExecContext(_ context.Context, query string, nvals []driver.NamedValue) (driver.Result, error) {
	args := c.record(query, nvals)
	if c.execFunc != nil {
		return c.execFunc(query, args)
	}
	return driver.RowsAffected(1), nil
}
func (c *recordingLockConn) QueryContext(_ context.Context, query string, nvals []driver.NamedValue) (driver.Rows, error) {
	args := c.record(query, nvals)
	if c.rowsFn != nil {
		return c.rowsFn(query, args), nil
	}
	return &stubRows{}, nil
}

func TestExpireCachePGCrossPhaseLockContract(t *testing.T) {
	var log []recordedQuery
	failAtBlobUpdate := false
	db := sql.OpenDB(connectorFunc(func(context.Context) (driver.Conn, error) {
		return &recordingLockConn{
			log: &log,
			rowsFn: func(q string, _ []driver.Value) driver.Rows {
				switch {
				case strings.Contains(q, "HAVING SUM(size)"):
					return &cacheLockRows{cols: []string{"id"}, data: [][]driver.Value{{int64(1)}, {int64(2)}, {int64(3)}}}
				case strings.Contains(q, "used_at < $2") && strings.Contains(q, "FOR UPDATE"):
					return &cacheLockRows{cols: []string{"id"}, data: [][]driver.Value{{int64(3)}}}
				case strings.Contains(q, "SELECT id, repo_id, size, used_at"):
					return &cacheLockRows{
						cols: []string{"id", "repo_id", "size", "used_at"},
						data: [][]driver.Value{
							{int64(1), "r1", int64(40), int64(100)},
							{int64(2), "r1", int64(40), int64(200)},
						},
					}
				case strings.Contains(q, "FROM cache_blobs") && strings.Contains(q, "FOR NO KEY UPDATE"):
					return &cacheLockRows{
						cols: []string{"digest", "agent_id"},
						data: [][]driver.Value{{"d-a", "agt-1"}, {"d-z", "agt-2"}},
					}
				default:
					return &stubRows{}
				}
			},
			execFunc: func(q string, _ []driver.Value) (driver.Result, error) {
				if failAtBlobUpdate && strings.HasPrefix(q, "UPDATE cache_blobs") {
					return nil, errors.New("injected failure after deletes")
				}
				return driver.RowsAffected(1), nil
			},
		}, nil
	}))
	defer db.Close()

	now := time.Unix(10000, 0).UTC()
	s := &Store{db: db, postgres: true, now: func() time.Time { return now }}
	dropped, err := s.expireCachePG(t.Context(), now, now.Add(-time.Hour), 50, 10)
	if err != nil {
		t.Fatalf("expireCachePG = %v", err)
	}
	if dropped != 2 {
		t.Fatalf("dropped = %d, want 2 (id 3 expired + id 1 evicted)", dropped)
	}

	var upfrontIdx, blobLockIdx, blobUpdateIdx int = -1, -1, -1
	var entryLocks int
	for i, r := range log {
		q := r.query
		if (strings.HasPrefix(q, "DELETE FROM cache_entries") || strings.HasPrefix(q, "UPDATE cache_entries")) &&
			(upfrontIdx < 0 || !strings.Contains(q, "id = ANY($1::bigint[])")) {
			t.Fatalf("mutation outside locked cache entries: %s", q)
		}
		if strings.Contains(q, "HAVING SUM(size)") && strings.Contains(q, "ORDER BY id") && strings.Contains(q, "FOR UPDATE") {
			upfrontIdx = i
		}
		if strings.Contains(q, "FROM cache_entries") && strings.Contains(q, "FOR UPDATE") {
			entryLocks++
			if !strings.Contains(q, "ORDER BY id") {
				t.Fatalf("cache_entries FOR UPDATE missing ORDER BY id: %s", q)
			}
			if upfrontIdx >= 0 && i > upfrontIdx && !strings.Contains(q, "id = ANY($1::bigint[])") {
				t.Fatalf("phase query after upfront lock not restricted to locked candidates: %s", q)
			}
		}
		if strings.Contains(q, "FROM cache_entries") && strings.Contains(q, "repo_id, size, used_at") {
			if upfrontIdx < 0 || !strings.Contains(q, "id = ANY($1::bigint[])") || strings.Contains(q, "FOR UPDATE") {
				t.Fatalf("phase 5 re-read must use already locked candidates without new locks: %s", q)
			}
		}
		if strings.Contains(q, "FROM cache_blobs") && strings.Contains(q, "ORDER BY digest, agent_id") && strings.Contains(q, "FOR NO KEY UPDATE") {
			blobLockIdx = i
		}
		if strings.HasPrefix(q, "UPDATE cache_blobs") {
			blobUpdateIdx = i
			if !strings.Contains(q, "unnest($2::text[], $3::text[])") || !strings.Contains(q, "NOT EXISTS") {
				t.Fatalf("unexpected cache_blobs update: %s", q)
			}
		}
	}
	if upfrontIdx < 0 {
		t.Fatal("missing upfront cross-phase cache_entries lock query")
	}
	if entryLocks < 5 {
		t.Fatalf("entryLocks = %d, want >= 5 (1 upfront + 4 phase re-queries)", entryLocks)
	}
	if blobLockIdx < 0 || blobUpdateIdx < 0 || blobLockIdx >= blobUpdateIdx {
		t.Fatalf("expected cache_blobs ORDER BY digest, agent_id FOR NO KEY UPDATE before UPDATE (lock=%d, update=%d)", blobLockIdx, blobUpdateIdx)
	}

	// Verify dropped count is 0 on rollback/failure after entry deletions.
	failAtBlobUpdate = true
	log = nil
	dropped, err = s.expireCachePG(t.Context(), now, now.Add(-time.Hour), 50, 10)
	if err == nil {
		t.Fatal("expected injected error")
	}
	if dropped != 0 {
		t.Fatalf("dropped on error = %d, want 0", dropped)
	}
}

func TestCommitCacheAndPutInventoryPGLockContract(t *testing.T) {
	t.Run("commit_cache_locks_entries_then_blobs", func(t *testing.T) {
		var log []recordedQuery
		db := sql.OpenDB(connectorFunc(func(context.Context) (driver.Conn, error) {
			return &recordingLockConn{
				log: &log,
				rowsFn: func(q string, _ []driver.Value) driver.Rows {
					if strings.HasPrefix(q, "DELETE FROM cache_uploads") {
						return &cacheLockRows{
							cols: []string{"kind", "repo_id", "scope", "key", "version", "repo", "shared", "meta"},
							data: [][]driver.Value{{"actions", "1", "refs/heads/main", "k", "v", "r/1", "", "{}"}},
						}
					}
					if strings.HasPrefix(q, "INSERT INTO cache_entries") {
						return &cacheLockRows{cols: []string{"id"}, data: [][]driver.Value{{int64(7)}}}
					}
					return &stubRows{}
				},
			}, nil
		}))
		defer db.Close()

		now := time.Unix(10000, 0).UTC()
		s := &Store{db: db, postgres: true, now: func() time.Time { return now }}
		if _, err := s.CommitCache(t.Context(), "u1", "ins", "agt-z", "d-1", 10); err != nil {
			t.Fatalf("CommitCache = %v", err)
		}

		entryLock, entryInsert, blobLock, blobInsert, blobUpdate := -1, -1, -1, -1, -1
		for i, r := range log {
			q := r.query
			switch {
			case strings.Contains(q, "FROM cache_entries") && strings.Contains(q, "ORDER BY id") && strings.Contains(q, "FOR NO KEY UPDATE"):
				entryLock = i
			case strings.HasPrefix(q, "INSERT INTO cache_entries"):
				entryInsert = i
			case strings.Contains(q, "FROM cache_blobs") && strings.Contains(q, "ORDER BY agent_id") && strings.Contains(q, "FOR NO KEY UPDATE"):
				blobLock = i
			case strings.HasPrefix(q, "INSERT INTO cache_blobs"):
				blobInsert = i
			case strings.HasPrefix(q, "UPDATE cache_blobs"):
				blobUpdate = i
			}
		}
		if !(entryLock >= 0 && entryLock < entryInsert && entryInsert < blobLock && blobLock < blobInsert && blobInsert < blobUpdate) {
			t.Fatalf("unexpected lock/write order: entryLock=%d entryInsert=%d blobLock=%d blobInsert=%d blobUpdate=%d",
				entryLock, entryInsert, blobLock, blobInsert, blobUpdate)
		}
	})

	t.Run("put_inventory_delta_locks_entries_then_merged_blobs", func(t *testing.T) {
		var log []recordedQuery
		db := sql.OpenDB(connectorFunc(func(context.Context) (driver.Conn, error) {
			return &recordingLockConn{log: &log}, nil
		}))
		defer db.Close()

		s := &Store{db: db, postgres: true, now: func() time.Time { return time.Now().UTC() }}
		err := s.PutInventory(t.Context(), "agt", api.InventoryRequest{
			Blobs:   []api.BlobState{{Digest: "d-c", Tier: "ssd", Size: 10}, {Digest: "d-a", Tier: "ssd", Size: 10}},
			Removed: []string{"d-b", "d-d"},
		})
		if err != nil {
			t.Fatalf("PutInventory = %v", err)
		}

		entryLock, blobLock, blobUpsert, blobDelete := -1, -1, -1, -1
		for i, r := range log {
			q := r.query
			switch {
			case strings.Contains(q, "FROM cache_entries") && strings.Contains(q, "ORDER BY id") && strings.Contains(q, "FOR KEY SHARE"):
				entryLock = i
			case strings.Contains(q, "FROM cache_blobs") && strings.Contains(q, "ORDER BY digest FOR UPDATE"):
				blobLock = i
			case strings.HasPrefix(q, "INSERT INTO cache_blobs"):
				blobUpsert = i
				if !strings.Contains(q, "ORDER BY u.digest") {
					t.Fatalf("PG blob upsert missing ORDER BY u.digest: %s", q)
				}
			case strings.HasPrefix(q, "DELETE FROM cache_blobs"):
				blobDelete = i
			}
		}
		if !(entryLock >= 0 && entryLock < blobLock && blobLock < blobUpsert && blobUpsert < blobDelete) {
			t.Fatalf("unexpected PutInventory order: entryLock=%d blobLock=%d blobUpsert=%d blobDelete=%d",
				entryLock, blobLock, blobUpsert, blobDelete)
		}
	})

	t.Run("put_inventory_full_empty_locks_range_before_delete", func(t *testing.T) {
		var log []recordedQuery
		db := sql.OpenDB(connectorFunc(func(context.Context) (driver.Conn, error) {
			return &recordingLockConn{
				log: &log,
				rowsFn: func(q string, _ []driver.Value) driver.Rows {
					if strings.Contains(q, "FROM cache_blobs") && strings.Contains(q, "FOR UPDATE") {
						return &cacheLockRows{cols: []string{"digest"}, data: [][]driver.Value{{"d-1"}, {"d-2"}}}
					}
					return &stubRows{}
				},
			}, nil
		}))
		defer db.Close()

		s := &Store{db: db, postgres: true, now: func() time.Time { return time.Now().UTC() }}
		if err := s.PutInventory(t.Context(), "agt", api.InventoryRequest{Full: true, From: "d-0", To: "d-9"}); err != nil {
			t.Fatalf("PutInventory(full empty) = %v", err)
		}
		if len(log) != 2 ||
			!strings.Contains(log[0].query, "ORDER BY digest FOR UPDATE") ||
			!strings.HasPrefix(log[1].query, "DELETE FROM cache_blobs WHERE agent_id = $1 AND digest = ANY($2::text[])") {
			t.Fatalf("unexpected queries: %+v", log)
		}
	})
}

func TestMergeSortedDigests(t *testing.T) {
	blobs := []api.BlobState{{Digest: "a"}, {Digest: "c"}, {Digest: "e"}}
	removed := []string{"b", "d", "f"}
	got := mergeSortedDigests(blobs, removed)
	want := []string{"a", "b", "c", "d", "e", "f"}
	if !slices.Equal(got, want) {
		t.Fatalf("mergeSortedDigests = %v, want %v", got, want)
	}
	if got := mergeSortedDigests(nil, removed); !slices.Equal(got, removed) {
		t.Fatalf("nil blobs = %v, want %v", got, removed)
	}
	if got := mergeSortedDigests(blobs, nil); !slices.Equal(got, []string{"a", "c", "e"}) {
		t.Fatalf("nil removed = %v, want [a c e]", got)
	}
}
