package store_test

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func TestAuthTokens(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx := t.Context()
		want := &store.Token{Token: api.Token{ID: "tok-1", Name: "deploy", Role: api.RoleViewer, Targets: []string{"acme"}}, Hash: "h"}
		check(t, s.PutToken(ctx, want))
		check(t, s.TouchToken(ctx, "tok-1"))
		got, err := s.TokenByHash(ctx, "h")
		check(t, err)
		if since := time.Since(got.UsedAt); since < 0 || since > time.Minute {
			t.Errorf("used %v ago", since)
		}
		want.UsedAt = got.UsedAt
		if d := cmp.Diff(want, got); d != "" {
			t.Error(d)
		}
		// A request that is still on its way does not bring a deleted token back.
		check(t, s.DeleteToken(ctx, "tok-1"))
		if err := s.TouchToken(ctx, "tok-1"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("using a deleted token: %v", err)
		}
		if _, err := s.TokenByHash(ctx, "h"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("a deleted token: %v", err)
		}
	})
}

func TestAuthSessions(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx, now := t.Context(), time.Now().UTC().Truncate(time.Millisecond)
		want := &store.Session{ID: "a", Name: "jane@example.com", Email: "jane@example.com", Groups: []string{"ci"}, CreatedAt: now, SeenAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour)}
		check(t, s.PutSession(ctx, want))
		check(t, s.PutSession(ctx, &store.Session{ID: "old", ExpiresAt: now.Add(-time.Second)}))
		if _, err := s.Session(ctx, "old"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("a session that has ended: %v", err)
		}
		check(t, s.TouchSession(ctx, "old")) // the row is still there
		check(t, s.ExpireSessions(ctx))
		if err := s.TouchSession(ctx, "old"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("a session that was swept out: %v", err)
		}
		check(t, s.TouchSession(ctx, "a"))
		got, err := s.Session(ctx, "a")
		check(t, err)
		if since := time.Since(got.SeenAt); since < 0 || since > time.Minute {
			t.Errorf("seen %v ago", since)
		}
		want.SeenAt = got.SeenAt
		if d := cmp.Diff(want, got); d != "" {
			t.Error(d)
		}
		check(t, s.DeleteSession(ctx, "a"))
		if err := s.TouchSession(ctx, "a"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("using a session after signing out: %v", err)
		}
		if err := s.UpdateSession(ctx, "a", func(v *store.Session) error {
			v.Groups = []string{"restored"}
			return nil
		}); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("updating a deleted session: %v", err)
		}
		if _, err := s.Session(ctx, "a"); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("update resurrected a deleted session: %v", err)
		}
	})
}

func TestAuthSessionsListAndUpdate(t *testing.T) {
	storetest.Each(t, func(t *testing.T, s *store.Store) {
		ctx, now := t.Context(), time.Now().UTC().Truncate(time.Millisecond)
		recheck := now.Add(15 * time.Minute)
		live := &store.Session{
			ID:           "live",
			Name:         "jane@example.com",
			Email:        "jane@example.com",
			Groups:       []string{"ci", "admins"},
			OIDCProvider: "prov-hash",
			OIDCSubject:  "sub-hash",
			OIDCSID:      "sid-hash",
			RevalidateAt: recheck,
			CreatedAt:    now,
			SeenAt:       now,
			ExpiresAt:    now.Add(time.Hour),
		}
		expired := &store.Session{
			ID:        "expired",
			Name:      "old@example.com",
			CreatedAt: now.Add(-2 * time.Hour),
			SeenAt:    now.Add(-2 * time.Hour),
			ExpiresAt: now.Add(-time.Second),
		}
		check(t, s.PutSession(ctx, live))
		check(t, s.PutSession(ctx, expired))

		list, err := s.Sessions(ctx)
		check(t, err)
		if len(list) != 1 {
			t.Fatalf("Sessions() returned %d rows, want 1", len(list))
		}
		if d := cmp.Diff(live, list[0]); d != "" {
			t.Error(d)
		}

		// UpdateSession cannot modify an already-expired session.
		if err := s.UpdateSession(ctx, "expired", func(v *store.Session) error {
			v.Email = "new@example.com"
			return nil
		}); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("updating expired session: %v, want ErrNotFound", err)
		}

		// UpdateSession persists refreshed claims and deadline.
		nextRecheck := now.Add(30 * time.Minute)
		check(t, s.UpdateSession(ctx, "live", func(v *store.Session) error {
			v.Groups = []string{"ci"}
			v.RevalidateAt = nextRecheck
			return nil
		}))
		got, err := s.Session(ctx, "live")
		check(t, err)
		if !slicesEqual(got.Groups, []string{"ci"}) || !got.RevalidateAt.Equal(nextRecheck) {
			t.Errorf("updated session = groups %v revalidate %v, want [ci] %v", got.Groups, got.RevalidateAt, nextRecheck)
		}
	})
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestSessionIndexesAndByOIDC(t *testing.T) {
	eachWithRaw(t, func(t *testing.T, s *store.Store, raw *sql.DB, reopen func() *store.Store) {
		ctx := t.Context()
		now := time.Date(2026, 12, 31, 12, 0, 0, 500_500_000, time.UTC)
		s.SetNow(func() time.Time { return now })

		put := func(v *store.Session) {
			t.Helper()
			check(t, s.PutSession(ctx, v))
		}
		put(&store.Session{
			ID:           "s1",
			Name:         `fake "OIDCSubject":"sub-2"`,
			Groups:       []string{"ci", "nul\x00group", `"OIDCSID":"sid-2"`},
			OIDCProvider: "prov-1",
			OIDCSubject:  "sub-1",
			OIDCSID:      "sid-1",
			CreatedAt:    now,
			SeenAt:       now,
			ExpiresAt:    now.Add(time.Hour),
		})
		put(&store.Session{
			ID:           "s2",
			OIDCProvider: "prov-1",
			OIDCSubject:  "sub-1",
			OIDCSID:      "sid-2",
			CreatedAt:    now,
			SeenAt:       now,
			ExpiresAt:    now.Add(time.Hour),
		})
		put(&store.Session{
			ID:           "s3",
			OIDCProvider: "prov-1",
			OIDCSubject:  "sub-2",
			OIDCSID:      "sid-3",
			CreatedAt:    now,
			SeenAt:       now,
			ExpiresAt:    now.Add(time.Hour),
		})
		put(&store.Session{
			ID:           "s-other-prov",
			OIDCProvider: "prov-2",
			OIDCSubject:  "sub-1",
			OIDCSID:      "sid-1",
			CreatedAt:    now,
			SeenAt:       now,
			ExpiresAt:    now.Add(time.Hour),
		})
		put(&store.Session{
			ID:           "s-link",
			Link:         true,
			OIDCProvider: "prov-1",
			OIDCSubject:  "sub-1",
			OIDCSID:      "sid-1",
			CreatedAt:    now,
			SeenAt:       now,
			ExpiresAt:    now.Add(time.Hour),
		})
		put(&store.Session{
			ID:        "s-legacy",
			Name:      "legacy@example.com",
			CreatedAt: now,
			SeenAt:    now,
			ExpiresAt: now.Add(time.Hour),
		})
		put(&store.Session{
			ID:           "s-exp-same-ms",
			OIDCProvider: "prov-1",
			OIDCSubject:  "sub-1",
			OIDCSID:      "sid-1",
			CreatedAt:    now.Add(-time.Hour),
			SeenAt:       now.Add(-time.Hour),
			ExpiresAt:    now.Add(-200 * time.Microsecond), // same millisecond as now, already expired
		})
		put(&store.Session{
			ID:           "s-exp-exact",
			OIDCProvider: "prov-1",
			OIDCSubject:  "sub-1",
			OIDCSID:      "sid-1",
			CreatedAt:    now.Add(-time.Hour),
			SeenAt:       now.Add(-time.Hour),
			ExpiresAt:    now, // !now.Before(now) => expired
		})
		put(&store.Session{
			ID:           "s-live-same-ms",
			OIDCProvider: "prov-1",
			OIDCSubject:  "sub-1",
			OIDCSID:      "sid-1",
			CreatedAt:    now.Add(-time.Hour),
			SeenAt:       now.Add(-time.Hour),
			ExpiresAt:    now.Add(200 * time.Microsecond), // same millisecond as now, still live
		})
		put(&store.Session{
			ID:           "s-special",
			OIDCProvider: "prov-1",
			OIDCSubject:  "sub:special/val",
			OIDCSID:      "sid:special/val",
			CreatedAt:    now,
			SeenAt:       now,
			ExpiresAt:    now.Add(time.Hour),
		})

		// Reopening as a standby must not create session indexes.
		migrated := reopen()
		migrated.SetNow(func() time.Time { return now })
		var q string
		if s.Postgres() {
			q = "SELECT indexname FROM pg_indexes WHERE schemaname = current_schema() AND indexname IN ('sessions_expires', 'sessions_oidc_sub', 'sessions_oidc_sid') ORDER BY indexname"
		} else {
			q = "SELECT name FROM sqlite_master WHERE type = 'index' AND name IN ('sessions_expires', 'sessions_oidc_sub', 'sessions_oidc_sid') ORDER BY name"
		}
		assertIndexes := func(want ...string) {
			t.Helper()
			var got []string
			rows, err := raw.QueryContext(ctx, q)
			check(t, err)
			defer rows.Close()
			for rows.Next() {
				var name string
				check(t, rows.Scan(&name))
				got = append(got, name)
			}
			check(t, rows.Err())
			if d := cmp.Diff(want, got); d != "" {
				t.Fatalf("session indexes mismatch: %s", d)
			}
		}
		assertIndexes()

		// Exact matching works even before leader startup creates indexes.
		gotIDs := func(prov, sub, sid string) []string {
			t.Helper()
			list, err := migrated.SessionsByOIDC(ctx, prov, sub, sid)
			check(t, err)
			ids := make([]string, 0, len(list))
			for _, v := range list {
				ids = append(ids, v.ID)
			}
			// SQLite and PostgreSQL may collate punctuation differently.
			slices.Sort(ids)
			return ids
		}
		assertCases := func() {
			t.Helper()
			for _, tc := range []struct {
				name           string
				prov, sub, sid string
				want           []string
			}{
				{"empty_provider", "", "sub-1", "sid-1", []string{}},
				{"empty_keys", "prov-1", "", "", []string{}},
				{"sid_only", "prov-1", "", "sid-1", []string{"s-live-same-ms", "s1"}},
				{"sub_only", "prov-1", "sub-1", "", []string{"s-live-same-ms", "s1", "s2"}},
				{"sub_and_sid_match", "prov-1", "sub-1", "sid-2", []string{"s2"}},
				{"sub_and_sid_mismatch", "prov-1", "sub-2", "sid-2", []string{}},
				{"other_provider", "prov-2", "sub-1", "sid-1", []string{"s-other-prov"}},
				{"special_sub_fallback", "prov-1", "sub:special/val", "", []string{"s-special"}},
				{"special_sid_fallback", "prov-1", "", "sid:special/val", []string{"s-special"}},
				{"escaped_fake_sub_not_matched", "prov-1", "sub-2", "", []string{"s3"}},
				{"escaped_fake_sid_not_matched", "prov-1", "", "sid-2", []string{"s2"}},
			} {
				if d := cmp.Diff(tc.want, gotIDs(tc.prov, tc.sub, tc.sid)); d != "" {
					t.Errorf("%s: %s", tc.name, d)
				}
			}
		}
		assertCases()

		_, release, err := migrated.Lead(ctx, func() { t.Error("unexpected standby") })
		check(t, err)
		defer release()
		check(t, migrated.EnsureSessionIndexes(ctx))
		check(t, migrated.EnsureSessionIndexes(ctx))
		assertIndexes("sessions_expires", "sessions_oidc_sid", "sessions_oidc_sub")

		var ver int
		check(t, raw.QueryRowContext(ctx, "SELECT MAX(version) FROM schema_version").Scan(&ver))
		if ver != 1 {
			t.Fatalf("session index preparation changed schema_version to %d", ver)
		}

		// Exact matching still holds after index creation (including \u0000 in Groups).
		assertCases()

		// Deleting a session prevents it from being returned.
		check(t, migrated.DeleteSession(ctx, "s2"))
		if d := cmp.Diff([]string{"s-live-same-ms", "s1"}, gotIDs("prov-1", "sub-1", "")); d != "" {
			t.Errorf("after delete: %s", d)
		}

		// Verify SQLite uses all three indexes directly.
		if !s.Postgres() {
			for name, tc := range map[string]struct {
				query string
				want  string
			}{
				"expires": {
					query: "EXPLAIN QUERY PLAN DELETE FROM sessions WHERE expires_at < 100",
					want:  "sessions_expires",
				},
				"by_sub": {
					query: "EXPLAIN QUERY PLAN SELECT doc FROM sessions WHERE json_extract(doc, '$.OIDCSubject') = 'sub-1' AND expires_at >= 100 ORDER BY id",
					want:  "sessions_oidc_sub",
				},
				"by_sid": {
					query: "EXPLAIN QUERY PLAN SELECT doc FROM sessions WHERE json_extract(doc, '$.OIDCSID') = 'sid-1' AND expires_at >= 100 ORDER BY id",
					want:  "sessions_oidc_sid",
				},
			} {
				rows, err := raw.QueryContext(ctx, tc.query)
				check(t, err)
				var plan strings.Builder
				for rows.Next() {
					var id, parent, notused int
					var detail string
					check(t, rows.Scan(&id, &parent, &notused, &detail))
					plan.WriteString(detail)
					plan.WriteByte('\n')
				}
				check(t, rows.Err())
				rows.Close()
				if !strings.Contains(plan.String(), tc.want) {
					t.Errorf("%s plan does not use %s:\n%s", name, tc.want, plan.String())
				}
			}
		}
	})
}
