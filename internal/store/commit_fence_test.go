package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

type leadStubConn struct{ stubCommitConn }

func (c *leadStubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &stubCommitTx{d: c.d}, nil
}
func (c *leadStubConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "FOR SHARE") {
		return &leadStubRows{}, nil
	}
	return &stubRows{}, nil
}

type leadStubRows struct{ done bool }

func (r *leadStubRows) Columns() []string { return []string{"ok"} }
func (r *leadStubRows) Close() error      { return nil }
func (r *leadStubRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = int64(1)
	return nil
}

func TestCommitErrorLosesLeadershipAndPreservesError(t *testing.T) {
	paths := []struct {
		name string
		run  func(ctx context.Context, s *Store) error
	}{
		{
			name: "tx",
			run: func(ctx context.Context, s *Store) error {
				return s.ClaimInstance(ctx,
					&Instance{ID: "ins-warm", Purpose: api.PurposeGitHub, ScaleSetID: "A"},
					&Instance{ID: "ins-pending", State: api.InstanceGone},
				)
			},
		},
		{
			name: "audit_tx",
			run: func(ctx context.Context, s *Store) error {
				return s.DropAudit(ctx, 10)
			},
		},
		{
			name: "expire_cache_pg",
			run: func(ctx context.Context, s *Store) error {
				_, err := s.expireCachePG(ctx, time.Now().UTC(), time.Now().UTC().Add(-time.Hour), 1024, 10)
				return err
			},
		},
	}

	for _, p := range paths {
		for _, tc := range []struct {
			name      string
			commitErr error
		}{
			{"eof_after_commit", io.ErrUnexpectedEOF},
			{"connection_lost_during_commit", driver.ErrBadConn},
			{"canceled_during_commit", context.Canceled},
		} {
			t.Run(p.name+"/"+tc.name, func(t *testing.T) {
				d := &stubCommitDriver{commitErr: tc.commitErr}
				db := sql.OpenDB(connectorFunc(func(context.Context) (driver.Conn, error) {
					return &leadStubConn{stubCommitConn{d: d}}, nil
				}))
				defer db.Close()

				ls := &leadState{token: []byte("tok"), gone: make(chan struct{})}
				s := &Store{db: db, postgres: true, now: func() time.Time { return time.Now().UTC() }}
				s.lead.Store(ls)

				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				if tc.commitErr == context.Canceled {
					d.onCommit = func() { cancel(api.ErrNotLeader) }
				}

				err := p.run(ctx, s)
				if !errors.Is(err, ErrCommitUncertain) || !errors.Is(err, tc.commitErr) {
					t.Fatalf("%s = %v, want ErrCommitUncertain wrapping %v", p.name, err, tc.commitErr)
				}
				var u interface{ Uncertain() bool }
				if !errors.As(err, &u) || !u.Uncertain() {
					t.Fatalf("error does not mark Uncertain()=true: %v", err)
				}
				select {
				case <-ls.gone:
				default:
					t.Fatal("leader loss channel was not closed on commit error")
				}
				if got := s.CheckLead(t.Context()); !errors.Is(got, ErrNotLeader) {
					t.Fatalf("CheckLead after commit error = %v, want ErrNotLeader", got)
				}
				if got := s.Set(t.Context(), "paused", []byte("{}")); !errors.Is(got, ErrNotLeader) {
					t.Fatalf("subsequent Set after commit error = %v, want ErrNotLeader", got)
				}
				if got := d.commitCalls.Load(); got != 1 {
					t.Fatalf("commitCalls = %d, want 1", got)
				}
			})
		}
	}

	t.Run("cancel_before_commit_keeps_leadership", func(t *testing.T) {
		d := &stubCommitDriver{}
		db := sql.OpenDB(connectorFunc(func(context.Context) (driver.Conn, error) {
			return &leadStubConn{stubCommitConn{d: d}}, nil
		}))
		defer db.Close()

		ls := &leadState{token: []byte("tok"), gone: make(chan struct{})}
		s := &Store{db: db, postgres: true, now: func() time.Time { return time.Now().UTC() }}
		s.lead.Store(ls)

		ctx, cancel := context.WithCancelCause(t.Context())
		err := s.tx(ctx, func(querier) error {
			cancel(api.ErrNotLeader)
			return nil
		})
		if errors.Is(err, ErrCommitUncertain) || !errors.Is(err, context.Canceled) {
			t.Fatalf("tx = %v, want plain context.Canceled", err)
		}
		select {
		case <-ls.gone:
			t.Fatal("leader loss channel must not close on cancel before commit")
		default:
		}
		if s.lead.Load().lost {
			t.Fatal("lead state must not be marked lost on cancel before commit")
		}
		if d.commitCalls.Load() != 0 || d.rollbackCall.Load() != 1 {
			t.Fatalf("commitCalls=%d rollbackCalls=%d, want 0 and 1", d.commitCalls.Load(), d.rollbackCall.Load())
		}
	})

	t.Run("caller_cancel_during_commit_detached_and_keeps_leadership", func(t *testing.T) {
		d := &stubCommitDriver{}
		var seenCtxErr error
		db := sql.OpenDB(connectorFunc(func(context.Context) (driver.Conn, error) {
			return &ctxCapturingConn{stubCommitConn: stubCommitConn{d: d}, onCommit: func(txCtx context.Context) error {
				seenCtxErr = txCtx.Err()
				return nil
			}}, nil
		}))
		defer db.Close()

		ls := &leadState{token: []byte("tok"), gone: make(chan struct{})}
		s := &Store{db: db, postgres: true, now: func() time.Time { return time.Now().UTC() }}
		s.lead.Store(ls)

		ctx, cancel := context.WithCancel(t.Context())
		d.onCommit = func() { cancel() }
		err := s.tx(ctx, func(querier) error { return nil })
		if err != nil {
			t.Fatalf("tx = %v, want nil when caller canceled after commit began", err)
		}
		if seenCtxErr != nil {
			t.Fatalf("txCtx.Err() during Commit = %v, want nil (detached from caller ctx)", seenCtxErr)
		}
		select {
		case <-ls.gone:
			t.Fatal("leader loss channel must not close when caller cancels during commit")
		default:
		}
	})

	t.Run("stalled_commit_times_out_and_loses_leadership", func(t *testing.T) {
		prev := commitTimeout
		commitTimeout = 30 * time.Millisecond
		t.Cleanup(func() { commitTimeout = prev })

		d := &stubCommitDriver{}
		db := sql.OpenDB(connectorFunc(func(context.Context) (driver.Conn, error) {
			return &ctxCapturingConn{stubCommitConn: stubCommitConn{d: d}, onCommit: func(txCtx context.Context) error {
				<-txCtx.Done()
				return txCtx.Err()
			}}, nil
		}))
		defer db.Close()

		ls := &leadState{token: []byte("tok"), gone: make(chan struct{})}
		s := &Store{db: db, postgres: true, now: func() time.Time { return time.Now().UTC() }}
		s.lead.Store(ls)

		err := s.tx(t.Context(), func(querier) error { return nil })
		if !errors.Is(err, ErrCommitUncertain) {
			t.Fatalf("tx = %v, want ErrCommitUncertain on commit timeout", err)
		}
		select {
		case <-ls.gone:
		default:
			t.Fatal("leader loss channel was not closed on commit timeout")
		}
		if got := s.CheckLead(t.Context()); !errors.Is(got, ErrNotLeader) {
			t.Fatalf("CheckLead = %v, want ErrNotLeader", got)
		}
	})
}

type ctxCapturingConn struct {
	stubCommitConn
	onCommit func(txCtx context.Context) error
}

func (c *ctxCapturingConn) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	return &ctxCapturingTx{d: c.d, txCtx: ctx, onCommit: c.onCommit}, nil
}

func (c *ctxCapturingConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &leadStubRows{}, nil
}

type ctxCapturingTx struct {
	d        *stubCommitDriver
	txCtx    context.Context
	onCommit func(txCtx context.Context) error
}

func (t *ctxCapturingTx) Commit() error {
	t.d.commitCalls.Add(1)
	t.d.mu.Lock()
	fn := t.d.onCommit
	t.d.mu.Unlock()
	if fn != nil {
		fn()
	}
	if t.onCommit != nil {
		return t.onCommit(t.txCtx)
	}
	return nil
}

func (t *ctxCapturingTx) Rollback() error {
	t.d.rollbackCall.Add(1)
	return nil
}

func TestRolledBackTransactionReportsCallerCancellation(t *testing.T) {
	d := &stubCommitDriver{}
	db := sql.OpenDB(connectorFunc(func(context.Context) (driver.Conn, error) {
		return &leadStubConn{stubCommitConn{d: d}}, nil
	}))
	defer db.Close()
	s := &Store{db: db}
	for _, failure := range []error{sql.ErrTxDone, driver.ErrBadConn} {
		ctx, cancel := context.WithCancelCause(t.Context())
		err := s.tx(ctx, func(querier) error {
			cancel(api.ErrNotLeader)
			return failure
		})
		cancel(nil)
		if !errors.Is(err, context.Canceled) || errors.Is(err, ErrCommitUncertain) || d.commitCalls.Load() != 0 {
			t.Fatalf("rolled back transaction with %v: err=%v commits=%d", failure, err, d.commitCalls.Load())
		}
		if got := s.tx(t.Context(), func(querier) error { return failure }); !errors.Is(got, failure) {
			t.Fatalf("live request lost the database error: %v", got)
		}
	}
}

type queryLogConn struct {
	queries  *[]string
	rowsFn   func(query string) driver.Rows
	execFunc func(query string) (driver.Result, error)
}

func (c *queryLogConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *queryLogConn) Close() error                        { return nil }
func (c *queryLogConn) Begin() (driver.Tx, error)           { return &queryLogTx{}, nil }
func (c *queryLogConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &queryLogTx{}, nil
}
func (c *queryLogConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	*c.queries = append(*c.queries, query)
	if c.execFunc != nil {
		return c.execFunc(query)
	}
	return driver.RowsAffected(1), nil
}
func (c *queryLogConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	*c.queries = append(*c.queries, query)
	if c.rowsFn != nil {
		return c.rowsFn(query), nil
	}
	return &stubRows{}, nil
}

type queryLogTx struct{}

func (t *queryLogTx) Commit() error   { return nil }
func (t *queryLogTx) Rollback() error { return nil }

type stringRows struct {
	vals []string
	idx  int
}

func (r *stringRows) Columns() []string { return []string{"doc"} }
func (r *stringRows) Close() error      { return nil }
func (r *stringRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.vals) {
		return io.EOF
	}
	dest[0] = r.vals[r.idx]
	r.idx++
	return nil
}

func TestActivateImagePGLocksRowsAndUsesUpdate(t *testing.T) {
	t.Run("locks_in_id_order_and_updates_without_upsert", func(t *testing.T) {
		var queries []string
		db := sql.OpenDB(connectorFunc(func(context.Context) (driver.Conn, error) {
			return &queryLogConn{
				queries: &queries,
				rowsFn: func(q string) driver.Rows {
					if strings.Contains(q, "WHERE id =") {
						return &stringRows{vals: []string{`{"ID":"b","Name":"linux","Active":false}`}}
					}
					return &stringRows{vals: []string{
						`{"ID":"a","Name":"linux","Active":true}`,
						`{"ID":"b","Name":"linux","Active":false}`,
					}}
				},
			}, nil
		}))
		defer db.Close()

		s := &Store{db: db, postgres: true, now: func() time.Time { return time.Now().UTC() }}
		got, err := s.ActivateImage(t.Context(), "b")
		if err != nil {
			t.Fatalf("ActivateImage = %v", err)
		}
		if got == nil || got.ID != "b" || !got.Active {
			t.Fatalf("got = %+v", got)
		}
		sawLock := false
		updates := 0
		for _, q := range queries {
			if strings.Contains(q, "WHERE name = $1 ORDER BY id FOR UPDATE") {
				sawLock = true
			}
			if strings.Contains(q, "INSERT INTO images") {
				t.Fatalf("ActivateImage must not upsert deleted rows: %s", q)
			}
			if strings.HasPrefix(q, "UPDATE images SET doc = $1") {
				updates++
			}
		}
		if !sawLock || updates != 2 {
			t.Fatalf("sawLock=%v updates=%d queries=%q", sawLock, updates, queries)
		}
	})

	t.Run("concurrent_delete_returns_not_found", func(t *testing.T) {
		var queries []string
		db := sql.OpenDB(connectorFunc(func(context.Context) (driver.Conn, error) {
			return &queryLogConn{
				queries: &queries,
				rowsFn: func(q string) driver.Rows {
					if strings.Contains(q, "WHERE id =") {
						return &stringRows{vals: []string{`{"ID":"b","Name":"linux","Active":false}`}}
					}
					return &stringRows{vals: []string{
						`{"ID":"a","Name":"linux","Active":true}`,
					}}
				},
			}, nil
		}))
		defer db.Close()

		s := &Store{db: db, postgres: true, now: func() time.Time { return time.Now().UTC() }}
		if _, err := s.ActivateImage(t.Context(), "b"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound when chosen row vanished", err)
		}
	})

	t.Run("zero_rows_updated_returns_not_found", func(t *testing.T) {
		var queries []string
		db := sql.OpenDB(connectorFunc(func(context.Context) (driver.Conn, error) {
			return &queryLogConn{
				queries: &queries,
				rowsFn: func(q string) driver.Rows {
					if strings.Contains(q, "WHERE id =") {
						return &stringRows{vals: []string{`{"ID":"b","Name":"linux","Active":false}`}}
					}
					return &stringRows{vals: []string{
						`{"ID":"a","Name":"linux","Active":true}`,
						`{"ID":"b","Name":"linux","Active":false}`,
					}}
				},
				execFunc: func(q string) (driver.Result, error) {
					if strings.HasPrefix(q, "UPDATE images") {
						return driver.RowsAffected(0), nil
					}
					return driver.RowsAffected(1), nil
				},
			}, nil
		}))
		defer db.Close()

		s := &Store{db: db, postgres: true, now: func() time.Time { return time.Now().UTC() }}
		if _, err := s.ActivateImage(t.Context(), "b"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound when UPDATE affects 0 rows", err)
		}
	})
}

func TestExpireCachePGSkipsEntryMutationsWithoutCandidates(t *testing.T) {
	var queries []string
	db := sql.OpenDB(connectorFunc(func(context.Context) (driver.Conn, error) {
		return &queryLogConn{queries: &queries}, nil
	}))
	defer db.Close()

	s := &Store{db: db, postgres: true, now: func() time.Time { return time.Now().UTC() }}
	if _, err := s.expireCachePG(t.Context(), time.Now().UTC(), time.Now().UTC().Add(-time.Hour), 1024, 10); err != nil {
		t.Fatalf("expireCachePG = %v", err)
	}
	var locked []string
	for _, q := range queries {
		if strings.HasPrefix(q, "DELETE FROM cache_entries") || strings.HasPrefix(q, "UPDATE cache_entries") {
			t.Fatalf("cache_entries mutation without locked candidates: %s", q)
		}
		if strings.Contains(q, "FROM cache_entries") && strings.Contains(q, "FOR UPDATE") {
			if !strings.Contains(q, "ORDER BY id") {
				t.Fatalf("cache_entries FOR UPDATE missing ORDER BY id: %s", q)
			}
			locked = append(locked, q)
		}
	}
	if len(locked) != 1 {
		t.Fatalf("expected only the initial ORDER BY id FOR UPDATE query, got %d: %q", len(locked), locked)
	}
}
