package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"runherd/internal/api"
)

const schemaAudit = `
CREATE TABLE audit (
	seq BIGINT PRIMARY KEY, at BIGINT NOT NULL,
	actor TEXT NOT NULL, action TEXT NOT NULL, object TEXT NOT NULL, detail TEXT NOT NULL,
	prev TEXT NOT NULL, hash TEXT NOT NULL
);
`

const auditAnchor = "audit.anchor" // hash of the newest event that retention removed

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
	return s.tx(ctx, func(q querier) error {
		e.Seq, e.Prev = 0, ""
		err := q.QueryRowContext(ctx, "SELECT seq, hash FROM audit ORDER BY seq DESC LIMIT 1").Scan(&e.Seq, &e.Prev)
		if err = s.wrap(err); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		e.Seq++
		e.At = s.now().Truncate(time.Millisecond)
		e.Hash = auditHash(e, detail)
		_, err = q.ExecContext(ctx, s.sql("INSERT INTO audit (seq, at, actor, action, object, detail, prev, hash) VALUES (?, ?, ?, ?, ?, ?, ?, ?)"),
			e.Seq, ms(e.At), e.Actor, e.Action, e.Object, detail, e.Prev, e.Hash)
		return s.wrap(err)
	})
}

// Audit returns up to limit events after seq, oldest first. A negative after
// returns the newest ones.
func (s *Store) Audit(ctx context.Context, after int64, limit int) ([]*api.AuditEvent, error) {
	events, _, err := s.audit(ctx, after, limit)
	return events, err
}

func (s *Store) audit(ctx context.Context, after int64, limit int) (events []*api.AuditEvent, details []string, err error) {
	const columns = "seq, at, actor, action, object, detail, prev, hash"
	query, args := "SELECT "+columns+" FROM audit WHERE seq > ? ORDER BY seq LIMIT ?", []any{after, limit}
	if after < 0 {
		query, args = "SELECT "+columns+" FROM (SELECT * FROM audit ORDER BY seq DESC LIMIT ?) AS newest ORDER BY seq", []any{limit}
	}
	rows, err := s.db.QueryContext(ctx, s.sql(query), args...)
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

// VerifyAudit walks the whole log and reports the first event that does not
// follow from the one before it with ErrTampered. It cannot see that events are
// missing at the end. PruneAudit must not run at the same time.
func (s *Store) VerifyAudit(ctx context.Context) (checked int64, err error) {
	prev := ""
	if b, err := s.Get(ctx, auditAnchor); err == nil {
		prev = string(b)
	} else if !errors.Is(err, ErrNotFound) {
		return 0, err
	}
	var last int64
	for {
		events, details, err := s.audit(ctx, last, 1000)
		if err != nil {
			return checked, err
		}
		if len(events) == 0 {
			return checked, nil
		}
		for i, e := range events {
			if (last != 0 && e.Seq != last+1) || e.Prev != prev || auditHash(e, details[i]) != e.Hash {
				return checked, fmt.Errorf("%w at or before event %d", ErrTampered, e.Seq)
			}
			last, prev = e.Seq, e.Hash
			checked++
		}
	}
}

// PruneAudit removes events older than before. The chain stays verifiable from
// the oldest event that is kept.
func (s *Store) PruneAudit(ctx context.Context, before time.Time) error {
	return s.tx(ctx, func(q querier) error {
		var seq int64
		var hash string
		err := q.QueryRowContext(ctx, s.sql("SELECT seq, hash FROM audit WHERE at < ? ORDER BY seq DESC LIMIT 1"), ms(before)).Scan(&seq, &hash)
		if err = s.wrap(err); errors.Is(err, ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		// The newest event always stays, so that numbering goes on from it.
		var newest int64
		if err := q.QueryRowContext(ctx, "SELECT MAX(seq) FROM audit").Scan(&newest); err != nil {
			return err
		}
		if seq == newest {
			err := q.QueryRowContext(ctx, s.sql("SELECT seq, hash FROM audit WHERE seq < ? ORDER BY seq DESC LIMIT 1"), newest).Scan(&seq, &hash)
			if err = s.wrap(err); errors.Is(err, ErrNotFound) {
				return nil
			} else if err != nil {
				return err
			}
		}
		if _, err := q.ExecContext(ctx, s.sql("DELETE FROM audit WHERE seq <= ?"), seq); err != nil {
			return err
		}
		_, err = q.ExecContext(ctx, s.sql("INSERT INTO kv (id, value) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET value = excluded.value"), auditAnchor, []byte(hash))
		return err
	})
}
