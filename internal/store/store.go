// Package store keeps the server's state in SQLite or PostgreSQL.
//
// Both databases run the same SQL. Most rows are documents: a JSON column with
// the whole struct and a few plain columns to search by, so that adding a field
// needs no migration. The cache index and the audit log are plain tables because
// their queries need it.
//
// Only one server writes at a time, see Lead. Methods never keep a transaction
// open while they wait for anything but the database.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// ErrNotFound means there is no such row.
var ErrNotFound = errors.New("not found")

// ErrExists means a unique value is already taken.
var ErrExists = errors.New("already exists")

// Store is an open database.
type Store struct {
	db       *sql.DB
	postgres bool
	path     string // SQLite file
	dsn      string // PostgreSQL address
	now      func() time.Time
}

// Open connects to a postgres:// address, or to the SQLite file at path when
// address is empty, and brings the schema up to date.
func Open(ctx context.Context, address, path string) (*Store, error) {
	s := &Store{now: func() time.Time { return time.Now().UTC() }}
	var err error
	if address != "" {
		s.postgres, s.dsn = true, address
		s.db, err = sql.Open("pgx", address)
		if err == nil {
			s.db.SetMaxOpenConns(16)
			s.db.SetConnMaxIdleTime(5 * time.Minute)
		}
	} else {
		if s.path, err = filepath.Abs(path); err != nil {
			return nil, err
		}
		q := url.Values{"_pragma": {"busy_timeout(10000)", "journal_mode(WAL)", "synchronous(FULL)", "foreign_keys(1)"}, "_txlock": {"immediate"}}
		s.db, err = sql.Open("sqlite", uri(s.path, q.Encode()))
		if err == nil {
			// SQLite has one writer anyway. One connection makes every method
			// wait its turn here instead of failing with "database is locked".
			s.db.SetMaxOpenConns(1)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := s.db.PingContext(ctx); err != nil {
		s.db.Close()
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := s.migrate(ctx); err != nil {
		s.db.Close()
		return nil, err
	}
	return s, nil
}

// uri names a database file in the way of SQLite. On Windows its path begins with
// a drive, which would be taken for a host name without the slash.
func uri(path, query string) string {
	if path = filepath.ToSlash(path); filepath.VolumeName(path) != "" {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: path, RawQuery: query}).String()
}

// Close releases the connection.
func (s *Store) Close() error { return s.db.Close() }

// Ping reports whether the database answers.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// Postgres reports which kind of database this is.
func (s *Store) Postgres() bool { return s.postgres }

// File is the name of the SQLite database in the server's data directory.
const File = "runherd.db"

// Copy writes a consistent copy of the SQLite database in dir to the new file
// path, also while a server uses it.
func Copy(ctx context.Context, dir, path string) error {
	from := filepath.Join(dir, File)
	if _, err := os.Stat(from); err != nil {
		return err
	}
	// It holds sealed secrets and everything people did.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	f.Close()
	db, err := sql.Open("sqlite", uri(from, "mode=rw&_pragma=busy_timeout(10000)"))
	if err == nil {
		_, err = db.ExecContext(ctx, "VACUUM INTO ?", path) // an empty file is fine
		err = errors.Join(err, db.Close())
	}
	if err != nil {
		os.Remove(path)
	}
	return err
}

// querier is a *sql.DB or a *sql.Tx.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// sql turns ? placeholders into $1, $2, … for PostgreSQL. No statement in this
// package has a question mark for any other reason.
func (s *Store) sql(q string) string {
	if !s.postgres {
		return q
	}
	var b strings.Builder
	n := 0
	for _, r := range q {
		if r != '?' {
			b.WriteRune(r)
			continue
		}
		n++
		b.WriteByte('$')
		b.WriteString(strconv.Itoa(n))
	}
	return b.String()
}

// tx runs fn in a transaction and commits when it returns nil.
func (s *Store) tx(ctx context.Context, fn func(q querier) error) error {
	t, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer t.Rollback()
	if err := fn(t); err != nil {
		return err
	}
	return t.Commit()
}

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromMS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v).UTC()
}

// table stores documents of type T under a text key.
type table[T any] struct {
	name string
	key  func(*T) string
	// columns are the searchable copies of fields, in the order values returns
	// them.
	columns []string
	values  func(*T) []any
}

func (t table[T]) put(ctx context.Context, s *Store, q querier, v *T) error {
	doc, err := json.Marshal(v)
	if err != nil {
		return err
	}
	cols := append([]string{"id", "doc"}, t.columns...)
	args := []any{t.key(v), string(doc)}
	if t.values != nil {
		args = append(args, t.values(v)...)
	}
	set := make([]string, 0, len(cols)-1)
	for _, c := range cols[1:] {
		set = append(set, c+" = excluded."+c)
	}
	query := "INSERT INTO " + t.name + " (" + strings.Join(cols, ", ") + ") VALUES (?" + strings.Repeat(", ?", len(cols)-1) +
		") ON CONFLICT (id) DO UPDATE SET " + strings.Join(set, ", ")
	_, err = q.ExecContext(ctx, s.sql(query), args...)
	return s.wrap(err)
}

func (t table[T]) get(ctx context.Context, s *Store, q querier, where string, args ...any) (*T, error) {
	var doc string
	err := q.QueryRowContext(ctx, s.sql("SELECT doc FROM "+t.name+" WHERE "+where), args...).Scan(&doc)
	if err != nil {
		return nil, s.wrap(err)
	}
	v := new(T)
	return v, json.Unmarshal([]byte(doc), v)
}

func (t table[T]) list(ctx context.Context, s *Store, q querier, rest string, args ...any) ([]*T, error) {
	rows, err := q.QueryContext(ctx, s.sql("SELECT doc FROM "+t.name+" "+rest), args...)
	if err != nil {
		return nil, s.wrap(err)
	}
	defer rows.Close()
	var out []*T
	for rows.Next() {
		var doc string
		if err := rows.Scan(&doc); err != nil {
			return nil, err
		}
		v := new(T)
		if err := json.Unmarshal([]byte(doc), v); err != nil {
			return nil, fmt.Errorf("%s: %w", t.name, err)
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (t table[T]) delete(ctx context.Context, s *Store, q querier, where string, args ...any) (int64, error) {
	res, err := q.ExecContext(ctx, s.sql("DELETE FROM "+t.name+" WHERE "+where), args...)
	if err != nil {
		return 0, s.wrap(err)
	}
	return res.RowsAffected()
}

// update changes one document under a lock and stores it again.
func (t table[T]) update(ctx context.Context, s *Store, id string, fn func(*T) error) (*T, error) {
	var out *T
	err := s.tx(ctx, func(q querier) error {
		where := "id = ?"
		if s.postgres {
			where += " FOR UPDATE"
		}
		v, err := t.get(ctx, s, q, where, id)
		if err != nil {
			return err
		}
		if err := fn(v); err != nil {
			return err
		}
		out = v
		return t.put(ctx, s, q, v)
	})
	return out, err
}

func (s *Store) wrap(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if isUnique(err) {
		return fmt.Errorf("%w: %w", ErrExists, err)
	}
	return err
}
