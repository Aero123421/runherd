package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

type schemaTable struct {
	name    string
	columns []string
}

// recoverySchemas lists the tables and columns introduced or added by each
// migration version (1-indexed: entry i corresponds to migrations[i]).
var recoverySchemas = [][]schemaTable{
	// Version 1.
	{
		{name: "kv", columns: []string{"id", "value"}},
		{name: "agents", columns: []string{"id", "doc", "name"}},
		{name: "join_tokens", columns: []string{"id", "doc", "expires_at"}},
		{name: "targets", columns: []string{"id", "doc", "url"}},
		{name: "scale_sets", columns: []string{"id", "doc", "target_id", "label"}},
		{name: "jobs", columns: []string{"id", "doc", "scale_set_id", "request_id", "state", "repo", "instance_id", "queued_at", "finished_at"}},
		{name: "instances", columns: []string{"id", "doc", "state", "agent_id", "scale_set_id", "runner", "leftover", "created_at"}},
		{name: "apps", columns: []string{"id", "doc", "name"}},
		{name: "tokens", columns: []string{"id", "doc", "hash"}},
		{name: "sessions", columns: []string{"id", "doc", "expires_at"}},
		{name: "audit", columns: []string{"seq", "at", "actor", "action", "object", "detail", "prev", "hash"}},
		{name: "cache_entries", columns: []string{"id", "kind", "repo_id", "scope", "key", "version", "repo", "shared", "digest", "size", "meta", "created_at", "used_at", "lost_since"}},
		{name: "cache_uploads", columns: []string{"id", "agent_id", "instance_id", "kind", "repo_id", "scope", "key", "version", "repo", "shared", "meta", "expires_at"}},
		{name: "cache_blobs", columns: []string{"digest", "agent_id", "tier", "size", "unused_since"}},
		{name: "cache_days", columns: []string{"day", "repo", "hits", "misses"}},
		{name: "images", columns: []string{"id", "doc", "name", "created_at"}},
	},
}

func requiredRecoveryTables(version int) []schemaTable {
	var tables []schemaTable
	index := make(map[string]int)
	for v := 0; v < version && v < len(recoverySchemas); v++ {
		for _, tbl := range recoverySchemas[v] {
			if idx, ok := index[tbl.name]; ok {
				seen := make(map[string]bool, len(tables[idx].columns))
				for _, col := range tables[idx].columns {
					seen[col] = true
				}
				for _, col := range tbl.columns {
					if !seen[col] {
						tables[idx].columns = append(tables[idx].columns, col)
						seen[col] = true
					}
				}
				continue
			}
			cols := make([]string, len(tbl.columns))
			copy(cols, tbl.columns)
			index[tbl.name] = len(tables)
			tables = append(tables, schemaTable{name: tbl.name, columns: cols})
		}
	}
	return tables
}

// OpenExisting opens an already-initialized SQLite or PostgreSQL database
// without creating a file, changing the SQLite journal mode, or running
// migrations. For SQLite it also verifies integrity with PRAGMA quick_check.
// It is intended for explicit recovery mode.
func OpenExisting(ctx context.Context, address, path string) (*Store, error) {
	return openStore(ctx, address, path, openRecovery)
}

func (s *Store) readSchemaVersion(ctx context.Context, label string) (int, error) {
	var have int
	if err := s.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_version").Scan(&have); err != nil {
		return 0, fmt.Errorf("%s is not an initialized Runherd database: %w", label, err)
	}
	return have, nil
}

func (s *Store) checkRecoverySchema(ctx context.Context) error {
	have, err := s.readSchemaVersion(ctx, "recovery database")
	if err != nil {
		return err
	}
	if have < 1 || have > len(migrations) || have > len(recoverySchemas) {
		return fmt.Errorf("recovery database schema version %d is incompatible (expected 1..%d)", have, len(migrations))
	}
	return s.checkSchemaTables(ctx, "recovery database", have)
}

func (s *Store) checkManagedSchema(ctx context.Context) error {
	have, err := s.readSchemaVersion(ctx, "database")
	if err != nil {
		return err
	}
	if have < 1 {
		return fmt.Errorf("database %s is not an initialized Runherd database (schema version %d)", s.path, have)
	}
	if have > len(migrations) {
		return errors.New("the database was written by a newer version of Runherd")
	}
	if have > len(recoverySchemas) {
		return fmt.Errorf("database %s schema version %d cannot be verified (expected 1..%d)", s.path, have, len(recoverySchemas))
	}
	return s.checkSchemaTables(ctx, "database", have)
}

func (s *Store) checkSchemaTables(ctx context.Context, label string, version int) error {
	for _, tbl := range requiredRecoveryTables(version) {
		if err := s.checkSchemaTable(ctx, label, tbl); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) checkSchemaTable(ctx context.Context, label string, tbl schemaTable) error {
	rows, err := s.db.QueryContext(ctx, "SELECT "+strings.Join(tbl.columns, ", ")+" FROM "+tbl.name+" LIMIT 0")
	if err == nil {
		return rows.Close()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	trows, terr := s.db.QueryContext(ctx, "SELECT 1 FROM "+tbl.name+" LIMIT 0")
	if terr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%s is missing table %s: %w", label, tbl.name, err)
	}
	_ = trows.Close()
	for _, col := range tbl.columns {
		crows, cerr := s.db.QueryContext(ctx, "SELECT "+col+" FROM "+tbl.name+" LIMIT 0")
		if cerr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%s table %s is missing column %s: %w", label, tbl.name, col, cerr)
		}
		_ = crows.Close()
	}
	return fmt.Errorf("%s table %s schema check failed: %w", label, tbl.name, err)
}
