package store

import (
	"context"
	"time"
)

// CacheTotals returns aggregate cache entry counts, stored bytes, and recent
// hit/miss totals without loading per-repository rows.
func (s *Store) CacheTotals(ctx context.Context, days int) (entries, bytes, hits, misses int64, err error) {
	if err = s.db.QueryRowContext(ctx,
		"SELECT COUNT(*), CAST(COALESCE(SUM(size), 0) AS BIGINT) FROM cache_entries",
	).Scan(&entries, &bytes); err != nil {
		return 0, 0, 0, 0, err
	}
	cutoff := s.now().UTC().Add(-time.Duration(days) * 24 * time.Hour).Format(time.DateOnly)
	if err = s.db.QueryRowContext(ctx,
		s.sql("SELECT CAST(COALESCE(SUM(hits), 0) AS BIGINT), CAST(COALESCE(SUM(misses), 0) AS BIGINT) FROM cache_days WHERE day > ?"),
		cutoff,
	).Scan(&hits, &misses); err != nil {
		return 0, 0, 0, 0, err
	}
	return entries, bytes, hits, misses, nil
}
