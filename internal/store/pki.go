package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// GetValues returns the stored kv values for keys from a single query snapshot.
// Missing keys are omitted from the returned map. It performs no writes and is
// safe to call on standbys before taking leadership.
func (s *Store) GetValues(ctx context.Context, keys ...string) (map[string][]byte, error) {
	return s.getValues(ctx, s.db, keys...)
}

func (s *Store) getValues(ctx context.Context, q querier, keys ...string) (map[string][]byte, error) {
	out := make(map[string][]byte, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	placeholders := strings.Repeat("?, ", len(keys)-1) + "?"
	args := make([]any, len(keys))
	for i, k := range keys {
		args[i] = k
	}
	rows, err := q.QueryContext(ctx, s.sql("SELECT id, value FROM kv WHERE id IN ("+placeholders+")"), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var val []byte
		if err := rows.Scan(&id, &val); err != nil {
			return nil, err
		}
		out[id] = val
	}
	return out, rows.Err()
}

// PutValuesIfAbsent inserts all entries in values inside a single fenced
// transaction. If any key already exists, nothing is written and ErrExists is
// returned.
func (s *Store) PutValuesIfAbsent(ctx context.Context, values map[string][]byte) error {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for k, v := range values {
		if k == leadTokenKey {
			return fmt.Errorf("key %q is reserved", leadTokenKey)
		}
		if v == nil {
			return fmt.Errorf("key %q value must not be nil", k)
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return s.tx(ctx, func(q querier) error {
		stmt := s.sql("INSERT INTO kv (id, value) VALUES (?, ?) ON CONFLICT (id) DO NOTHING")
		for _, k := range keys {
			res, err := s.execOn(ctx, q, stmt, k, values[k])
			if err != nil {
				return s.wrap(err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				return fmt.Errorf("%w: key %q", ErrExists, k)
			}
		}
		return nil
	})
}
