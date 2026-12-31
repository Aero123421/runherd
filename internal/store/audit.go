package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

// lockAudit serializes audit log tail reads, appends, and drops across all
// PostgreSQL connections (including on an empty table). It shares the "rher"
// prefix with lockLead and lockMigrate in lead.go.
const lockAudit = 0x7268657200000003

const schemaAudit = `
CREATE TABLE audit (
	seq BIGINT PRIMARY KEY, at BIGINT NOT NULL,
	actor TEXT NOT NULL, action TEXT NOT NULL, object TEXT NOT NULL, detail TEXT NOT NULL,
	prev TEXT NOT NULL, hash TEXT NOT NULL
);
`

// ErrTampered means that somebody changed the audit log behind the server's back.
var ErrTampered = errors.New("the audit log was changed")

// auditHash covers every field and the previous hash. Lengths keep fields from
// running into each other.
func auditHash(e *api.AuditEvent, detail string) string {
	h := sha256.New()
	for _, f := range []string{e.Prev, strconv.FormatInt(e.Seq, 10), strconv.FormatInt(e.At.UnixMilli(), 10), e.Actor, e.Action, e.Object, detail} {
		fmt.Fprintf(h, "%d:%s,", len(f), f)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// auditTx runs a mutation on the audit table. On PostgreSQL it uses READ
// COMMITTED with a transaction-scoped advisory lock acquired after any
// leadership check so concurrent appends and drops serialize across all
// connections and always observe the latest committed tail, even when the DSN
// sets a stricter default isolation level.
func (s *Store) auditTx(ctx context.Context, fn func(q querier) error) error {
	if !s.postgres {
		return s.tx(ctx, fn)
	}
	return s.txOpts(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, func(q querier) error {
		if _, err := q.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", int64(lockAudit)); err != nil {
			return err
		}
		return fn(q)
	})
}

// AppendAudit adds an event and fills in its number, time and hashes.
func (s *Store) AppendAudit(ctx context.Context, e *api.AuditEvent) error {
	detail := "{}"
	if len(e.Detail) > 0 {
		b, err := json.Marshal(e.Detail)
		if err != nil {
			return err
		}
		detail = string(b)
	}
	var seq int64
	var prev, hash string
	var at time.Time
	err := s.auditTx(ctx, func(q querier) error {
		seq, prev = 0, ""
		err := q.QueryRowContext(ctx, "SELECT seq, hash FROM audit ORDER BY seq DESC LIMIT 1").Scan(&seq, &prev)
		if err = s.wrap(err); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		seq++
		at = s.now().Truncate(time.Millisecond)
		cand := *e
		cand.Seq, cand.Prev, cand.At = seq, prev, at
		hash = auditHash(&cand, detail)
		_, err = q.ExecContext(ctx, s.sql("INSERT INTO audit (seq, at, actor, action, object, detail, prev, hash) VALUES (?, ?, ?, ?, ?, ?, ?, ?)"),
			seq, ms(at), e.Actor, e.Action, e.Object, detail, prev, hash)
		return s.wrap(err)
	})
	if err != nil {
		return err
	}
	e.Seq, e.Prev, e.At, e.Hash = seq, prev, at, hash
	return nil
}

// Audit returns up to limit events after seq, oldest first. A negative after
// returns the newest ones.
func (s *Store) Audit(ctx context.Context, after int64, limit int) ([]*api.AuditEvent, error) {
	events, _, err := s.audit(ctx, s.db, after, limit)
	return events, err
}

func (s *Store) audit(ctx context.Context, q querier, after int64, limit int) (events []*api.AuditEvent, details []string, err error) {
	const columns = "seq, at, actor, action, object, detail, prev, hash"
	query, args := "SELECT "+columns+" FROM audit WHERE seq > ? ORDER BY seq LIMIT ?", []any{after, limit}
	if after < 0 {
		query, args = "SELECT "+columns+" FROM (SELECT * FROM audit ORDER BY seq DESC LIMIT ?) AS newest ORDER BY seq", []any{limit}
	}
	rows, err := q.QueryContext(ctx, s.sql(query), args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		e, at, detail := &api.AuditEvent{}, int64(0), ""
		if err := rows.Scan(&e.Seq, &at, &e.Actor, &e.Action, &e.Object, &detail, &e.Prev, &e.Hash); err != nil {
			return nil, nil, err
		}
		e.At = fromMS(at)
		if json.Unmarshal([]byte(detail), &e.Detail) != nil {
			// Somebody else wrote this. The other events must stay readable.
			e.Detail = map[string]any{"unreadable": detail}
		}
		events, details = append(events, e), append(details, detail)
	}
	return events, details, rows.Err()
}

func (s *Store) openSQLiteReader() (*sql.DB, error) {
	q := url.Values{
		"mode":    {"ro"},
		"_pragma": {"busy_timeout(10000)", "query_only(1)"},
		"_txlock": {"deferred"},
	}
	ro, err := sql.Open("sqlite", uri(s.path, q.Encode()))
	if err != nil {
		return nil, err
	}
	ro.SetMaxOpenConns(1)
	return ro, nil
}

// VerifyAudit walks the log from the event that follows a given one, by number and
// hash, and reports the first that does not follow from the one before it with
// ErrTampered. It cannot see that events are missing at the end. It reads from a
// single snapshot so a concurrent DropAudit cannot split its pages; a drop that
// commits past last before VerifyAudit starts still looks like a gap.
func (s *Store) VerifyAudit(ctx context.Context, last int64, prev string) (checked int64, err error) {
	db := s.db
	if !s.postgres && s.wal {
		ro, err := s.openSQLiteReader()
		if err != nil {
			return 0, err
		}
		defer ro.Close()
		db = ro
	}
	opts := &sql.TxOptions{ReadOnly: true}
	if s.postgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	t, err := db.BeginTx(ctx, opts)
	if err != nil {
		return 0, err
	}
	defer t.Rollback()
	for {
		events, details, err := s.audit(ctx, t, last, 1000)
		if err != nil {
			return checked, err
		}
		if len(events) == 0 {
			return checked, t.Commit()
		}
		for i, e := range events {
			if e.Seq != last+1 || e.Prev != prev || auditHash(e, details[i]) != e.Hash {
				return checked, fmt.Errorf("%w at or before event %d", ErrTampered, e.Seq)
			}
			last, prev = e.Seq, e.Hash
			checked++
		}
	}
}

// AuditBefore returns number and hash of the newest event that is older than a time
// and has only such events before it, or ErrNotFound. A clock that was far behind for
// a while has left an old date among new ones, and one that was ahead has left dates
// in the future, which do not count. The newest of all never counts either, so that
// numbering can go on from it.
func (s *Store) AuditBefore(ctx context.Context, t time.Time) (seq int64, hash string, err error) {
	err = s.db.QueryRowContext(ctx, s.sql(`SELECT seq, hash FROM audit WHERE at < ? AND seq < COALESCE(
		(SELECT MIN(seq) FROM audit WHERE at BETWEEN ? AND ?), (SELECT MAX(seq) FROM audit)) ORDER BY seq DESC LIMIT 1`),
		ms(t), ms(t), ms(s.now())).Scan(&seq, &hash)
	return seq, hash, s.wrap(err)
}

// DropAudit removes the events up to a number.
func (s *Store) DropAudit(ctx context.Context, seq int64) error {
	return s.auditTx(ctx, func(q querier) error {
		_, err := q.ExecContext(ctx, s.sql("DELETE FROM audit WHERE seq <= ?"), seq)
		return err
	})
}
