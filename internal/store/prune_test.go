package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/id"
)

type pruneDeleteRec struct {
	query string
	rows  int64
	inTx  bool
}

type pruneRecorder struct {
	mu        sync.Mutex
	begins    int
	commits   int
	rollbacks int
	deletes   []pruneDeleteRec
	onCommit  func(last pruneDeleteRec)
}

func (r *pruneRecorder) snapshot() (begins, commits, rollbacks int, deletes []pruneDeleteRec) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.begins, r.commits, r.rollbacks, slices.Clone(r.deletes)
}

func (r *pruneRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.begins, r.commits, r.rollbacks, r.deletes = 0, 0, 0, nil
}

type recConnector struct {
	drv driver.Driver
	dsn string
	rec *pruneRecorder
}

func (c *recConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &recConn{Conn: conn, rec: c.rec}, nil
}

func (c *recConnector) Driver() driver.Driver { return c.drv }

type recConn struct {
	driver.Conn
	rec  *pruneRecorder
	inTx bool
	last pruneDeleteRec
}

func (c *recConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *recConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	b, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("the test database must support BeginTx")
	}
	tx, err := b.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.inTx = true
	c.last = pruneDeleteRec{}
	c.rec.mu.Lock()
	c.rec.begins++
	c.rec.mu.Unlock()
	return &recTx{Tx: tx, conn: c}, nil
}

func (c *recConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	ex, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	res, err := ex.ExecContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(query, "DELETE ") {
		n, _ := res.RowsAffected()
		rec := pruneDeleteRec{query: query, rows: n, inTx: c.inTx}
		c.last = rec
		c.rec.mu.Lock()
		c.rec.deletes = append(c.rec.deletes, rec)
		c.rec.mu.Unlock()
	}
	return res, nil
}

func (c *recConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return q.QueryContext(ctx, query, args)
}

type recTx struct {
	driver.Tx
	conn *recConn
}

func (t *recTx) Commit() error {
	err := t.Tx.Commit()
	last := t.conn.last
	t.conn.inTx = false
	t.conn.last = pruneDeleteRec{}
	if err != nil {
		return err
	}
	t.conn.rec.mu.Lock()
	t.conn.rec.commits++
	cb := t.conn.rec.onCommit
	t.conn.rec.mu.Unlock()
	if cb != nil && last.query != "" {
		cb(last)
	}
	return nil
}

func (t *recTx) Rollback() error {
	t.conn.inTx = false
	t.conn.last = pruneDeleteRec{}
	t.conn.rec.mu.Lock()
	t.conn.rec.rollbacks++
	t.conn.rec.mu.Unlock()
	return t.Tx.Rollback()
}

func openRecordedSQLite(t *testing.T, rec *pruneRecorder) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), File)
	base, err := Open(t.Context(), "", path)
	if err != nil {
		t.Fatal(err)
	}
	drv := base.db.Driver()
	if err := base.Close(); err != nil {
		t.Fatal(err)
	}
	q := url.Values{"_pragma": {"busy_timeout(10000)", "journal_mode(WAL)", "synchronous(FULL)", "foreign_keys(1)"}, "_txlock": {"immediate"}}
	db := sql.OpenDB(&recConnector{drv: drv, dsn: uri(path, q.Encode()), rec: rec})
	db.SetMaxOpenConns(1)
	s := &Store{db: db, path: path, now: func() time.Time { return time.Now().UTC() }}
	t.Cleanup(func() { s.Close() })
	return s, path
}

func seedPruneFixture(t *testing.T, s *Store, before, now time.Time, eligible int) {
	t.Helper()
	oldTime := before.Add(-time.Hour)
	expiredAt := now.Add(-time.Hour)
	err := s.tx(t.Context(), func(q querier) error {
		for i := range eligible {
			if err := jobs.put(t.Context(), s, q, &Job{
				ID:         fmt.Sprintf("job-drop-%04d", i),
				ScaleSetID: "s1",
				RequestID:  int64(i + 1),
				State:      api.JobCompleted,
				Repo:       "org/repo",
				QueuedAt:   oldTime,
				FinishedAt: oldTime,
			}); err != nil {
				return err
			}
			if err := instances.put(t.Context(), s, q, &Instance{
				ID:        fmt.Sprintf("ins-drop-%04d", i),
				State:     api.InstanceGone,
				CreatedAt: oldTime,
			}); err != nil {
				return err
			}
			if err := joinTokens.put(t.Context(), s, q, &JoinToken{
				ID:        fmt.Sprintf("jt-drop-%04d", i),
				ExpiresAt: expiredAt,
			}); err != nil {
				return err
			}
			if err := sessions.put(t.Context(), s, q, &Session{
				ID:        fmt.Sprintf("ses-drop-%04d", i),
				ExpiresAt: expiredAt,
			}); err != nil {
				return err
			}
		}
		keepJobs := []*Job{
			{ID: "job-keep-queued", ScaleSetID: "s1", RequestID: 100001, State: api.JobQueued, QueuedAt: oldTime, FinishedAt: oldTime},
			{ID: "job-keep-running", ScaleSetID: "s1", RequestID: 100002, State: api.JobRunning, QueuedAt: oldTime, FinishedAt: oldTime},
			{ID: "job-keep-queued-eq", ScaleSetID: "s1", RequestID: 100003, State: api.JobCompleted, QueuedAt: before, FinishedAt: oldTime},
			{ID: "job-keep-finished-eq", ScaleSetID: "s1", RequestID: 100004, State: api.JobCompleted, QueuedAt: oldTime, FinishedAt: before},
			{ID: "job-keep-finished-new", ScaleSetID: "s1", RequestID: 100005, State: api.JobCompleted, QueuedAt: oldTime, FinishedAt: before.Add(time.Second)},
		}
		for _, j := range keepJobs {
			if err := jobs.put(t.Context(), s, q, j); err != nil {
				return err
			}
		}
		keepInstances := []*Instance{
			{ID: "ins-keep-running", State: api.InstanceRunning, CreatedAt: oldTime},
			{ID: "ins-keep-ending", State: api.InstanceEnding, CreatedAt: oldTime},
			{ID: "ins-keep-created-eq", State: api.InstanceGone, CreatedAt: before},
			{ID: "ins-keep-created-new", State: api.InstanceGone, CreatedAt: before.Add(time.Second)},
			{ID: "ins-keep-finished-eq", State: api.InstanceGone, CreatedAt: oldTime, FinishedAt: before},
			{ID: "ins-keep-finished-new", State: api.InstanceGone, CreatedAt: oldTime, FinishedAt: before.Add(time.Second)},
			{ID: "ins-keep-gone-eq", State: api.InstanceGone, CreatedAt: oldTime, FinishedAt: oldTime, GoneAt: before},
			{ID: "ins-keep-gone-new", State: api.InstanceGone, CreatedAt: oldTime, FinishedAt: oldTime, GoneAt: before.Add(time.Second)},
		}
		for _, ins := range keepInstances {
			if err := instances.put(t.Context(), s, q, ins); err != nil {
				return err
			}
		}
		for _, jt := range []*JoinToken{
			{ID: "jt-keep-eq", ExpiresAt: now},
			{ID: "jt-keep-new", ExpiresAt: now.Add(time.Second)},
		} {
			if err := joinTokens.put(t.Context(), s, q, jt); err != nil {
				return err
			}
		}
		for _, ses := range []*Session{
			{ID: "ses-keep-eq", ExpiresAt: now},
			{ID: "ses-keep-new", ExpiresAt: now.Add(time.Second)},
		} {
			if err := sessions.put(t.Context(), s, q, ses); err != nil {
				return err
			}
		}
		return tokens.put(t.Context(), s, q, &Token{Token: api.Token{ID: "tok-keep", Name: "keep"}, Hash: "h-keep"})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func tableIDs(t *testing.T, s *Store, name string) []string {
	t.Helper()
	rows, err := s.db.QueryContext(t.Context(), "SELECT id FROM "+name+" ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func countTableRows(t *testing.T, s *Store, name string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func assertRetainedOnly(t *testing.T, s *Store) {
	t.Helper()
	checks := map[string][]string{
		"jobs":        {"job-keep-finished-eq", "job-keep-finished-new", "job-keep-queued", "job-keep-queued-eq", "job-keep-running"},
		"instances":   {"ins-keep-created-eq", "ins-keep-created-new", "ins-keep-ending", "ins-keep-finished-eq", "ins-keep-finished-new", "ins-keep-gone-eq", "ins-keep-gone-new", "ins-keep-running"},
		"join_tokens": {"jt-keep-eq", "jt-keep-new"},
		"sessions":    {"ses-keep-eq", "ses-keep-new"},
		"tokens":      {"tok-keep"},
	}
	for table, want := range checks {
		got := tableIDs(t, s, table)
		if !slices.Equal(got, want) {
			t.Errorf("%s remaining IDs = %v, want %v", table, got, want)
		}
	}
}

func TestPruneBatchesAndRetention(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	before := now.Add(-30 * 24 * time.Hour)
	const tail = 37
	const eligible = 2*pruneBatch + tail

	rec := &pruneRecorder{}
	s, _ := openRecordedSQLite(t, rec)
	s.SetNow(func() time.Time { return now })
	seedPruneFixture(t, s, before, now, eligible)
	rec.reset()

	if err := s.Prune(t.Context(), before); err != nil {
		t.Fatal(err)
	}

	begins, commits, rollbacks, deletes := rec.snapshot()
	if rollbacks != 0 {
		t.Fatalf("unexpected rollbacks: %d", rollbacks)
	}
	wantQueries := map[string]string{
		"jobs":        "DELETE FROM jobs WHERE id IN (SELECT id FROM jobs WHERE state = ? AND queued_at < ? AND finished_at < ? LIMIT ?) AND state = ? AND queued_at < ? AND finished_at < ?",
		"join_tokens": "DELETE FROM join_tokens WHERE id IN (SELECT id FROM join_tokens WHERE expires_at < ? LIMIT ?) AND expires_at < ?",
		"sessions":    "DELETE FROM sessions WHERE id IN (SELECT id FROM sessions WHERE expires_at < ? LIMIT ?) AND expires_at < ?",
	}
	byTable := map[string][]int64{}
	var instanceRows []int64
	for _, d := range deletes {
		if !d.inTx {
			t.Errorf("DELETE ran outside transaction: %s", d.query)
		}
		if d.rows > pruneBatch {
			t.Errorf("DELETE affected %d rows (> pruneBatch %d): %s", d.rows, pruneBatch, d.query)
		}
		if strings.HasPrefix(d.query, "DELETE FROM instances WHERE state = ? AND leftover = ? AND id IN (") {
			instanceRows = append(instanceRows, d.rows)
			continue
		}
		matched := ""
		for table, want := range wantQueries {
			if d.query == want {
				matched = table
				break
			}
		}
		if matched == "" {
			t.Errorf("unexpected DELETE SQL: %s", d.query)
			continue
		}
		byTable[matched] = append(byTable[matched], d.rows)
	}
	wantRows := []int64{pruneBatch, pruneBatch, tail, 0}
	for table := range wantQueries {
		if !slices.Equal(byTable[table], wantRows) {
			t.Errorf("%s batch rows = %v, want %v", table, byTable[table], wantRows)
		}
	}
	wantInstRows := []int64{pruneBatch, pruneBatch, tail}
	if !slices.Equal(instanceRows, wantInstRows) {
		t.Errorf("instances batch rows = %v, want %v", instanceRows, wantInstRows)
	}
	// The final instances batch reads the tail eligible rows alongside the kept old-created rows (< pruneBatch),
	// so it deletes the tail and finishes in 3 transactions without an extra empty pass.
	if begins != len(deletes) || commits != len(deletes) {
		t.Errorf("tx counts: begins=%d commits=%d deletes=%d, want all equal", begins, commits, len(deletes))
	}
	assertRetainedOnly(t, s)

	// Rerun is idempotent and runs one empty confirmation batch per pruneTable table plus one instances scan.
	rec.reset()
	if err := s.Prune(t.Context(), before); err != nil {
		t.Fatal(err)
	}
	begins, commits, rollbacks, deletes = rec.snapshot()
	if begins != 4 || commits != 4 || rollbacks != 0 || len(deletes) != 3 {
		t.Errorf("idempotent rerun tx stats: begins=%d commits=%d rollbacks=%d deletes=%d, want 4/4/0/3", begins, commits, rollbacks, len(deletes))
	}
	for _, d := range deletes {
		if d.rows != 0 {
			t.Errorf("idempotent rerun deleted %d rows for %s", d.rows, d.query)
		}
	}
	assertRetainedOnly(t, s)
}

func TestPruneCancellation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	before := now.Add(-30 * 24 * time.Hour)
	const tail = 17
	const eligible = 2*pruneBatch + tail

	t.Run("pre_canceled", func(t *testing.T) {
		rec := &pruneRecorder{}
		s, _ := openRecordedSQLite(t, rec)
		s.SetNow(func() time.Time { return now })
		seedPruneFixture(t, s, before, now, 10)
		rec.reset()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := s.Prune(ctx, before); !errors.Is(err, context.Canceled) {
			t.Fatalf("Prune(canceled) = %v, want context.Canceled", err)
		}
		begins, _, _, deletes := rec.snapshot()
		if begins != 0 || len(deletes) != 0 {
			t.Fatalf("pre-canceled Prune started %d tx / %d deletes", begins, len(deletes))
		}
		if got := countTableRows(t, s, "jobs"); got != 15 {
			t.Fatalf("jobs count = %d, want 15", got)
		}
	})

	t.Run("after_first_jobs_batch", func(t *testing.T) {
		rec := &pruneRecorder{}
		s, _ := openRecordedSQLite(t, rec)
		s.SetNow(func() time.Time { return now })
		seedPruneFixture(t, s, before, now, eligible)
		rec.reset()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		rec.onCommit = func(last pruneDeleteRec) {
			if strings.HasPrefix(last.query, "DELETE FROM jobs ") {
				cancel()
			}
		}
		if err := s.Prune(ctx, before); !errors.Is(err, context.Canceled) {
			t.Fatalf("Prune = %v, want context.Canceled", err)
		}
		// Batch 1 committed before cancellation; remaining rows and later tables stay.
		if got, want := countTableRows(t, s, "jobs"), eligible-pruneBatch+5; got != want {
			t.Fatalf("jobs after cancel = %d, want %d", got, want)
		}
		if got, want := countTableRows(t, s, "instances"), eligible+8; got != want {
			t.Fatalf("instances after cancel = %d, want %d", got, want)
		}
		if got, want := countTableRows(t, s, "join_tokens"), eligible+2; got != want {
			t.Fatalf("join_tokens after cancel = %d, want %d", got, want)
		}
		if got, want := countTableRows(t, s, "sessions"), eligible+2; got != want {
			t.Fatalf("sessions after cancel = %d, want %d", got, want)
		}

		// Idempotent rerun removes everything remaining and preserves retained rows.
		rec.mu.Lock()
		rec.onCommit = nil
		rec.mu.Unlock()
		if err := s.Prune(t.Context(), before); err != nil {
			t.Fatalf("rerun Prune = %v", err)
		}
		assertRetainedOnly(t, s)
	})

	t.Run("after_first_join_tokens_batch", func(t *testing.T) {
		rec := &pruneRecorder{}
		s, _ := openRecordedSQLite(t, rec)
		s.SetNow(func() time.Time { return now })
		seedPruneFixture(t, s, before, now, eligible)
		rec.reset()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		rec.onCommit = func(last pruneDeleteRec) {
			if strings.HasPrefix(last.query, "DELETE FROM join_tokens ") {
				cancel()
			}
		}
		if err := s.Prune(ctx, before); !errors.Is(err, context.Canceled) {
			t.Fatalf("Prune = %v, want context.Canceled", err)
		}
		if got := countTableRows(t, s, "jobs"); got != 5 {
			t.Fatalf("jobs after cancel = %d, want 5", got)
		}
		if got := countTableRows(t, s, "instances"); got != 8 {
			t.Fatalf("instances after cancel = %d, want 8", got)
		}
		if got, want := countTableRows(t, s, "join_tokens"), eligible-pruneBatch+2; got != want {
			t.Fatalf("join_tokens after cancel = %d, want %d", got, want)
		}
		if got, want := countTableRows(t, s, "sessions"), eligible+2; got != want {
			t.Fatalf("sessions after cancel = %d, want %d", got, want)
		}

		rec.mu.Lock()
		rec.onCommit = nil
		rec.mu.Unlock()
		if err := s.Prune(t.Context(), before); err != nil {
			t.Fatalf("rerun Prune = %v", err)
		}
		assertRetainedOnly(t, s)
	})
}

type fakePGEvent struct {
	op    string
	query string
	args  int
}

type fakePGState struct {
	mu            sync.Mutex
	events        []fakePGEvent
	fenceCalls    int
	loseOnFence   int
	deleteBatches int
}

type fakePGConnector struct{ st *fakePGState }

func (c *fakePGConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakePGConn{st: c.st}, nil
}
func (c *fakePGConnector) Driver() driver.Driver { return nil }

type fakePGConn struct{ st *fakePGState }

func (c *fakePGConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *fakePGConn) Close() error                        { return nil }
func (c *fakePGConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *fakePGConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.st.mu.Lock()
	c.st.events = append(c.st.events, fakePGEvent{op: "begin"})
	c.st.mu.Unlock()
	return &fakePGTx{st: c.st}, nil
}
func (c *fakePGConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	c.st.fenceCalls++
	c.st.events = append(c.st.events, fakePGEvent{op: "query", query: query, args: len(args)})
	if c.st.fenceCalls == c.st.loseOnFence {
		return &fakePGRows{done: true}, nil
	}
	return &fakePGRows{}, nil
}
func (c *fakePGConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	c.st.deleteBatches++
	c.st.events = append(c.st.events, fakePGEvent{op: "exec", query: query, args: len(args)})
	return driver.RowsAffected(pruneBatch), nil
}

type fakePGTx struct{ st *fakePGState }

func (t *fakePGTx) Commit() error {
	t.st.mu.Lock()
	t.st.events = append(t.st.events, fakePGEvent{op: "commit"})
	t.st.mu.Unlock()
	return nil
}
func (t *fakePGTx) Rollback() error {
	t.st.mu.Lock()
	t.st.events = append(t.st.events, fakePGEvent{op: "rollback"})
	t.st.mu.Unlock()
	return nil
}

type fakePGRows struct{ done bool }

func (r *fakePGRows) Columns() []string { return []string{"ok"} }
func (r *fakePGRows) Close() error      { return nil }
func (r *fakePGRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = int64(1)
	return nil
}

func TestPrunePostgresFencingPerBatch(t *testing.T) {
	st := &fakePGState{loseOnFence: 2}
	db := sql.OpenDB(&fakePGConnector{st: st})
	defer db.Close()
	ls := &leadState{token: []byte("tok"), gone: make(chan struct{})}
	s := &Store{db: db, postgres: true, now: func() time.Time { return time.Now().UTC() }}
	s.lead.Store(ls)

	err := s.Prune(t.Context(), time.Now().UTC().Add(-30*24*time.Hour))
	if !errors.Is(err, ErrNotLeader) {
		t.Fatalf("Prune after losing lead = %v, want ErrNotLeader", err)
	}
	if !s.lead.Load().lost {
		t.Fatal("lead state was not marked lost")
	}
	select {
	case <-ls.gone:
	default:
		t.Fatal("gone channel was not closed")
	}

	const (
		wantFence = "SELECT 1 FROM kv WHERE id = $1 AND value = $2 FOR SHARE"
		wantDel   = "DELETE FROM jobs WHERE id IN (SELECT id FROM jobs WHERE state = $1 AND queued_at < $2 AND finished_at < $3 LIMIT $4 FOR UPDATE) AND state = $5 AND queued_at < $6 AND finished_at < $7"
	)
	want := []fakePGEvent{
		{op: "begin"},
		{op: "query", query: wantFence, args: 2},
		{op: "exec", query: wantDel, args: 7},
		{op: "commit"},
		{op: "begin"},
		{op: "query", query: wantFence, args: 2},
		{op: "rollback"},
	}
	st.mu.Lock()
	got := slices.Clone(st.events)
	st.mu.Unlock()
	if !slices.Equal(got, want) {
		t.Fatalf("events = %+v, want %+v", got, want)
	}
}

func TestPrunePostgresLive(t *testing.T) {
	server := os.Getenv("RUNHERD_TEST_POSTGRES")
	if server == "" {
		t.Skip("RUNHERD_TEST_POSTGRES is not set")
	}
	ctx := t.Context()
	name := "t_" + id.New("x")[2:]
	exec := func(cctx context.Context, q string) {
		conn, err := pgx.Connect(cctx, server)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(cctx)
		if _, err := conn.Exec(cctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(ctx, "CREATE DATABASE "+name)
	t.Cleanup(func() { exec(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)") })
	u, err := url.Parse(server)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name

	s, err := Open(ctx, u.String(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, release, err := s.Lead(ctx, func() { t.Error("unexpected standby") })
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	now := time.Now().UTC().Truncate(time.Millisecond)
	before := now.Add(-30 * 24 * time.Hour)
	s.SetNow(func() time.Time { return now })
	seedPruneFixture(t, s, before, now, 2*pruneBatch+19)

	if err := s.Prune(ctx, before); err != nil {
		t.Fatal(err)
	}
	assertRetainedOnly(t, s)
	if err := s.Prune(ctx, before); err != nil {
		t.Fatalf("idempotent rerun: %v", err)
	}
	assertRetainedOnly(t, s)
}

func TestPruneInstancesSkipsRecentlyEndedAcrossBatches(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	before := now.Add(-30 * 24 * time.Hour)
	old := before.Add(-2 * time.Hour)
	rec := &pruneRecorder{}
	s, _ := openRecordedSQLite(t, rec)
	s.SetNow(func() time.Time { return now })

	ctx := t.Context()
	// More than one batch of old-created instances whose FinishedAt/GoneAt are still retained.
	keepCount := pruneBatch + 10
	for i := range keepCount {
		ins := &Instance{
			ID:        fmt.Sprintf("ins-stay-%04d", i),
			State:     api.InstanceGone,
			CreatedAt: old.Add(time.Duration(i) * time.Millisecond),
		}
		if i%2 == 0 {
			ins.FinishedAt = before.Add(time.Minute)
		} else {
			ins.GoneAt = before.Add(time.Minute)
		}
		if err := s.PutInstance(ctx, ins); err != nil {
			t.Fatal(err)
		}
	}
	// Eligible instances placed after the retained ones by created_at.
	dropCreated := old.Add(time.Duration(keepCount+10) * time.Millisecond)
	for _, ins := range []*Instance{
		{ID: "ins-drop-legacy", State: api.InstanceGone, CreatedAt: dropCreated},
		{ID: "ins-drop-ended", State: api.InstanceGone, CreatedAt: dropCreated, FinishedAt: before.Add(-time.Hour), GoneAt: before.Add(-time.Millisecond)},
		{ID: "ins-drop-tz", State: api.InstanceGone, CreatedAt: dropCreated, FinishedAt: before.Add(-time.Hour).In(time.FixedZone("JST", 9*3600))},
		{ID: "ins-keep-leftover", State: api.InstanceGone, Runner: "r1", CreatedAt: dropCreated, FinishedAt: before.Add(-time.Hour)},
		{ID: "ins-keep-boundary", State: api.InstanceGone, CreatedAt: dropCreated, FinishedAt: before.Add(-time.Hour), GoneAt: before},
	} {
		if err := s.PutInstance(ctx, ins); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.Prune(ctx, before); err != nil {
		t.Fatal(err)
	}
	remaining := tableIDs(t, s, "instances")
	if got, want := len(remaining), keepCount+2; got != want {
		t.Fatalf("remaining count = %d, want %d", got, want)
	}
	for _, id := range []string{"ins-drop-legacy", "ins-drop-ended", "ins-drop-tz"} {
		if slices.Contains(remaining, id) {
			t.Errorf("expected %s to be pruned", id)
		}
	}
	for _, id := range []string{"ins-keep-leftover", "ins-keep-boundary"} {
		if !slices.Contains(remaining, id) {
			t.Errorf("expected %s to be kept", id)
		}
	}
}

func TestPruneSkipsCorruptInstanceAndContinues(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	before := now.Add(-30 * 24 * time.Hour)
	old := before.Add(-2 * time.Hour)
	ctx := t.Context()

	rec := &pruneRecorder{}
	s, _ := openRecordedSQLite(t, rec)
	s.SetNow(func() time.Time { return now })
	seedPruneFixture(t, s, before, now, pruneBatch+5)

	// Insert two unreadable JSON instance rows: one at the very start (first batch)
	// and one in the middle of the second batch.
	for _, row := range []struct {
		id  string
		at  time.Time
		doc string
	}{
		{id: "ins-bad-1", at: old.Add(-time.Hour), doc: "{not-json"},
		{id: "ins-bad-2", at: old.Add(time.Hour), doc: `{"CreatedAt":`},
	} {
		if _, err := s.db.ExecContext(ctx,
			"INSERT INTO instances (id, doc, state, agent_id, scale_set_id, runner, leftover, created_at) VALUES (?, ?, ?, '', '', '', 0, ?)",
			row.id, row.doc, string(api.InstanceGone), ms(row.at)); err != nil {
			t.Fatal(err)
		}
	}

	err := s.Prune(ctx, before)
	if err == nil {
		t.Fatal("expected Prune to report skipped unreadable instance rows")
	}
	if !strings.Contains(err.Error(), "2 unreadable instance row(s)") || !strings.Contains(err.Error(), "ins-bad-1") {
		t.Fatalf("unexpected Prune error: %v", err)
	}

	// Valid jobs, valid eligible instances, expired join_tokens, and expired sessions
	// must all have been pruned; corrupt and retained rows must remain.
	if got := tableIDs(t, s, "jobs"); !slices.Equal(got, []string{"job-keep-finished-eq", "job-keep-finished-new", "job-keep-queued", "job-keep-queued-eq", "job-keep-running"}) {
		t.Errorf("jobs remaining = %v", got)
	}
	if got := tableIDs(t, s, "join_tokens"); !slices.Equal(got, []string{"jt-keep-eq", "jt-keep-new"}) {
		t.Errorf("join_tokens remaining = %v", got)
	}
	if got := tableIDs(t, s, "sessions"); !slices.Equal(got, []string{"ses-keep-eq", "ses-keep-new"}) {
		t.Errorf("sessions remaining = %v", got)
	}
	wantInst := []string{
		"ins-bad-1", "ins-bad-2",
		"ins-keep-created-eq", "ins-keep-created-new", "ins-keep-ending",
		"ins-keep-finished-eq", "ins-keep-finished-new", "ins-keep-gone-eq",
		"ins-keep-gone-new", "ins-keep-running",
	}
	if got := tableIDs(t, s, "instances"); !slices.Equal(got, wantInst) {
		t.Errorf("instances remaining = %v, want %v", got, wantInst)
	}

	// Control: once unreadable rows are removed, Prune returns nil.
	if _, err := s.db.ExecContext(ctx, "DELETE FROM instances WHERE id IN ('ins-bad-1', 'ins-bad-2')"); err != nil {
		t.Fatal(err)
	}
	if err := s.Prune(ctx, before); err != nil {
		t.Fatalf("Prune after removing corrupt rows: %v", err)
	}
}
