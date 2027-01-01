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
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// ErrNotFound means there is no such row.
var ErrNotFound = errors.New("not found")

// ErrExists means a unique value is already taken.
var ErrExists = errors.New("already exists")

// ErrCommitUncertain reports that a transaction reached COMMIT and failed
// without confirming whether the database committed or rolled back.
var ErrCommitUncertain = errors.New("transaction commit outcome is unknown")

var errStoreFailed = &commitUncertainError{err: errors.New("an earlier commit outcome is unknown")}

type commitUncertainError struct {
	err error
}

func (e *commitUncertainError) Error() string {
	return fmt.Sprintf("%s: %v", ErrCommitUncertain, e.err)
}

func (e *commitUncertainError) Unwrap() []error {
	return []error{ErrCommitUncertain, e.err}
}

func (e *commitUncertainError) Uncertain() bool { return true }

func commitError(err error) error {
	if err == nil {
		return nil
	}
	return &commitUncertainError{err: err}
}

// Store is an open database.
type Store struct {
	db       *sql.DB
	postgres bool
	wal      bool   // true when SQLite is open in WAL mode
	path     string // SQLite file
	dsn      string // PostgreSQL address
	now      func() time.Time
	lead     atomic.Pointer[leadState] // set only after PostgreSQL Lead succeeds
	failed   atomic.Bool               // set after COMMIT fails without PostgreSQL leadership
}

type openMode int

const (
	openCreate openMode = iota
	openRecovery
	openRecoveryVerified
	openManaged
)

// Open connects to a postgres:// address, or to the SQLite file at path when
// address is empty, and brings the schema up to date.
func Open(ctx context.Context, address, path string) (*Store, error) {
	return openStore(ctx, address, path, openCreate)
}

// OpenManaged connects to a postgres:// address like Open, or opens an
// already-initialized SQLite database at path in mode=rw without creating a
// new file. Unlike OpenExisting, it applies normal schema migrations and
// switches SQLite to WAL mode after verifying the existing schema.
func OpenManaged(ctx context.Context, address, path string) (*Store, error) {
	return openStore(ctx, address, path, openManaged)
}

func openStore(ctx context.Context, address, path string, mode openMode) (*Store, error) {
	s := &Store{now: func() time.Time { return time.Now().UTC() }}
	var err error
	if address != "" {
		s.postgres, s.dsn = true, address
		var cfg *pgx.ConnConfig
		if cfg, err = pgx.ParseConfig(address); err == nil {
			s.db = stdlib.OpenDB(*cfg, stdlib.OptionAfterConnect(func(ctx context.Context, conn *pgx.Conn) error {
				return setKeepalives(ctx, conn)
			}))
			s.db.SetMaxOpenConns(16)
			s.db.SetConnMaxIdleTime(5 * time.Minute)
		}
	} else {
		existing := mode == openRecovery || mode == openRecoveryVerified || mode == openManaged
		label := "database"
		if mode == openRecovery || mode == openRecoveryVerified {
			label = "recovery database"
		}
		if existing {
			s.path, err = resolveExistingPath(path)
			if err != nil {
				return nil, fmt.Errorf("%s %s is missing or unreadable: %w", label, path, err)
			}
		} else if _, err = os.Lstat(path); err == nil {
			// Derive the leadership lock and the SQLite sidecars from the same
			// file as OpenExisting, including when the DB itself is a link.
			if s.path, err = resolveExistingPath(path); err != nil {
				return nil, err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		} else if s.path, err = filepath.Abs(path); err != nil {
			return nil, err
		}
		q := url.Values{"_pragma": {"busy_timeout(10000)", "journal_mode(WAL)", "synchronous(FULL)", "foreign_keys(1)"}, "_txlock": {"immediate"}}
		if existing {
			info, err := os.Stat(s.path)
			if err != nil {
				return nil, fmt.Errorf("%s %s is missing or unreadable: %w", label, s.path, err)
			}
			if !info.Mode().IsRegular() || info.Size() == 0 {
				return nil, fmt.Errorf("%s %s is empty or not a regular file", label, s.path)
			}
			q = url.Values{"mode": {"rw"}, "_pragma": {"busy_timeout(10000)", "foreign_keys(1)"}}
		}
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
	if !s.postgres && mode == openManaged {
		// Verify the existing schema before switching journal mode or running
		// migrations so uninitialized or damaged files are left untouched.
		if err := s.checkManagedSchema(ctx); err != nil {
			s.db.Close()
			return nil, err
		}
		if err := s.db.Close(); err != nil {
			return nil, fmt.Errorf("open database: %w", err)
		}
		q := url.Values{"mode": {"rw"}, "_pragma": {"busy_timeout(10000)", "journal_mode(WAL)", "synchronous(FULL)", "foreign_keys(1)"}, "_txlock": {"immediate"}}
		s.db, err = sql.Open("sqlite", uri(s.path, q.Encode()))
		if err != nil {
			return nil, fmt.Errorf("open database: %w", err)
		}
		s.db.SetMaxOpenConns(1)
		if err := s.db.PingContext(ctx); err != nil {
			s.db.Close()
			return nil, fmt.Errorf("open database: %w", err)
		}
	}
	if mode == openRecovery || mode == openRecoveryVerified {
		err = s.checkRecoverySchema(ctx)
		if err == nil && mode == openRecovery && !s.postgres {
			if qerr := quickCheckDB(ctx, s.db); qerr != nil {
				err = fmt.Errorf("recovery database %s: %w", s.path, qerr)
			}
		}
	} else {
		err = s.migrate(ctx)
	}
	if err != nil {
		s.db.Close()
		return nil, err
	}
	if !s.postgres && mode != openRecovery && mode != openRecoveryVerified {
		var mode string
		if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err == nil {
			s.wal = strings.EqualFold(mode, "wal")
		}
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
// path, also while a server uses it. It stages the snapshot privately on the
// destination filesystem, checks it with PRAGMA quick_check, and publishes it
// atomically without replacing any existing path (including symlinks).
func Copy(ctx context.Context, dir, path string) error {
	return CopyChecked(ctx, dir, path, nil)
}

// CopyChecked behaves like Copy and also runs check on the staged snapshot
// path before publishing it. If PRAGMA quick_check or check fails, nothing is
// published.
func CopyChecked(ctx context.Context, dir, path string, check func(ctx context.Context, snapshotPath string) error) error {
	return copySnapshot(ctx, dir, path, quickCheck, check)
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

// exec runs a single write statement, wrapped in a fenced transaction while
// this store holds PostgreSQL leadership.
func (s *Store) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	ls := s.lead.Load()
	if ls == nil {
		if s.failed.Load() {
			return nil, errStoreFailed
		}
		return s.db.ExecContext(ctx, query, args...)
	}
	if ls.lost {
		return nil, ErrNotLeader
	}
	var res sql.Result
	err := s.tx(ctx, func(q querier) error {
		var err error
		res, err = q.ExecContext(ctx, query, args...)
		return err
	})
	return res, err
}

func (s *Store) execOn(ctx context.Context, q querier, query string, args ...any) (sql.Result, error) {
	if q == s.db {
		return s.exec(ctx, query, args...)
	}
	return q.ExecContext(ctx, query, args...)
}

// commitTimeout bounds how long COMMIT may wait on a stalled database after
// caller cancellation has been detached. Exceeding it fails closed (drops
// PostgreSQL leadership and returns ErrCommitUncertain).
var commitTimeout = 30 * time.Second

// tx runs fn in a transaction and commits when it returns nil. While this store
// holds PostgreSQL leadership, it checks the leadership token under a shared row
// lock before running fn and drops leadership if COMMIT fails.
func (s *Store) tx(ctx context.Context, fn func(q querier) error) error {
	return s.txOpts(ctx, nil, fn)
}

// txOpts is like tx with explicit transaction options. The underlying
// transaction uses a detached context so caller cancellation can abort work
// before COMMIT without losing leadership, while a COMMIT that has already
// begun is allowed to finish instead of being canceled by the caller.
func (s *Store) txOpts(ctx context.Context, opts *sql.TxOptions, fn func(q querier) error) error {
	ls := s.lead.Load()
	if ls != nil && ls.lost {
		return ErrNotLeader
	}
	if ls == nil && s.failed.Load() {
		return errStoreFailed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	txCtx, cancelTx := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelTx()
	stop := context.AfterFunc(ctx, cancelTx)
	defer stop()

	t, err := s.db.BeginTx(txCtx, opts)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return err
	}
	defer t.Rollback()
	if ls != nil {
		if err := s.checkLead(txCtx, t, ls); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ErrNotLeader) {
				return ctxErr
			}
			return err
		}
	}
	if err := fn(t); err != nil {
		// Cancellation can roll back the transaction or close its connection
		// while the callback is still issuing statements. No COMMIT was sent.
		if ctxErr := ctx.Err(); ctxErr != nil && (errors.Is(err, sql.ErrTxDone) || errors.Is(err, driver.ErrBadConn)) {
			return ctxErr
		}
		return err
	}
	if !stop() || ctx.Err() != nil {
		return ctx.Err()
	}
	commitTimer := time.AfterFunc(commitTimeout, cancelTx)
	err = t.Commit()
	commitTimer.Stop()
	if err != nil {
		if ls != nil {
			s.loseLead(ls)
		} else {
			s.failed.Store(true)
		}
		return commitError(err)
	}
	return nil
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
	_, err = s.execOn(ctx, q, s.sql(query), args...)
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
	res, err := s.execOn(ctx, q, s.sql("DELETE FROM "+t.name+" WHERE "+where), args...)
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
