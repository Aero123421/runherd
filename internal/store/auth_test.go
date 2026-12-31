package store_test

import (
	"errors"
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
