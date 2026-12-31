package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/client"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func TestLeadNotLeaderHTTPAndClientFallback(t *testing.T) {
	alone := func() { t.Error("unexpected standby") }
	dsn, ctx := storetest.PostgresURL(t), t.Context()
	old, current := openPG(t, dsn), openPG(t, dsn)
	_, releaseOld, err := old.Lead(ctx, alone)
	check(t, err)
	releaseOld()
	_, releaseCurrent, err := current.Lead(ctx, alone)
	check(t, err)
	defer releaseCurrent()

	for _, wrap := range []bool{false, true} {
		name := "direct"
		if wrap {
			name = "wrapped"
		}
		t.Run(name, func(t *testing.T) {
			check(t, current.Set(ctx, "marker", []byte("original")))
			var first, second atomic.Int32
			logger := slog.New(slog.DiscardHandler)
			a := httptest.NewServer(httpjson.Handle(logger, func(r *http.Request) (any, error) {
				first.Add(1)
				err := old.Set(r.Context(), "marker", []byte("old"))
				if wrap {
					err = fmt.Errorf("apply marker: %w", err)
				}
				return nil, err
			}))
			defer a.Close()
			b := httptest.NewServer(httpjson.Handle(logger, func(r *http.Request) (any, error) {
				second.Add(1)
				return nil, current.Set(r.Context(), "marker", []byte("new"))
			}))
			defer b.Close()

			c := client.New(pki.Access{Servers: []string{a.URL, b.URL}})
			if err := c.Do(ctx, http.MethodPost, "probe", nil, nil); err != nil {
				t.Fatalf("client fallback failed: %v", err)
			}
			got, err := current.Get(ctx, "marker")
			check(t, err)
			if first.Load() != 1 || second.Load() != 1 || string(got) != "new" {
				t.Fatalf("first=%d second=%d marker=%q, want 1, 1, %q", first.Load(), second.Load(), got, "new")
			}
		})
	}

	t.Run("one_step_already_committed", func(t *testing.T) {
		logger := slog.New(slog.DiscardHandler)
		var attempts atomic.Int32
		a := httptest.NewServer(httpjson.Handle(logger, func(r *http.Request) (any, error) {
			if err := current.Set(r.Context(), "partial", []byte("first")); err != nil {
				return nil, err
			}
			httpjson.Applied(context.WithoutCancel(r.Context()))
			return nil, fmt.Errorf("second step: %w", old.Set(r.Context(), "partial", []byte("second")))
		}))
		defer a.Close()
		b := httptest.NewServer(httpjson.Handle(logger, func(*http.Request) (any, error) {
			attempts.Add(1)
			return nil, nil
		}))
		defer b.Close()
		c := client.New(pki.Access{Servers: []string{a.URL, b.URL}})
		err := c.Do(ctx, http.MethodPost, "probe", nil, nil)
		got, readErr := current.Get(ctx, "partial")
		check(t, readErr)
		if err == nil || !strings.Contains(err.Error(), "part of the request") || attempts.Load() != 0 || string(got) != "first" {
			t.Fatalf("partial request: error=%v retries=%d value=%q", err, attempts.Load(), got)
		}
	})

	t.Run("all_not_leader_returns_standby", func(t *testing.T) {
		logger := slog.New(slog.DiscardHandler)
		a := httptest.NewServer(httpjson.Handle(logger, func(r *http.Request) (any, error) {
			return nil, old.Set(r.Context(), "marker", []byte("old-a"))
		}))
		defer a.Close()
		b := httptest.NewServer(httpjson.Handle(logger, func(r *http.Request) (any, error) {
			return nil, fmt.Errorf("apply: %w", old.Set(r.Context(), "marker", []byte("old-b")))
		}))
		defer b.Close()
		c := client.New(pki.Access{Servers: []string{a.URL, b.URL}})
		if err := c.Do(ctx, http.MethodPost, "probe", nil, nil); !errors.Is(err, client.ErrStandby) {
			t.Fatalf("err = %v, want client.ErrStandby", err)
		}
	})

	t.Run("terminal_or_uncertain_does_not_replay", func(t *testing.T) {
		for name, makeErr := range map[string]func(context.Context) error{
			"api_internal_with_not_leader": func(ctx context.Context) error {
				return errors.Join(old.Set(ctx, "marker", []byte("old")), httpjson.Errorf(api.CodeInternal, "partial write"))
			},
			"conn_done": func(context.Context) error {
				return sql.ErrConnDone
			},
		} {
			t.Run(name, func(t *testing.T) {
				check(t, current.Set(ctx, "marker", []byte("keep")))
				var first, second atomic.Int32
				logger := slog.New(slog.DiscardHandler)
				a := httptest.NewServer(httpjson.Handle(logger, func(r *http.Request) (any, error) {
					first.Add(1)
					return nil, makeErr(r.Context())
				}))
				defer a.Close()
				b := httptest.NewServer(httpjson.Handle(logger, func(r *http.Request) (any, error) {
					second.Add(1)
					return nil, current.Set(r.Context(), "marker", []byte("replayed"))
				}))
				defer b.Close()

				c := client.New(pki.Access{Servers: []string{a.URL, b.URL}})
				err := c.Do(ctx, http.MethodPost, "probe", nil, nil)
				if err == nil {
					t.Fatal("expected terminal error")
				}
				got, getErr := current.Get(ctx, "marker")
				check(t, getErr)
				if first.Load() != 1 || second.Load() != 0 || string(got) != "keep" {
					t.Fatalf("first=%d second=%d marker=%q, want 1, 0, %q", first.Load(), second.Load(), got, "keep")
				}
			})
		}
	})

	t.Run("serialization_40001_in_checkLead_maps_to_503", func(t *testing.T) {
		for _, level := range []string{"repeatable read", "serializable"} {
			t.Run(strings.ReplaceAll(level, " ", "_"), func(t *testing.T) {
				levelDSN := storetest.PostgresURL(t)
				u, err := url.Parse(levelDSN)
				check(t, err)
				q := u.Query()
				q.Set("default_transaction_isolation", level)
				u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")

				ctrl, stat := pgCtrl(t, levelDSN), pgCtrl(t, levelDSN)
				leader := openPG(t, u.String())
				lost, release, err := leader.Lead(ctx, alone)
				check(t, err)
				defer release()

				takeover, err := ctrl.Begin(ctx)
				check(t, err)
				_, err = takeover.Exec(ctx, "UPDATE kv SET value = $2 WHERE id = $1", store.LeadTokenKey, []byte("next"))
				check(t, err)
				writeErr := make(chan error, 1)
				go func() {
					writeErr <- leader.PutAgent(ctx, &store.Agent{ID: "agt-40001", Name: "agt-40001"})
				}()
				waitLock(t, stat, "FOR SHARE")
				check(t, takeover.Commit(ctx))
				gotErr := <-writeErr
				if !errors.Is(gotErr, store.ErrNotLeader) || !errors.Is(gotErr, api.ErrNotLeader) {
					t.Fatalf("write error = %v, want ErrNotLeader", gotErr)
				}
				expectClosed(t, lost, true)

				w := httptest.NewRecorder()
				httpjson.WriteError(slog.New(slog.DiscardHandler), w, httptest.NewRequest(http.MethodPost, "/test", nil), fmt.Errorf("put agent: %w", gotErr))
				var out api.Error
				check(t, json.Unmarshal(w.Body.Bytes(), &out))
				if w.Code != http.StatusServiceUnavailable || out.Code != api.CodeNotLeader || httpjson.Decided(&out) {
					t.Fatalf("HTTP response = %d %+v decided=%v, want 503 not_leader decided=false", w.Code, out, httpjson.Decided(&out))
				}
			})
		}
	})
}

func TestCheckLeadReadOnlyAndTakeover(t *testing.T) {
	alone := func() { t.Error("unexpected standby") }

	t.Run("sqlite_unchanged", func(t *testing.T) {
		ctx := t.Context()
		s, err := store.Open(ctx, "", filepath.Join(t.TempDir(), "runherd.db"))
		check(t, err)
		defer s.Close()
		check(t, s.CheckLead(ctx))
		lost, release, err := s.Lead(ctx, alone)
		check(t, err)
		check(t, s.CheckLead(ctx))
		release()
		check(t, s.CheckLead(ctx))
		expectClosed(t, lost, false)
	})

	t.Run("postgres_standalone_and_readonly_no_writes", func(t *testing.T) {
		dsn, ctx := storetest.PostgresURL(t), t.Context()
		standalone := openPG(t, dsn)
		check(t, standalone.CheckLead(ctx))

		ctrl := pgCtrl(t, dsn)
		leader := openPG(t, dsn)
		lost, release, err := leader.Lead(ctx, alone)
		check(t, err)
		defer release()

		readStats := func() (ins, upd, del int64) {
			_, err := ctrl.Exec(ctx, "SELECT pg_stat_clear_snapshot()")
			check(t, err)
			check(t, ctrl.QueryRow(ctx, `SELECT n_tup_ins, n_tup_upd, n_tup_del FROM pg_stat_user_tables WHERE relname = 'kv'`).Scan(&ins, &upd, &del))
			return ins, upd, del
		}
		ins0, upd0, del0 := readStats()
		for range 5 {
			check(t, leader.CheckLead(ctx))
		}
		ins1, upd1, del1 := readStats()
		if ins0 != ins1 || upd0 != upd1 || del0 != del1 {
			t.Fatalf("kv write stats changed across CheckLead: before=(%d,%d,%d) after=(%d,%d,%d)", ins0, upd0, del0, ins1, upd1, del1)
		}
		// Must not acquire row locks (returns immediately under an uncommitted FOR UPDATE).
		holdTx, err := ctrl.Begin(ctx)
		check(t, err)
		_, err = holdTx.Exec(ctx, "SELECT 1 FROM kv WHERE id = $1 FOR UPDATE", store.LeadTokenKey)
		check(t, err)
		lockCtx, lockCancel := context.WithTimeout(ctx, 2*time.Second)
		check(t, leader.CheckLead(lockCtx))
		lockCancel()
		check(t, holdTx.Rollback(ctx))
		expectClosed(t, lost, false)

		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if err := leader.CheckLead(canceled); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled CheckLead = %v, want context.Canceled", err)
		}
		expectClosed(t, lost, false)
		check(t, leader.CheckLead(ctx))

		// Token replacement closes lost immediately even while the advisory lock stays alive.
		_, err = ctrl.Exec(ctx, "UPDATE kv SET value = $2 WHERE id = $1", store.LeadTokenKey, []byte("next-token"))
		check(t, err)
		if err := leader.CheckLead(ctx); !errors.Is(err, store.ErrNotLeader) {
			t.Fatalf("CheckLead after token change = %v, want ErrNotLeader", err)
		}
		expectClosed(t, lost, true)
		if err := leader.CheckLead(ctx); !errors.Is(err, store.ErrNotLeader) {
			t.Fatalf("cached lost CheckLead = %v, want ErrNotLeader", err)
		}
	})

	t.Run("postgres_token_deleted_and_released", func(t *testing.T) {
		dsn, ctx := storetest.PostgresURL(t), t.Context()
		ctrl := pgCtrl(t, dsn)
		a, b := openPG(t, dsn), openPG(t, dsn)
		lostA, releaseA, err := a.Lead(ctx, alone)
		check(t, err)
		_, err = ctrl.Exec(ctx, "DELETE FROM kv WHERE id = $1", store.LeadTokenKey)
		check(t, err)
		if err := a.CheckLead(ctx); !errors.Is(err, store.ErrNotLeader) {
			t.Fatalf("CheckLead after token delete = %v, want ErrNotLeader", err)
		}
		expectClosed(t, lostA, true)
		releaseA()

		lostB, releaseB, err := b.Lead(ctx, alone)
		check(t, err)
		check(t, b.CheckLead(ctx))
		releaseB()
		if err := b.CheckLead(ctx); !errors.Is(err, store.ErrNotLeader) {
			t.Fatalf("CheckLead after release = %v, want ErrNotLeader", err)
		}
		expectClosed(t, lostB, false)
	})
}
