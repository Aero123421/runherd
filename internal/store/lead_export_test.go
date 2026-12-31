package store

import "context"

const (
	LeadTokenKey = leadTokenKey
	LockLead     = lockLead
)

var (
	SetKeepalives        = setKeepalives
	IsUnsupportedSetting = isUnsupportedSetting
)

// HoldWriteTx pauses a fenced write transaction after its token check until proceed closes.
func (s *Store) HoldWriteTx(ctx context.Context, locked chan<- struct{}, proceed <-chan struct{}, key string, value []byte) error {
	return s.tx(ctx, func(q querier) error {
		close(locked)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-proceed:
		}
		_, err := q.ExecContext(ctx, s.sql("INSERT INTO kv (id, value) VALUES (?, ?)"), key, value)
		return err
	})
}
