package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
)

type stubCommitDriver struct {
	mu           sync.Mutex
	commitErr    error
	onCommit     func()
	commitCalls  atomic.Int32
	rollbackCall atomic.Int32
}

func (d *stubCommitDriver) Open(string) (driver.Conn, error) {
	return &stubCommitConn{d: d}, nil
}

type stubCommitConn struct{ d *stubCommitDriver }

func (c *stubCommitConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *stubCommitConn) Close() error                        { return nil }
func (c *stubCommitConn) Begin() (driver.Tx, error)           { return &stubCommitTx{d: c.d}, nil }
func (c *stubCommitConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return &stubCommitTx{d: c.d}, nil
}
func (c *stubCommitConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}
func (c *stubCommitConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &stubRows{}, nil
}

type stubRows struct{}

func (r *stubRows) Columns() []string         { return []string{"seq", "hash"} }
func (r *stubRows) Close() error              { return nil }
func (r *stubRows) Next([]driver.Value) error { return io.EOF }

type stubCommitTx struct{ d *stubCommitDriver }

func (t *stubCommitTx) Commit() error {
	t.d.commitCalls.Add(1)
	t.d.mu.Lock()
	fn := t.d.onCommit
	err := t.d.commitErr
	t.d.mu.Unlock()
	if fn != nil {
		fn()
	}
	return err
}

func (t *stubCommitTx) Rollback() error {
	t.d.rollbackCall.Add(1)
	return nil
}

func TestCommitErrorIsUncertainAndOverridesNotLeaderCause(t *testing.T) {
	if got := commitError(nil); got != nil {
		t.Fatalf("commitError(nil) = %v, want nil", got)
	}
	d := &stubCommitDriver{}
	db := sql.OpenDB(connectorFunc(func(context.Context) (driver.Conn, error) {
		return &stubCommitConn{d: d}, nil
	}))
	defer db.Close()

	for _, tc := range []struct {
		name     string
		postgres bool
	}{
		{"sqlite_tx", false},
		{"postgres_audit_tx", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d.commitCalls.Store(0)
			d.rollbackCall.Store(0)
			ctx, cancel := context.WithCancelCause(t.Context())
			d.mu.Lock()
			d.commitErr = context.Canceled
			d.onCommit = func() { cancel(api.ErrNotLeader) }
			d.mu.Unlock()

			s := &Store{db: db, postgres: tc.postgres, now: func() time.Time { return time.Now().UTC() }}
			ev := &api.AuditEvent{Actor: "admin", Action: "test"}
			err := s.AppendAudit(ctx, ev)
			if !errors.Is(err, ErrCommitUncertain) || !errors.Is(err, context.Canceled) {
				t.Fatalf("AppendAudit = %v, want ErrCommitUncertain wrapping context.Canceled", err)
			}
			if ev.Seq != 0 || ev.Hash != "" || !ev.At.IsZero() {
				t.Fatalf("failed AppendAudit mutated event: %+v", ev)
			}
			if d.commitCalls.Load() != 1 {
				t.Fatalf("commitCalls = %d, want 1", d.commitCalls.Load())
			}

			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/api/v1/apps", nil).WithContext(ctx)
			httpjson.WriteError(slog.New(slog.DiscardHandler), w, r, fmt.Errorf("write the audit log: %w", err))
			var out api.Error
			if decErr := json.Unmarshal(w.Body.Bytes(), &out); decErr != nil {
				t.Fatalf("decode: %v (%q)", decErr, w.Body.String())
			}
			if w.Code != http.StatusInternalServerError || out.Code != api.CodeInternal || !httpjson.Decided(&out) {
				t.Fatalf("got HTTP %d %+v decided=%v, want 500 internal decided=true", w.Code, out, httpjson.Decided(&out))
			}
		})
	}

	t.Run("cancel_before_commit_rolls_back_and_stays_not_leader", func(t *testing.T) {
		d.commitCalls.Store(0)
		d.rollbackCall.Store(0)
		ctx, cancel := context.WithCancelCause(t.Context())
		s := &Store{db: db, postgres: true, now: func() time.Time { return time.Now().UTC() }}
		err := s.auditTx(ctx, func(querier) error {
			cancel(api.ErrNotLeader)
			return nil
		})
		if errors.Is(err, ErrCommitUncertain) || !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want plain context.Canceled", err)
		}
		if d.commitCalls.Load() != 0 || d.rollbackCall.Load() != 1 {
			t.Fatalf("commitCalls=%d rollbackCalls=%d, want 0 and 1", d.commitCalls.Load(), d.rollbackCall.Load())
		}
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/test", nil).WithContext(ctx)
		httpjson.WriteError(slog.New(slog.DiscardHandler), w, r, err)
		var out api.Error
		if decErr := json.Unmarshal(w.Body.Bytes(), &out); decErr != nil {
			t.Fatalf("decode: %v", decErr)
		}
		if w.Code != http.StatusServiceUnavailable || out.Code != api.CodeNotLeader || httpjson.Decided(&out) {
			t.Fatalf("got HTTP %d %+v decided=%v, want 503 not_leader decided=false", w.Code, out, httpjson.Decided(&out))
		}
	})
}

type connectorFunc func(context.Context) (driver.Conn, error)

func (f connectorFunc) Connect(ctx context.Context) (driver.Conn, error) { return f(ctx) }
func (f connectorFunc) Driver() driver.Driver                            { return &stubCommitDriver{} }

func TestStandaloneCommitErrorFailsClosedSticky(t *testing.T) {
	for _, tc := range []struct {
		name     string
		postgres bool
	}{
		{"sqlite", false},
		{"standalone_postgres", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &stubCommitDriver{commitErr: errors.New("disk I/O error")}
			db := sql.OpenDB(connectorFunc(func(context.Context) (driver.Conn, error) {
				return &stubCommitConn{d: d}, nil
			}))
			defer db.Close()

			s := &Store{db: db, postgres: tc.postgres, now: func() time.Time { return time.Now().UTC() }}
			if err := s.CheckLead(t.Context()); err != nil {
				t.Fatalf("initial CheckLead = %v, want nil", err)
			}
			err := s.AppendAudit(t.Context(), &api.AuditEvent{Actor: "admin", Action: "test"})
			if !errors.Is(err, ErrCommitUncertain) {
				t.Fatalf("AppendAudit = %v, want ErrCommitUncertain", err)
			}
			if d.commitCalls.Load() != 1 {
				t.Fatalf("commitCalls = %d, want 1", d.commitCalls.Load())
			}

			for name, op := range map[string]func() error{
				"CheckLead":   func() error { return s.CheckLead(t.Context()) },
				"exec_Set":    func() error { return s.Set(t.Context(), "k", []byte("v")) },
				"tx":          func() error { return s.tx(t.Context(), func(querier) error { return nil }) },
				"txOpts":      func() error { return s.txOpts(t.Context(), nil, func(querier) error { return nil }) },
				"AppendAudit": func() error { return s.AppendAudit(t.Context(), &api.AuditEvent{Actor: "admin", Action: "after"}) },
			} {
				got := op()
				if !errors.Is(got, ErrCommitUncertain) {
					t.Errorf("%s after failed commit = %v, want ErrCommitUncertain", name, got)
				}
				var u interface{ Uncertain() bool }
				if !errors.As(got, &u) || !u.Uncertain() {
					t.Errorf("%s error does not mark Uncertain()=true: %v", name, got)
				}
				w := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodPost, "/test", nil)
				httpjson.WriteError(slog.New(slog.DiscardHandler), w, r, got)
				if w.Code != http.StatusInternalServerError {
					t.Errorf("%s HTTP status = %d, want 500", name, w.Code)
				}
			}
			if d.commitCalls.Load() != 1 {
				t.Fatalf("subsequent writes ran after failed commit: commitCalls = %d, want 1", d.commitCalls.Load())
			}
		})
	}
}

func TestSQLiteVerifyAuditDedicatedReaderSnapshot(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), File)
	s, err := Open(ctx, "", path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.wal {
		t.Fatal("expected SQLite store to use WAL mode")
	}

	const total = 2500
	if err := s.SeedChainedAudit(ctx, total); err != nil {
		t.Fatal(err)
	}

	ro, err := s.openSQLiteReader()
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()

	// Verify the reader is read-only.
	if _, err := ro.ExecContext(ctx, "DELETE FROM audit WHERE seq = 1"); err == nil || !strings.Contains(strings.ToLower(err.Error()), "read") {
		t.Fatalf("expected read-only error on reader connection, got %v", err)
	}

	// Open a snapshot transaction, read page 1, mutate/drop through s.db without blocking,
	// and confirm page 2 still sees the original consistent snapshot.
	tx, err := ro.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	page1, _, err := s.audit(ctx, tx, 0, 1000)
	if err != nil || len(page1) != 1000 {
		t.Fatalf("page1 len=%d err=%v, want 1000", len(page1), err)
	}

	writeCtx, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	if err := s.DropAudit(writeCtx, 1500); err != nil {
		t.Fatalf("DropAudit blocked or failed while VerifyAudit reader held snapshot: %v", err)
	}
	if err := s.Set(writeCtx, "during-verify", []byte("ok")); err != nil {
		t.Fatalf("Set blocked or failed while VerifyAudit reader held snapshot: %v", err)
	}

	page2, _, err := s.audit(ctx, tx, 1000, 1000)
	if err != nil || len(page2) != 1000 || page2[0].Seq != 1001 {
		t.Fatalf("page2 len=%d first=%v err=%v, want 1000 starting at 1001", len(page2), page2[0].Seq, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// A new VerifyAudit from 0 sees the committed drop.
	if _, err := s.VerifyAudit(ctx, 0, ""); !errors.Is(err, ErrTampered) {
		t.Fatalf("post-drop VerifyAudit(0) = %v, want ErrTampered", err)
	}
	// Concurrent VerifyAudit and writes run cleanly under -race.
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			_, _ = s.VerifyAudit(ctx, 0, "")
		})
	}
	wg.Go(func() {
		for range 10 {
			if err := s.AppendAudit(ctx, &api.AuditEvent{Actor: "test", Action: "concurrent"}); err != nil {
				t.Errorf("AppendAudit: %v", err)
			}
		}
	})
	wg.Wait()
}
