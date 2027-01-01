package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// installTables lists every table whose rows indicate that a server has
// previously stored state in this database. schema_version is excluded because
// migrations populate it before first-time bootstrap.
var installTables = []string{
	"agents",
	"join_tokens",
	"targets",
	"scale_sets",
	"jobs",
	"instances",
	"apps",
	"tokens",
	"sessions",
	"audit",
	"cache_entries",
	"cache_uploads",
	"cache_blobs",
	"cache_days",
	"images",
}

// StateTraces reports existing installation state outside lead.token and
// lead.info (which PostgreSQL leadership writes before bootstrap) and any
// caller-specified ignoredKV keys. It is read-only so standbys may call it
// before leading.
func (s *Store) StateTraces(ctx context.Context, ignoredKV ...string) ([]string, error) {
	return s.stateTraces(ctx, s.db, ignoredKV...)
}

func (s *Store) stateTraces(ctx context.Context, q querier, ignoredKV ...string) ([]string, error) {
	var traces []string

	excluded := make([]string, 0, len(ignoredKV)+2)
	excluded = append(excluded, leadTokenKey, leadInfoKey)
	for _, k := range ignoredKV {
		if k != "" && !isReservedLeadKey(k) && !slices.Contains(excluded, k) {
			excluded = append(excluded, k)
		}
	}
	placeholders := strings.Repeat("?, ", len(excluded)-1) + "?"
	args := make([]any, len(excluded))
	for i, k := range excluded {
		args[i] = k
	}
	var kvKey string
	err := q.QueryRowContext(ctx,
		s.sql("SELECT id FROM kv WHERE id NOT IN ("+placeholders+") ORDER BY id LIMIT 1"),
		args...,
	).Scan(&kvKey)
	if err == nil {
		traces = append(traces, "kv:"+kvKey)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("check database kv state: %w", err)
	}

	for _, table := range installTables {
		var exists int
		err := q.QueryRowContext(ctx, "SELECT 1 FROM "+table+" LIMIT 1").Scan(&exists)
		if err == nil {
			traces = append(traces, table)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("check database table %s: %w", table, err)
		}
	}
	return traces, nil
}

// GetValuesOrStateTraces reads the requested kv keys from a single read-only
// snapshot. If none of keys are present, it also checks StateTraces (excluding
// keys and lead.token) inside that same snapshot so concurrent standbys never
// observe a half-committed atomic bootstrap across separate queries.
func (s *Store) GetValuesOrStateTraces(ctx context.Context, keys ...string) (map[string][]byte, []string, error) {
	opts := &sql.TxOptions{ReadOnly: true}
	if s.postgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	t, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return nil, nil, err
	}
	defer t.Rollback()
	vals, err := s.getValues(ctx, t, keys...)
	if err != nil {
		return nil, nil, err
	}
	if len(vals) > 0 {
		return vals, nil, nil
	}
	traces, err := s.stateTraces(ctx, t, keys...)
	if err != nil {
		return nil, nil, err
	}
	return vals, traces, nil
}
