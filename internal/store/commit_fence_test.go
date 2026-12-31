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
