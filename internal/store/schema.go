package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// migrations run once each, in order. Never change one that has been released;
// add another. Tables that belong to one part of the server stand next to the
// methods for them.
var migrations = []string{
	`
CREATE TABLE kv (id TEXT PRIMARY KEY, value BYTES NOT NULL);

CREATE TABLE agents      (id TEXT PRIMARY KEY, doc TEXT NOT NULL, name TEXT NOT NULL UNIQUE);
CREATE TABLE join_tokens (id TEXT PRIMARY KEY, doc TEXT NOT NULL, expires_at BIGINT NOT NULL);
CREATE TABLE targets     (id TEXT PRIMARY KEY, doc TEXT NOT NULL, url TEXT NOT NULL UNIQUE);
CREATE TABLE scale_sets  (id TEXT PRIMARY KEY, doc TEXT NOT NULL, target_id TEXT NOT NULL, label TEXT NOT NULL, UNIQUE (target_id, label));

CREATE TABLE jobs (
	id TEXT PRIMARY KEY, doc TEXT NOT NULL,
	scale_set_id TEXT NOT NULL, request_id BIGINT NOT NULL,
	state TEXT NOT NULL, repo TEXT NOT NULL, instance_id TEXT NOT NULL,
	queued_at BIGINT NOT NULL, finished_at BIGINT NOT NULL,
	UNIQUE (scale_set_id, request_id)
);
CREATE INDEX jobs_state ON jobs (state, queued_at);
CREATE INDEX jobs_queued ON jobs (queued_at);
CREATE INDEX jobs_instance ON jobs (instance_id);

CREATE TABLE instances (
	id TEXT PRIMARY KEY, doc TEXT NOT NULL,
	state TEXT NOT NULL, agent_id TEXT NOT NULL, scale_set_id TEXT NOT NULL,
	runner TEXT NOT NULL, leftover INTEGER NOT NULL,
	created_at BIGINT NOT NULL
);
CREATE INDEX instances_state ON instances (state);
CREATE INDEX instances_runner ON instances (runner);
CREATE INDEX instances_leftover ON instances (leftover, scale_set_id);
CREATE INDEX instances_created ON instances (created_at);
` + schemaApps + schemaAuth + schemaAudit + schemaCache + schemaImages,
}

// EnsureCacheIndexes runs on the normal leader before it serves requests.
// A standby opening the database must not take table locks on a live cache.
// These indexes are compatible with earlier binaries and need no schema bump.
func (s *Store) EnsureCacheIndexes(ctx context.Context) error {
	return s.tx(ctx, func(q querier) error {
		for _, stmt := range []string{
			"CREATE INDEX IF NOT EXISTS cache_blobs_agent_digest ON cache_blobs (agent_id, digest)",
			"CREATE INDEX IF NOT EXISTS cache_blobs_agent_unused ON cache_blobs (agent_id, unused_since, digest) WHERE unused_since > 0",
			"CREATE INDEX IF NOT EXISTS cache_entries_lost ON cache_entries (lost_since) WHERE lost_since > 0",
			"DROP INDEX IF EXISTS cache_blobs_agent",
		} {
			if _, err := q.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("prepare cache indexes: %w", err)
			}
		}
		return nil
	})
}

// EnsureSessionIndexes runs on the normal leader before it serves requests.
// A standby opening the database must not take table locks on live sessions.
// These indexes are compatible with earlier binaries and need no schema bump.
func (s *Store) EnsureSessionIndexes(ctx context.Context) error {
	stmts := []string{
		"CREATE INDEX IF NOT EXISTS sessions_expires ON sessions (expires_at)",
	}
	if s.postgres {
		// Extract the opaque base64url OIDC hashes without casting the whole
		// document to json/jsonb, which can fail on \u0000 escapes in unsanitized
		// fields such as Groups.
		stmts = append(stmts,
			`CREATE INDEX IF NOT EXISTS sessions_oidc_sub ON sessions ((`+pgOIDCSubExpr+`), expires_at) WHERE `+pgOIDCSubExpr+` IS NOT NULL`,
			`CREATE INDEX IF NOT EXISTS sessions_oidc_sid ON sessions ((`+pgOIDCSIDExpr+`), expires_at) WHERE `+pgOIDCSIDExpr+` IS NOT NULL`,
		)
	} else {
		stmts = append(stmts,
			`CREATE INDEX IF NOT EXISTS sessions_oidc_sub ON sessions (`+sqliteOIDCSubExpr+`, expires_at) WHERE `+sqliteOIDCSubExpr+` IS NOT NULL`,
			`CREATE INDEX IF NOT EXISTS sessions_oidc_sid ON sessions (`+sqliteOIDCSIDExpr+`, expires_at) WHERE `+sqliteOIDCSIDExpr+` IS NOT NULL`,
		)
	}
	return s.tx(ctx, func(q querier) error {
		for _, stmt := range stmts {
			if _, err := q.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("prepare session indexes: %w", err)
			}
		}
		return nil
	})
}

// EnsureUsageIndexes runs on the normal leader before it serves requests.
// A standby opening the database must not take table locks on live jobs.
// This index is compatible with earlier binaries and needs no schema bump.
func (s *Store) EnsureUsageIndexes(ctx context.Context) error {
	return s.tx(ctx, func(q querier) error {
		if _, err := q.ExecContext(ctx, "CREATE INDEX IF NOT EXISTS jobs_finished ON jobs (state, finished_at) WHERE finished_at > 0"); err != nil {
			return fmt.Errorf("prepare usage indexes: %w", err)
		}
		return nil
	})
}

func (s *Store) migrate(ctx context.Context) error {
	types := strings.NewReplacer("SERIALKEY", "INTEGER PRIMARY KEY AUTOINCREMENT", "BYTES", "BLOB", "BYTEORDER", "TEXT")
	if s.postgres {
		types = strings.NewReplacer("SERIALKEY", "BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY", "BYTES", "BYTEA", "BYTEORDER", `TEXT COLLATE "C"`)
	}
	return s.tx(ctx, func(q querier) error {
		if s.postgres {
			// A waiter must see the first server's DDL after taking the lock,
			// even if this role defaults to repeatable read or serializable.
			if _, err := q.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
				return err
			}
			if _, err := q.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", int64(lockMigrate)); err != nil {
				return err
			}
		}
		if _, err := q.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS schema_version (version INTEGER NOT NULL)"); err != nil {
			return fmt.Errorf("prepare database: %w", err)
		}
		var have int
		if err := q.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_version").Scan(&have); err != nil {
			return err
		}
		if have > len(migrations) {
			return errors.New("the database was written by a newer version of Runherd")
		}
		if have < 0 {
			return fmt.Errorf("the database has an invalid schema version %d", have)
		}
		for i := have; i < len(migrations); i++ {
			for stmt := range strings.SplitSeq(migrations[i], ";\n") {
				if strings.TrimSpace(stmt) == "" {
					continue
				}
				if _, err := q.ExecContext(ctx, types.Replace(stmt)); err != nil {
					return fmt.Errorf("migration %d: %w", i+1, err)
				}
			}
			if _, err := q.ExecContext(ctx, s.sql("INSERT INTO schema_version (version) VALUES (?)"), i+1); err != nil {
				return err
			}
		}
		return nil
	})
}
