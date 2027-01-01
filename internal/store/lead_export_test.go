package store

import (
	"context"

	"github.com/Aero123421/runherd/internal/api"
)

const (
	LeadTokenKey = leadTokenKey
	LeadInfoKey  = leadInfoKey
	LockLead     = lockLead
)

var (
	SetKeepalives        = setKeepalives
	IsUnsupportedSetting = isUnsupportedSetting
	ParseLeadInfo        = parseLeadInfo
	HashLeadToken        = hashLeadToken
)

type StoredLeadInfo = storedLeadInfo

var _ = api.LeaderInfo{}

// SeedLeadKVForTest inserts a kv row directly, bypassing reserved-key checks.
func (s *Store) SeedLeadKVForTest(ctx context.Context, key string, value []byte) error {
	_, err := s.db.ExecContext(ctx, s.sql("INSERT INTO kv (id, value) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET value = excluded.value"), key, value)
	return err
}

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
