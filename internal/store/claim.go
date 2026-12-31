package store

import (
	"context"

	"github.com/Aero123421/runherd/internal/api"
)

// ClaimInstance atomically saves a claimed warm VM and closes the pending VM it
// replaced in a single fenced transaction.
func (s *Store) ClaimInstance(ctx context.Context, warm, pending *Instance) error {
	return s.tx(ctx, func(q querier) error {
		if pending.State == api.InstanceGone {
			if _, err := s.execOn(ctx, q, s.sql("DELETE FROM cache_uploads WHERE instance_id = ?"), pending.ID); err != nil {
				return err
			}
		}
		if err := instances.put(ctx, s, q, warm); err != nil {
			return err
		}
		return instances.put(ctx, s, q, pending)
	})
}
