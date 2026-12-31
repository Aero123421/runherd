package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

// SeedChainedAudit appends count validly hashed audit events in one transaction
// for multi-page verification tests.
func (s *Store) SeedChainedAudit(ctx context.Context, count int) error {
	const batch = 500
	return s.auditTx(ctx, func(q querier) error {
		var seq int64
		var prev string
		err := q.QueryRowContext(ctx, "SELECT seq, hash FROM audit ORDER BY seq DESC LIMIT 1").Scan(&seq, &prev)
		if err = s.wrap(err); err != nil && err != ErrNotFound {
			return err
		}
		at := s.now().Truncate(time.Millisecond)
		for done := 0; done < count; {
			n := min(batch, count-done)
			var b strings.Builder
			args := make([]any, 0, n*8)
			b.WriteString("INSERT INTO audit (seq, at, actor, action, object, detail, prev, hash) VALUES ")
			for i := range n {
				if i > 0 {
					b.WriteByte(',')
				}
				seq++
				e := api.AuditEvent{
					Seq:    seq,
					At:     at,
					Actor:  "seed",
					Action: "event",
					Object: fmt.Sprintf("obj-%d", seq),
					Prev:   prev,
				}
				hash := auditHash(&e, "{}")
				b.WriteString("(?, ?, ?, ?, ?, ?, ?, ?)")
				args = append(args, seq, ms(at), e.Actor, e.Action, e.Object, "{}", prev, hash)
				prev = hash
			}
			if _, err := q.ExecContext(ctx, s.sql(b.String()), args...); err != nil {
				return s.wrap(err)
			}
			done += n
		}
		return nil
	})
}
