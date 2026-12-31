package store_test

import (
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func TestAuditConcurrentAppendEmptyAndSeeded(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		if s.Postgres() {
			_, release, err := s.Lead(ctx, func() { t.Error("unexpected standby") })
			check(t, err)
			defer release()
		}
		add := func() error {
			e := &api.AuditEvent{Actor: "test", Action: "noop"}
			err := s.AppendAudit(ctx, e)
			if err == nil && (e.Seq == 0 || e.Hash == "") {
				t.Errorf("successful append did not populate event: %+v", e)
			}
			return err
		}

		// First race on a completely empty audit table.
		const workers = 16
		var total int64
		runBurst := func() {
			t.Helper()
			start := make(chan struct{})
			errs := make([]error, workers)
			var wg sync.WaitGroup
			for i := range workers {
				wg.Go(func() {
					<-start
					errs[i] = add()
				})
			}
			close(start)
			wg.Wait()
			for i, err := range errs {
				if err != nil {
					t.Errorf("worker %d failed: %v", i, err)
				}
			}
			total += workers
		}

		runBurst()
		for range 16 {
			check(t, add())
			total++
		}
		for range 4 {
			runBurst()
		}

		events, err := s.Audit(ctx, 0, int(total)+10)
		check(t, err)
		if int64(len(events)) != total {
			t.Fatalf("got %d events, want %d", len(events), total)
		}
		verified, err := s.VerifyAudit(ctx, 0, "")
		check(t, err)
		if verified != total {
			t.Fatalf("verified %d events, want %d", verified, total)
		}
	})
}

func TestAuditConcurrentAcrossStoresAndIsolation(t *testing.T) {
	t.Run("separate_pools_empty_start", func(t *testing.T) {
		t.Parallel()
		dsn, ctx := storetest.PostgresURL(t), t.Context()
		a, b := openPG(t, dsn), openPG(t, dsn)
		_, release, err := a.Lead(ctx, func() { t.Error("unexpected standby") })
		check(t, err)
		defer release()

		const perStore = 16
		start := make(chan struct{})
		errs := make([]error, perStore*2)
		var wg sync.WaitGroup
		for i := range perStore {
			wg.Go(func() {
				<-start
				errs[i] = a.AppendAudit(ctx, &api.AuditEvent{Actor: "leader", Action: "write"})
			})
			wg.Go(func() {
				<-start
				errs[perStore+i] = b.AppendAudit(ctx, &api.AuditEvent{Actor: "peer", Action: "write"})
			})
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Errorf("append %d failed: %v", i, err)
			}
		}
		verified, err := a.VerifyAudit(ctx, 0, "")
		check(t, err)
		if verified != perStore*2 {
			t.Fatalf("verified = %d, want %d", verified, perStore*2)
		}
	})

	for _, level := range []string{"read committed", "repeatable read", "serializable"} {
		t.Run("isolation_"+strings.ReplaceAll(level, " ", "_"), func(t *testing.T) {
			t.Parallel()
			baseDSN, ctx := storetest.PostgresURL(t), t.Context()
			u, err := url.Parse(baseDSN)
			check(t, err)
			q := u.Query()
			q.Set("default_transaction_isolation", level)
			u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")

			s := openPG(t, u.String())
			_, release, err := s.Lead(ctx, func() { t.Error("unexpected standby") })
			check(t, err)
			defer release()

			const workers = 16
			for range 2 {
				start := make(chan struct{})
				errs := make([]error, workers)
				var wg sync.WaitGroup
				for i := range workers {
					wg.Go(func() {
						<-start
						errs[i] = s.AppendAudit(ctx, &api.AuditEvent{Actor: "test", Action: level})
					})
				}
				close(start)
				wg.Wait()
				for i, err := range errs {
					if err != nil {
						t.Errorf("%s worker %d failed: %v", level, i, err)
					}
				}
			}
			verified, err := s.VerifyAudit(ctx, 0, "")
			check(t, err)
			if verified != workers*2 {
				t.Fatalf("%s verified = %d, want %d", level, verified, workers*2)
			}
		})
	}
}

func TestAuditConcurrentAppendAndDrop(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		if s.Postgres() {
			_, release, err := s.Lead(ctx, func() { t.Error("unexpected standby") })
			check(t, err)
			defer release()
		}
		// Seed 20 events so DropAudit always has older rows to delete while keeping the tail.
		for range 20 {
			check(t, s.AppendAudit(ctx, &api.AuditEvent{Actor: "seed", Action: "init"}))
		}
		var maxDropSeq atomic.Int64
		var mu sync.Mutex
		anchors := map[int64]string{}
		events, err := s.Audit(ctx, 0, 100)
		check(t, err)
		for _, e := range events {
			anchors[e.Seq] = e.Hash
		}

		const appenders = 8
		const perAppender = 10
		var wg sync.WaitGroup
		stopDrop := make(chan struct{})
		dropErr := make(chan error, 1)
		wg.Go(func() {
			var dropped int64
			for {
				select {
				case <-stopDrop:
					dropErr <- nil
					return
				default:
				}
				// Drop strictly behind the latest known event (matching retention semantics).
				latest, err := s.Audit(ctx, -1, 1)
				if err != nil {
					dropErr <- err
					return
				}
				if len(latest) > 0 && latest[0].Seq-5 > dropped {
					target := latest[0].Seq - 5
					// Record hash before dropping so we can verify the surviving chain.
					row, err := s.Audit(ctx, target-1, 1)
					if err != nil {
						dropErr <- err
						return
					}
					if len(row) == 1 && row[0].Seq == target {
						if err := s.DropAudit(ctx, target); err != nil {
							dropErr <- err
							return
						}
						dropped = target
						mu.Lock()
						anchors[target] = row[0].Hash
						mu.Unlock()
						maxDropSeq.Store(target)
					}
				}
				time.Sleep(time.Millisecond)
			}
		})

		var appendWG sync.WaitGroup
		for range appenders {
			appendWG.Go(func() {
				for range perAppender {
					if err := s.AppendAudit(ctx, &api.AuditEvent{Actor: "writer", Action: "concurrent"}); err != nil {
						t.Errorf("AppendAudit during DropAudit failed: %v", err)
					}
				}
			})
		}
		appendWG.Wait()
		close(stopDrop)
		wg.Wait()
		check(t, <-dropErr)

		dropSeq := maxDropSeq.Load()
		mu.Lock()
		dropHash := anchors[dropSeq]
		mu.Unlock()
		want := int64(20+appenders*perAppender) - dropSeq
		got, err := s.VerifyAudit(ctx, dropSeq, dropHash)
		check(t, err)
		if got != want {
			t.Fatalf("after concurrent drop(%d): verified %d, want %d", dropSeq, got, want)
		}
	})
}

func TestAuditConcurrentAppendAndFullDrop(t *testing.T) {
	dsn, ctx := storetest.PostgresURL(t), t.Context()
	a, b := openPG(t, dsn), openPG(t, dsn)
	_, release, err := a.Lead(ctx, func() { t.Error("unexpected standby") })
	check(t, err)
	defer release()

	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			<-start
			for range 5 {
				if err := a.AppendAudit(ctx, &api.AuditEvent{Actor: "writer", Action: "burst"}); err != nil {
					t.Errorf("AppendAudit failed: %v", err)
				}
			}
		})
	}
	wg.Go(func() {
		<-start
		for range 10 {
			if err := b.DropAudit(ctx, 1000); err != nil {
				t.Errorf("DropAudit failed: %v", err)
			}
		}
	})
	close(start)
	wg.Wait()

	// Every remaining event after a full drop starts cleanly from seq=1 with prev="".
	events, err := a.Audit(ctx, 0, 1000)
	check(t, err)
	if len(events) > 0 {
		if events[0].Seq != 1 || events[0].Prev != "" {
			t.Fatalf("first surviving event after full drop = seq %d prev %q, want seq 1 prev \"\"", events[0].Seq, events[0].Prev)
		}
		verified, err := a.VerifyAudit(ctx, 0, "")
		check(t, err)
		if verified != int64(len(events)) {
			t.Fatalf("verified %d of %d surviving events", verified, len(events))
		}
	}
}

func TestAuditVerifyOverlappingDrop(t *testing.T) {
	dsn, ctx := storetest.PostgresURL(t), t.Context()
	ctrl := pgCtrl(t, dsn)
	writer, reader := openPG(t, dsn), openPG(t, dsn)
	_, release, err := writer.Lead(ctx, func() { t.Error("unexpected standby") })
	check(t, err)
	defer release()

	const total = 15000
	check(t, writer.SeedChainedAudit(ctx, total))

	verifyDone := make(chan struct {
		n   int64
		err error
	}, 1)
	go func() {
		n, err := reader.VerifyAudit(ctx, 0, "")
		verifyDone <- struct {
			n   int64
			err error
		}{n, err}
	}()

	// Wait until reader's snapshot query is running, then drop past page 1 while it walks.
	var sawActive bool
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); {
		var n int
		check(t, ctrl.QueryRow(ctx, `SELECT COUNT(*) FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid()
			  AND state IN ('active', 'idle in transaction')
			  AND query LIKE '%FROM audit%'`).Scan(&n))
		if n > 0 {
			sawActive = true
			break
		}
		select {
		case res := <-verifyDone:
			t.Fatalf("VerifyAudit completed before overlap window opened (checked=%d, err=%v)", res.n, res.err)
		default:
		}
		time.Sleep(time.Millisecond)
	}
	if !sawActive {
		t.Fatal("never observed VerifyAudit snapshot transaction in pg_stat_activity")
	}
	check(t, writer.DropAudit(ctx, 2500))
	res := <-verifyDone
	if res.err != nil {
		t.Fatalf("live VerifyAudit falsely failed during concurrent DropAudit: checked=%d err=%v", res.n, res.err)
	}
	if res.n != total {
		t.Fatalf("live VerifyAudit checked=%d, want %d", res.n, total)
	}
	// After DropAudit(2500) committed, a brand-new VerifyAudit from 0 must still detect the gap.
	if _, err := reader.VerifyAudit(ctx, 0, ""); !errors.Is(err, store.ErrTampered) {
		t.Fatalf("post-drop VerifyAudit(0) = %v, want ErrTampered", err)
	}
}

func TestAuditVerifyOverlappingDropSQLite(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), store.File)
	s, err := store.Open(ctx, "", path)
	check(t, err)
	defer s.Close()
	other, err := store.Open(ctx, "", path)
	check(t, err)
	defer other.Close()

	const total = 5000
	check(t, s.SeedChainedAudit(ctx, total))
	var wg sync.WaitGroup
	verifyErr := make(chan error, 1)
	dropErr := make(chan error, 1)
	start := make(chan struct{})
	wg.Go(func() {
		<-start
		n, err := s.VerifyAudit(ctx, 0, "")
		if err == nil && n != total {
			verifyErr <- errors.New("unexpected checked count")
			return
		}
		verifyErr <- err
	})
	wg.Go(func() {
		<-start
		dropErr <- other.DropAudit(ctx, 1500)
	})
	close(start)
	wg.Wait()
	check(t, <-dropErr)
	if err := <-verifyErr; err != nil && !errors.Is(err, store.ErrTampered) {
		t.Fatalf("unexpected VerifyAudit error: %v", err)
	}
	// After DropAudit(1500) committed, a brand-new VerifyAudit from 0 must detect the gap.
	if _, err := s.VerifyAudit(ctx, 0, ""); !errors.Is(err, store.ErrTampered) {
		t.Fatalf("post-drop VerifyAudit(0) = %v, want ErrTampered", err)
	}
}

func TestAuditFencingAndNoMutationOnFailure(t *testing.T) {
	alone := func() { t.Error("unexpected standby") }
	dsn, ctx := storetest.PostgresURL(t), t.Context()
	a, b := openPG(t, dsn), openPG(t, dsn)
	_, releaseA, err := a.Lead(ctx, alone)
	check(t, err)
	defer releaseA()

	check(t, a.AppendAudit(ctx, &api.AuditEvent{Actor: "a", Action: "first"}))
	releaseA()

	_, releaseB, err := b.Lead(ctx, alone)
	check(t, err)
	defer releaseB()

	ev := &api.AuditEvent{Actor: "stale", Action: "append"}
	if err := a.AppendAudit(ctx, ev); !errors.Is(err, store.ErrNotLeader) {
		t.Fatalf("stale AppendAudit = %v, want ErrNotLeader", err)
	}
	if ev.Seq != 0 || ev.Prev != "" || !ev.At.IsZero() || ev.Hash != "" {
		t.Fatalf("failed AppendAudit mutated event: %+v", ev)
	}
	if err := a.DropAudit(ctx, 1); !errors.Is(err, store.ErrNotLeader) {
		t.Fatalf("stale DropAudit = %v, want ErrNotLeader", err)
	}

	// Active leader loses leadership during takeover while waiting on FOR SHARE.
	for _, level := range []string{"read committed", "repeatable read", "serializable"} {
		t.Run("takeover_"+strings.ReplaceAll(level, " ", "_"), func(t *testing.T) {
			dsn, ctx := storetest.PostgresURL(t), t.Context()
			u, err := url.Parse(dsn)
			check(t, err)
			q := u.Query()
			q.Set("default_transaction_isolation", level)
			u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")

			ctrl, stat := pgCtrl(t, dsn), pgCtrl(t, dsn)
			s := openPG(t, u.String())
			lost, release, err := s.Lead(ctx, alone)
			check(t, err)
			defer release()

			takeover, err := ctrl.Begin(ctx)
			check(t, err)
			_, err = takeover.Exec(ctx, "UPDATE kv SET value = $2 WHERE id = $1", store.LeadTokenKey, []byte("next"))
			check(t, err)
			writeErr := make(chan error, 1)
			go func() {
				writeErr <- s.AppendAudit(ctx, &api.AuditEvent{Actor: "stale", Action: "race"})
			}()
			waitLock(t, stat, "FOR SHARE")
			check(t, takeover.Commit(ctx))
			if err := <-writeErr; !errors.Is(err, store.ErrNotLeader) {
				t.Fatalf("AppendAudit after takeover = %v, want ErrNotLeader", err)
			}
			expectClosed(t, lost, true)
			n, err := openPG(t, dsn).VerifyAudit(ctx, 0, "")
			check(t, err)
			if n != 0 {
				t.Fatalf("fenced audit event leaked: %d rows", n)
			}
		})
	}

	// Canceled context fails cleanly without mutating the event.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	ev2 := &api.AuditEvent{Actor: "b", Action: "canceled"}
	if err := b.AppendAudit(canceled, ev2); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled AppendAudit = %v, want context.Canceled", err)
	}
	if ev2.Seq != 0 || ev2.Hash != "" {
		t.Fatalf("canceled AppendAudit mutated event: %+v", ev2)
	}
}
