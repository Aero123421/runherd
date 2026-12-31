package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/id"
)

// ErrNotLeader means this store no longer holds leadership for PostgreSQL writes
// or authoritative reads.
var ErrNotLeader = api.ErrNotLeader

// Advisory lock numbers, unique to Runherd ("rher" in ASCII, then a counter).
const (
	lockLead         = 0x7268657200000001
	lockMigrate      = 0x7268657200000002
	leadTokenKey     = "lead.token"
	connCloseTimeout = 2 * time.Second
)

type leadState struct {
	token []byte
	lost  bool
	gone  chan struct{}
}

var lostLeadState = &leadState{lost: true}

func closeConn(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), connCloseTimeout)
	defer cancel()
	conn.Close(ctx)
}

func isUnsupportedSetting(err error) bool {
	e, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		return false
	}
	switch e.Code {
	case "0A000", "22023", "42501", "42704", "55P02": // feature_not_supported, invalid_parameter_value, insufficient_privilege, undefined_object, cant_change_runtime_param
		return true
	}
	return false
}

// setKeepalives lets PostgreSQL notice a vanished peer within half a minute
// instead of hours, both for the advisory lock connection and for pooled
// connections that may hold a shared fence lock in an in-flight transaction.
// Unsupported server settings are tolerated; transport and cancel errors propagate.
func setKeepalives(ctx context.Context, conn *pgx.Conn) error {
	for _, set := range []string{"tcp_keepalives_idle = 10", "tcp_keepalives_interval = 5", "tcp_keepalives_count = 3"} {
		if _, err := conn.Exec(ctx, "SET "+set); err != nil {
			if ctx.Err() != nil || conn.IsClosed() || !isUnsupportedSetting(err) {
				return err
			}
		}
	}
	return nil
}

// claimLead writes a fresh opaque fencing token while holding lockLead.
// Updating the non-key value column conflicts with FOR SHARE (not FOR KEY SHARE),
// so it waits for any in-flight fenced write from a previous leader to finish.
func claimLead(ctx context.Context, conn *pgx.Conn) ([]byte, error) {
	token := []byte(id.Secret())
	if _, err := conn.Exec(ctx,
		"INSERT INTO kv (id, value) VALUES ($1, $2) ON CONFLICT (id) DO UPDATE SET value = EXCLUDED.value",
		leadTokenKey, token,
	); err != nil {
		return nil, err
	}
	return token, nil
}

func (s *Store) loseLead(ls *leadState) {
	if s.lead.CompareAndSwap(ls, lostLeadState) {
		close(ls.gone)
	}
}

// checkLead acquires a shared lock on the current leader token row inside the
// write transaction. It serializes writes against takeover and rejects stale
// leaders once a new token has been committed.
func (s *Store) checkLead(ctx context.Context, q querier, ls *leadState) error {
	var ok int
	err := q.QueryRowContext(ctx, "SELECT 1 FROM kv WHERE id = $1 AND value = $2 FOR SHARE", leadTokenKey, ls.token).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		s.loseLead(ls)
		return ErrNotLeader
	}
	if e, ok := errors.AsType[*pgconn.PgError](err); ok && e.Code == "40001" {
		s.loseLead(ls)
		return fmt.Errorf("%w: %w", ErrNotLeader, err)
	}
	return err
}

// CheckLead verifies without writing or locking rows that this store still holds
// PostgreSQL leadership. SQLite and standalone stores return nil unless an
// earlier commit had an unknown outcome.
func (s *Store) CheckLead(ctx context.Context) error {
	ls := s.lead.Load()
	if ls == nil {
		if s.failed.Load() {
			return errStoreFailed
		}
		return nil
	}
	if ls.lost {
		return ErrNotLeader
	}
	var ok int
	err := s.db.QueryRowContext(ctx, "SELECT 1 FROM kv WHERE id = $1 AND value = $2", leadTokenKey, ls.token).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		s.loseLead(ls)
		return ErrNotLeader
	}
	return err
}

// Lead waits until this process is the only active server on the database, and
// calls standby when another one leads. The returned channel closes when that is no
// longer certain; the caller must then stop at once, best by exiting. GitHub adds a
// second line of defence: it keeps one message session per scale set.
func (s *Store) Lead(ctx context.Context, standby func()) (lost <-chan struct{}, release func(), err error) {
	if !s.postgres {
		unlock, err := lockFile(ctx, s.path+".lock")
		if err != nil {
			return nil, nil, fmt.Errorf("another server uses %s: %w", s.path, err)
		}
		return make(chan struct{}), unlock, nil
	}
	// The lock lives as long as this connection, so it must not come from the
	// pool.
	conn, err := pgx.Connect(ctx, s.dsn)
	if err != nil {
		return nil, nil, err
	}
	if err := setKeepalives(ctx, conn); err != nil {
		closeConn(conn)
		return nil, nil, err
	}
	for try := 1; ; try++ {
		var ok bool
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", int64(lockLead)).Scan(&ok); err != nil {
			closeConn(conn)
			return nil, nil, err
		}
		if ok {
			break
		}
		if try == 2 { // the first time it can be the server before this one, which has just ended
			standby()
		}
		select {
		case <-ctx.Done():
			closeConn(conn)
			return nil, nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	token, err := claimLead(ctx, conn)
	if err != nil {
		closeConn(conn)
		return nil, nil, fmt.Errorf("claim lead token: %w", err)
	}
	ls := &leadState{token: token, gone: make(chan struct{})}
	s.lead.Store(ls)
	watch, stop := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-watch.Done():
				return
			case <-time.After(3 * time.Second):
			}
			check, cancel := context.WithTimeout(watch, 5*time.Second)
			_, err := conn.Exec(check, "SELECT 1")
			cancel()
			if err != nil && !errors.Is(watch.Err(), context.Canceled) {
				s.loseLead(ls)
				return
			}
		}
	}()
	var once sync.Once
	return ls.gone, func() {
		once.Do(func() {
			s.lead.CompareAndSwap(ls, lostLeadState)
			stop()
			<-done
			closeConn(conn)
		})
	}, nil
}
