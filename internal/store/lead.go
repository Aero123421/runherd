package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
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
	leadInfoKey      = "lead.info"
	connCloseTimeout = 2 * time.Second
)

func isReservedLeadKey(key string) bool {
	return key == leadTokenKey || key == leadInfoKey
}

// storedLeadInfo keeps non-secret advisory leader metadata alongside an
// internal hash of lead.token so standbys can detect stale hints left behind
// after an older server replaces lead.token without updating lead.info.
type storedLeadInfo struct {
	api.LeaderInfo
	TokenHash string `json:"token_hash,omitempty"`
}

func hashLeadToken(token []byte) string {
	sum := sha256.Sum256(token)
	return hex.EncodeToString(sum[:])
}

func hasLeaderInfo(info api.LeaderInfo) bool {
	return info.Hostname != "" || info.APIURL != "" || info.UIURL != "" || info.Mode != "" || !info.Since.IsZero()
}

func parseLeadInfo(rawInfo, currentToken []byte) (api.LeaderInfo, error) {
	var stored storedLeadInfo
	if err := json.Unmarshal(rawInfo, &stored); err != nil {
		return api.LeaderInfo{}, fmt.Errorf("decode %s: %w", leadInfoKey, err)
	}
	info := stored.LeaderInfo
	info.Stale = len(currentToken) == 0 || stored.TokenHash == "" || stored.TokenHash != hashLeadToken(currentToken)
	return info, nil
}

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

// claimLead writes a fresh opaque fencing token while holding lockLead, and
// atomically updates (or clears) the advisory lead.info entry in the same
// transaction so standbys never observe a mismatched token/info pair.
// Updating the non-key value column conflicts with FOR SHARE (not FOR KEY SHARE),
// so it waits for any in-flight fenced write from a previous leader to finish.
func claimLead(ctx context.Context, conn *pgx.Conn, info api.LeaderInfo) ([]byte, error) {
	token := []byte(id.Secret())
	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx,
		"INSERT INTO kv (id, value) VALUES ($1, $2) ON CONFLICT (id) DO UPDATE SET value = EXCLUDED.value",
		leadTokenKey, token,
	); err != nil {
		return nil, err
	}
	if hasLeaderInfo(info) {
		clean := info
		clean.Stale = false
		if clean.Since.IsZero() {
			clean.Since = time.Now().UTC()
		}
		raw, err := json.Marshal(storedLeadInfo{
			LeaderInfo: clean,
			TokenHash:  hashLeadToken(token),
		})
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx,
			"INSERT INTO kv (id, value) VALUES ($1, $2) ON CONFLICT (id) DO UPDATE SET value = EXCLUDED.value",
			leadInfoKey, raw,
		); err != nil {
			return nil, err
		}
	} else {
		if _, err := tx.Exec(ctx, "DELETE FROM kv WHERE id = $1", leadInfoKey); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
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

// LeadInfo reads the advisory leader metadata from a shared PostgreSQL database
// in a single read-only snapshot alongside lead.token. It marks Stale when the
// recorded token hash does not match the current fencing token (for example
// after an older server took over). SQLite stores return (zero, false, nil).
func (s *Store) LeadInfo(ctx context.Context) (api.LeaderInfo, bool, error) {
	if !s.postgres {
		return api.LeaderInfo{}, false, nil
	}
	t, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return api.LeaderInfo{}, false, err
	}
	defer t.Rollback()
	vals, err := s.getValues(ctx, t, leadTokenKey, leadInfoKey)
	if err != nil {
		return api.LeaderInfo{}, false, err
	}
	rawInfo, ok := vals[leadInfoKey]
	if !ok || len(rawInfo) == 0 {
		return api.LeaderInfo{}, false, nil
	}
	info, err := parseLeadInfo(rawInfo, vals[leadTokenKey])
	if err != nil {
		return api.LeaderInfo{}, false, err
	}
	return info, true, nil
}

// Lead waits until this process is the only active server on the database, and
// calls standby when another one leads. The returned channel closes when that is no
// longer certain; the caller must then stop at once, best by exiting. GitHub adds a
// second line of defence: it keeps one message session per scale set.
func (s *Store) Lead(ctx context.Context, standby func()) (lost <-chan struct{}, release func(), err error) {
	return s.LeadWithInfo(ctx, nil, standby)
}

// LeadWithInfo is like Lead and records non-secret advisory metadata in
// lead.info atomically alongside lead.token while holding lockLead.
// describe runs only once leadership is acquired, possibly after a long wait.
func (s *Store) LeadWithInfo(ctx context.Context, describe func() api.LeaderInfo, standby func()) (lost <-chan struct{}, release func(), err error) {
	if !s.postgres {
		unlock, err := lockFile(ctx, s.path+".lock")
		if err != nil {
			return nil, nil, fmt.Errorf("another server uses %s: %w", s.path, err)
		}
		if describe != nil {
			describe()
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
	var info api.LeaderInfo
	if describe != nil {
		info = describe()
	}
	token, err := claimLead(ctx, conn, info)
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
			wasCurrent := s.lead.CompareAndSwap(ls, lostLeadState)
			stop()
			<-done
			if wasCurrent && hasLeaderInfo(info) {
				// Clear only while we still believe we hold lockLead so a clean
				// shutdown never leaves a stale pointer and never races a successor.
				ctx, cancel := context.WithTimeout(context.Background(), connCloseTimeout)
				_, _ = conn.Exec(ctx, "DELETE FROM kv WHERE id = $1 AND EXISTS (SELECT 1 FROM kv WHERE id = $2 AND value = $3)", leadInfoKey, leadTokenKey, ls.token)
				cancel()
			}
			closeConn(conn)
		})
	}, nil
}
