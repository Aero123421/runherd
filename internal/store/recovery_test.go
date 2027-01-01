package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

func TestRecoverySchemaMatchesMigrations(t *testing.T) {
	if len(recoverySchemas) != len(migrations) {
		t.Fatalf("len(recoverySchemas) = %d, want %d (update recoverySchemas with every migration)", len(recoverySchemas), len(migrations))
	}
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), File)
	s, err := Open(ctx, "", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	rows, err := s.db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name != 'schema_version' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	actual := make(map[string][]string)
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		crows, err := s.db.QueryContext(ctx, "PRAGMA table_info("+name+")")
		if err != nil {
			t.Fatal(err)
		}
		var cols []string
		for crows.Next() {
			var cid int
			var colName, colType string
			var notNull, pk int
			var dflt sql.NullString
			if err := crows.Scan(&cid, &colName, &colType, &notNull, &dflt, &pk); err != nil {
				crows.Close()
				t.Fatal(err)
			}
			cols = append(cols, colName)
		}
		if err := crows.Close(); err != nil {
			t.Fatal(err)
		}
		sort.Strings(cols)
		actual[name] = cols
	}

	required := requiredRecoveryTables(len(migrations))
	if len(required) != len(actual) {
		t.Fatalf("recovery schema has %d tables, migrated DB has %d", len(required), len(actual))
	}
	for _, tbl := range required {
		wantCols, ok := actual[tbl.name]
		if !ok {
			t.Errorf("recovery schema references unknown table %q", tbl.name)
			continue
		}
		gotCols := slices.Clone(tbl.columns)
		sort.Strings(gotCols)
		if !slices.Equal(gotCols, wantCols) {
			t.Errorf("table %q columns = %v, want %v", tbl.name, gotCols, wantCols)
		}
	}
}

func TestOpenExistingRejectsMissingTablesAndColumns(t *testing.T) {
	ctx := t.Context()
	makeDB := func(t *testing.T) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), File)
		s, err := Open(ctx, "", p)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		return p
	}
	execSQL := func(t *testing.T, p, q string) {
		t.Helper()
		db, err := sql.Open("sqlite", uri(p, "mode=rw"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, q); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}

	for _, tbl := range requiredRecoveryTables(len(migrations)) {
		t.Run("missing_table_"+tbl.name, func(t *testing.T) {
			p := makeDB(t)
			execSQL(t, p, "DROP TABLE "+tbl.name)
			s, err := OpenExisting(ctx, "", p)
			if err == nil {
				s.Close()
				t.Fatalf("OpenExisting succeeded without table %s", tbl.name)
			}
			if !strings.Contains(err.Error(), tbl.name) {
				t.Errorf("error = %q, want mention of table %q", err.Error(), tbl.name)
			}
		})
	}

	t.Run("missing_schema_version", func(t *testing.T) {
		p := makeDB(t)
		execSQL(t, p, "DROP TABLE schema_version")
		if s, err := OpenExisting(ctx, "", p); err == nil {
			s.Close()
			t.Fatal("OpenExisting succeeded without schema_version")
		}
	})

	colCases := []struct {
		table   string
		column  string
		rebuild string
	}{
		{
			table:   "cache_blobs",
			column:  "tier",
			rebuild: "DROP TABLE cache_blobs; CREATE TABLE cache_blobs (digest TEXT NOT NULL, agent_id TEXT NOT NULL, size BIGINT NOT NULL, unused_since BIGINT NOT NULL, PRIMARY KEY (digest, agent_id))",
		},
		{
			table:   "agents",
			column:  "name",
			rebuild: "DROP TABLE agents; CREATE TABLE agents (id TEXT PRIMARY KEY, doc TEXT NOT NULL)",
		},
		{
			table:   "jobs",
			column:  "finished_at",
			rebuild: "DROP TABLE jobs; CREATE TABLE jobs (id TEXT PRIMARY KEY, doc TEXT NOT NULL, scale_set_id TEXT NOT NULL, request_id BIGINT NOT NULL, state TEXT NOT NULL, repo TEXT NOT NULL, instance_id TEXT NOT NULL, queued_at BIGINT NOT NULL)",
		},
		{
			table:   "audit",
			column:  "hash",
			rebuild: "DROP TABLE audit; CREATE TABLE audit (seq BIGINT PRIMARY KEY, at BIGINT NOT NULL, actor TEXT NOT NULL, action TEXT NOT NULL, object TEXT NOT NULL, detail TEXT NOT NULL, prev TEXT NOT NULL)",
		},
		{
			table:   "kv",
			column:  "value",
			rebuild: "DROP TABLE kv; CREATE TABLE kv (id TEXT PRIMARY KEY)",
		},
	}
	for _, tc := range colCases {
		t.Run("missing_column_"+tc.table+"_"+tc.column, func(t *testing.T) {
			p := makeDB(t)
			execSQL(t, p, tc.rebuild)
			s, err := OpenExisting(ctx, "", p)
			if err == nil {
				s.Close()
				t.Fatalf("OpenExisting succeeded without %s.%s", tc.table, tc.column)
			}
			if !strings.Contains(err.Error(), tc.table) || !strings.Contains(err.Error(), tc.column) {
				t.Errorf("error = %q, want mention of table %q and column %q", err.Error(), tc.table, tc.column)
			}
		})
	}

	t.Run("bad_schema_versions", func(t *testing.T) {
		for _, q := range []string{
			"DELETE FROM schema_version",
			"UPDATE schema_version SET version = 0",
			"UPDATE schema_version SET version = -1",
			"UPDATE schema_version SET version = 99",
		} {
			p := makeDB(t)
			execSQL(t, p, q)
			if s, err := OpenExisting(ctx, "", p); err == nil {
				s.Close()
				t.Fatalf("OpenExisting succeeded after %q", q)
			}
		}
	})

	t.Run("preserves_journal_mode", func(t *testing.T) {
		srcDir := t.TempDir()
		src := filepath.Join(srcDir, File)
		s, err := Open(ctx, "", src)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		snap := filepath.Join(t.TempDir(), "snap.db")
		if err := Copy(ctx, srcDir, snap); err != nil {
			t.Fatal(err)
		}
		rs, err := OpenExisting(ctx, "", snap)
		if err != nil {
			t.Fatal(err)
		}
		var mode string
		if err := rs.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
			rs.Close()
			t.Fatal(err)
		}
		if err := rs.Close(); err != nil {
			t.Fatal(err)
		}
		if mode != "delete" {
			t.Fatalf("journal_mode = %q, want delete (OpenExisting must not switch mode)", mode)
		}
	})

	t.Run("canceled_context", func(t *testing.T) {
		p := makeDB(t)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if s, err := OpenExisting(cctx, "", p); err == nil {
			s.Close()
			t.Fatal("OpenExisting succeeded with canceled context")
		}
	})
}

func TestRequiredRecoveryTablesMergesVersions(t *testing.T) {
	orig := recoverySchemas
	t.Cleanup(func() { recoverySchemas = orig })
	recoverySchemas = [][]schemaTable{
		{
			{name: "alpha", columns: []string{"id", "a"}},
		},
		{
			{name: "alpha", columns: []string{"a", "b"}},
			{name: "beta", columns: []string{"id"}},
		},
	}
	v1 := requiredRecoveryTables(1)
	if len(v1) != 1 || v1[0].name != "alpha" || !slices.Equal(v1[0].columns, []string{"id", "a"}) {
		t.Fatalf("v1 = %+v", v1)
	}
	v2 := requiredRecoveryTables(2)
	if len(v2) != 2 || !slices.Equal(v2[0].columns, []string{"id", "a", "b"}) || v2[1].name != "beta" {
		t.Fatalf("v2 = %+v", v2)
	}
}

func TestOpenExistingRejectsCorruptSQLitePages(t *testing.T) {
	ctx := t.Context()
	p := filepath.Join(t.TempDir(), File)
	s, err := Open(ctx, "", p)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 200 {
		if err := s.Set(ctx, fmt.Sprintf("key-%04d", i), []byte(strings.Repeat("v", 200))); err != nil {
			s.Close()
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Corrupt bytes in the tail data/index page while leaving sqlite_master intact.
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 16384 {
		t.Fatalf("expected multi-page sqlite db, got %d bytes", len(raw))
	}
	for i := len(raw) - 512; i < len(raw)-256; i++ {
		raw[i] ^= 0x55
	}
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Confirm the schema-only LIMIT 0 check would pass on this damaged file.
	db, err := sql.Open("sqlite", uri(p, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := db.QueryContext(ctx, "SELECT id, value FROM kv LIMIT 0")
	if err != nil {
		db.Close()
		t.Fatalf("expected schema check to pass on corrupted leaf page, got %v", err)
	}
	_ = rows.Close()
	_ = db.Close()

	rs, err := OpenExisting(ctx, "", p)
	if err == nil {
		rs.Close()
		t.Fatal("OpenExisting succeeded on SQLite database with corrupt page")
	}
	if !strings.Contains(err.Error(), "quick_check") {
		t.Fatalf("OpenExisting error = %q, want quick_check failure", err.Error())
	}
}
