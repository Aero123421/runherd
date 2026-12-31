package store_test

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func openPG(t *testing.T, dsn string) *store.Store {
	t.Helper()
	s, err := store.Open(t.Context(), dsn, "")
	check(t, err)
	t.Cleanup(func() { s.Close() })
	return s
}

func pgCtrl(t *testing.T, dsn string) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(t.Context(), dsn)
	check(t, err)
	t.Cleanup(func() { c.Close(context.Background()) })
	return c
}

func readToken(t *testing.T, c *pgx.Conn) []byte {
	t.Helper()
	var tok []byte
	check(t, c.QueryRow(t.Context(), "SELECT value FROM kv WHERE id = $1", store.LeadTokenKey).Scan(&tok))
	if len(tok) == 0 {
		t.Fatal("empty lead token")
	}
	return tok
}

func waitLock(t *testing.T, c *pgx.Conn, substr string) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var n int
		check(t, c.QueryRow(t.Context(), `SELECT COUNT(*) FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid()
			  AND wait_event_type = 'Lock' AND query LIKE '%' || $1 || '%'`, substr).Scan(&n))
		if n > 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for lock on %q", substr)
		}
	}
}

func expectClosed(t *testing.T, ch <-chan struct{}, want bool) {
	t.Helper()
	if !want {
		select {
		case <-ch:
			t.Fatal("lost channel closed unexpectedly")
		default:
		}
		return
	}
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("lost channel was not closed")
	}
}

func TestLeadFencingLifecycle(t *testing.T) {
	alone := func() { t.Error("unexpected standby") }
	t.Run("sqlite_unchanged", func(t *testing.T) {
		s, err := store.Open(t.Context(), "", filepath.Join(t.TempDir(), "runherd.db"))
		check(t, err)
		defer s.Close()
		if s.Set(t.Context(), store.LeadTokenKey, []byte("x")) == nil {
			t.Fatal("Set allowed reserved lead.token on SQLite")
		}
		lost, release, err := s.Lead(t.Context(), alone)
		check(t, err)
		if _, err := s.Get(t.Context(), store.LeadTokenKey); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("SQLite Lead wrote lead.token: %v", err)
		}
		check(t, s.Set(t.Context(), "k", []byte("v")))
		release()
		expectClosed(t, lost, false)
	})

	t.Run("postgres", func(t *testing.T) {
		dsn, ctx := storetest.PostgresURL(t), t.Context()
		ctrl, stat := pgCtrl(t, dsn), pgCtrl(t, dsn)
		a, b, standalone := openPG(t, dsn), openPG(t, dsn), openPG(t, dsn)

		if _, err := a.Get(ctx, store.LeadTokenKey); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("lead.token existed before Lead: %v", err)
		}
		if a.Set(ctx, store.LeadTokenKey, []byte("x")) == nil || a.Set(ctx, store.LeadTokenKey, nil) == nil {
			t.Fatal("Set allowed reserved lead.token")
		}

		// Lead writes a token; standalone stores stay unfenced.
		lostA, releaseA, err := a.Lead(ctx, alone)
		check(t, err)
		tok1 := readToken(t, ctrl)
		check(t, standalone.Set(ctx, "standalone", []byte("ok")))
		check(t, a.Set(ctx, "leader", []byte("1")))

		// Release is idempotent, keeps lost open, and blocks writes; re-acquire writes a fresh token.
		releaseA()
		releaseA()
		expectClosed(t, lostA, false)
		if err := a.Set(ctx, "after-release", []byte("bad")); !errors.Is(err, store.ErrNotLeader) {
			t.Fatalf("write after release = %v, want ErrNotLeader", err)
		}
		_, releaseA2, err := a.Lead(ctx, alone)
		check(t, err)
		tok2 := readToken(t, ctrl)
		if bytes.Equal(tok1, tok2) {
			t.Fatal("re-acquire reused lead token")
		}
		check(t, a.Set(ctx, "leader", []byte("2")))
		releaseA2()

		// Canceling Lead while waiting on the token row releases lockLead cleanly.
		holdTx, err := ctrl.Begin(ctx)
		check(t, err)
		_, err = holdTx.Exec(ctx, "SELECT value FROM kv WHERE id = $1 FOR UPDATE", store.LeadTokenKey)
		check(t, err)
		waitCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		waitErr := make(chan error, 1)
		go func() { _, _, err := a.Lead(waitCtx, alone); waitErr <- err }()
		waitLock(t, stat, "ON CONFLICT")
		cancel()
		if err := <-waitErr; !errors.Is(err, context.Canceled) {
			holdTx.Rollback(ctx)
			t.Fatalf("canceled Lead = %v, want context.Canceled", err)
		}
		check(t, holdTx.Rollback(ctx))
		if err := a.Set(ctx, "after-cancel", []byte("bad")); !errors.Is(err, store.ErrNotLeader) {
			t.Fatalf("write after cancel = %v, want ErrNotLeader", err)
		}

		// Deleted or overwritten lead.token fails active writes closed and never causes reuse.
		lostB, releaseB, err := b.Lead(ctx, alone)
		check(t, err)
		tok3 := readToken(t, ctrl)
		_, err = ctrl.Exec(ctx, "DELETE FROM kv WHERE id = $1", store.LeadTokenKey)
		check(t, err)
		if err := b.Set(ctx, "after-delete", []byte("bad")); !errors.Is(err, store.ErrNotLeader) {
			t.Fatalf("write after delete = %v, want ErrNotLeader", err)
		}
		expectClosed(t, lostB, true)
		releaseB()
		_, releaseB2, err := b.Lead(ctx, alone)
		check(t, err)
		defer releaseB2()
		tok4 := readToken(t, ctrl)
		if bytes.Equal(tok1, tok4) || bytes.Equal(tok2, tok4) || bytes.Equal(tok3, tok4) {
			t.Fatal("re-acquire after delete reused a prior token")
		}
		_, err = ctrl.Exec(ctx, "UPDATE kv SET value = $2 WHERE id = $1", store.LeadTokenKey, []byte("corrupt"))
		check(t, err)
		if err := b.Set(ctx, "after-corrupt", []byte("bad")); !errors.Is(err, store.ErrNotLeader) {
			t.Fatalf("write after overwrite = %v, want ErrNotLeader", err)
		}
		releaseB2()
		_, releaseA3, err := a.Lead(ctx, alone)
		check(t, err)
		releaseA3()
	})
}

func TestLeadFencingLostLockAndInFlight(t *testing.T) {
	alone := func() { t.Error("unexpected standby") }
	t.Run("lost_lock_and_before_takeover", func(t *testing.T) {
		dsn, ctx := storetest.PostgresURL(t), t.Context()
		ctrl := pgCtrl(t, dsn)
		a, b := openPG(t, dsn), openPG(t, dsn)
		lostA, releaseA, err := a.Lead(ctx, alone)
		check(t, err)
		defer releaseA()
		tokA := readToken(t, ctrl)
		check(t, a.Set(ctx, "seed", []byte("v1")))

		locked, proceed, txDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		go func() { txDone <- a.HoldWriteTx(ctx, locked, proceed, "inflight", []byte("ok")) }()
		select {
		case <-locked:
		case err := <-txDone:
			t.Fatalf("write did not acquire the token row: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out starting the write transaction")
		}
		var pid int32
		check(t, ctrl.QueryRow(ctx, `SELECT pid FROM pg_locks
			WHERE locktype = 'advisory' AND granted
			  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
			  AND ((classid::bigint << 32) | (objid::bigint & 4294967295)) = $1`, int64(store.LockLead)).Scan(&pid))
		_, err = ctrl.Exec(ctx, "SELECT pg_terminate_backend($1)", pid)
		check(t, err)
		bDone := make(chan error, 1)
		var releaseB func()
		go func() {
			var err error
			_, releaseB, err = b.Lead(ctx, alone)
			bDone <- err
		}()
		waitLock(t, ctrl, "ON CONFLICT")
		close(proceed)
		check(t, <-txDone)
		check(t, <-bDone)
		defer releaseB()
		if bytes.Equal(tokA, readToken(t, ctrl)) {
			t.Fatal("takeover reused token")
		}
		if v, err := b.Get(ctx, "inflight"); err != nil || string(v) != "ok" {
			t.Fatalf("B Get(inflight) = %q, %v", v, err)
		}
		// The watchdog may already have noticed the lost connection.
		if err := a.Set(ctx, "seed", []byte("stale")); !errors.Is(err, store.ErrNotLeader) {
			t.Fatalf("stale Set = %v, want ErrNotLeader", err)
		}
		expectClosed(t, lostA, true)
		if err := a.Set(ctx, "seed", []byte("fast-fail")); !errors.Is(err, store.ErrNotLeader) {
			t.Fatalf("post-lost Set = %v, want ErrNotLeader", err)
		}
		if v, err := a.Get(ctx, "seed"); err != nil || string(v) != "v1" {
			t.Fatalf("Get(seed) = %q, %v", v, err)
		}
	})

	for _, level := range []string{"read committed", "repeatable read", "serializable"} {
		t.Run("after_takeover_"+strings.ReplaceAll(level, " ", "_"), func(t *testing.T) {
			dsn, ctx := storetest.PostgresURL(t), t.Context()
			u, err := url.Parse(dsn)
			check(t, err)
			q := u.Query()
			q.Set("default_transaction_isolation", level)
			u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")
			ctrl, stat := pgCtrl(t, dsn), pgCtrl(t, dsn)
			a := openPG(t, u.String())
			lostA, releaseA, err := a.Lead(ctx, alone)
			check(t, err)
			defer releaseA()
			takeover, err := ctrl.Begin(ctx)
			check(t, err)
			_, err = takeover.Exec(ctx, "UPDATE kv SET value = $2 WHERE id = $1", store.LeadTokenKey, []byte("next"))
			check(t, err)
			writeErr := make(chan error, 1)
			go func() { writeErr <- a.PutAgent(ctx, &store.Agent{ID: "agt-race", Name: "race"}) }()
			waitLock(t, stat, "FOR SHARE")
			check(t, takeover.Commit(ctx))
			if err := <-writeErr; !errors.Is(err, store.ErrNotLeader) {
				t.Fatalf("write after takeover = %v, want ErrNotLeader", err)
			}
			expectClosed(t, lostA, true)
			if _, err := openPG(t, dsn).Agent(ctx, "agt-race"); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("fenced agent leaked: %v", err)
			}
		})
	}
}

func TestLeadKeepalives(t *testing.T) {
	conn := pgCtrl(t, storetest.PostgresURL(t))
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := store.SetKeepalives(canceled, conn); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SetKeepalives = %v, want context.Canceled", err)
	}
	check(t, conn.Close(t.Context()))
	if store.SetKeepalives(t.Context(), conn) == nil {
		t.Fatal("closed conn SetKeepalives succeeded")
	}
	for _, code := range []string{"0A000", "22023", "42501", "42704", "55P02"} {
		if !store.IsUnsupportedSetting(&pgconn.PgError{Code: code}) {
			t.Errorf("code %s not tolerated", code)
		}
	}
	for _, err := range []error{&pgconn.PgError{Code: "57014"}, &pgconn.PgError{Code: "08006"}, errors.New("eof")} {
		if store.IsUnsupportedSetting(err) {
			t.Errorf("error %v falsely tolerated", err)
		}
	}
}
