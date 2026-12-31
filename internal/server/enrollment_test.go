package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func TestEnrollAddAgentErrExistsUsesLeadError(t *testing.T) {
	t.Run("leader_returns_conflict", func(t *testing.T) {
		s := startServer(t)
		tokID, _, full := makeRawJoinToken(t, s.Server, 2)
		_, csr, err := pki.NewKey()
		if err != nil {
			t.Fatal(err)
		}
		anon := &httpjson.Client{
			HTTP: &http.Client{Transport: &http.Transport{TLSClientConfig: pki.PinnedTLS(s.ca.Fingerprint())}},
			Base: s.base,
		}
		if _, err := anon.Do(t.Context(), http.MethodPost, "/agent/v1/enroll", api.EnrollRequest{
			Token: api.Secret(full), CSR: csr, Name: "dup-node",
		}, &api.EnrollResponse{}); err != nil {
			t.Fatal(err)
		}
		if _, err := anon.Do(t.Context(), http.MethodPost, "/agent/v1/enroll", api.EnrollRequest{
			Token: api.Secret(full), CSR: csr, Name: "dup-node",
		}, &api.EnrollResponse{}); !httpjson.IsCode(err, api.CodeConflict) {
			t.Fatalf("duplicate enroll while leader = %v, want %s", err, api.CodeConflict)
		}
		// Control: duplicate attempt did not spend the second token use or write a bogus audit event.
		var fresh api.EnrollResponse
		if _, err := anon.Do(t.Context(), http.MethodPost, "/agent/v1/enroll", api.EnrollRequest{
			Token: api.Secret(full), CSR: csr, Name: "fresh-node",
		}, &fresh); err != nil {
			t.Fatalf("second token use should remain usable after duplicate enroll: %v", err)
		}
		if s.fleet.Agent(fresh.AgentID) == nil {
			t.Fatalf("enrolled agent %q not immediately visible in fleet", fresh.AgentID)
		}
		if _, err := s.db.CheckJoinToken(t.Context(), tokID, func(*store.JoinToken) error { return nil }); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("expected token exhausted after two successful enrolls, got %v", err)
		}
		events, err := s.db.Audit(t.Context(), 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 2 || events[0].Object != "dup-node" || events[1].Object != "fresh-node" {
			t.Fatalf("unexpected audit events: %+v", events)
		}
		if _, err := s.db.VerifyAudit(t.Context(), 0, ""); err != nil {
			t.Fatalf("VerifyAudit failed: %v", err)
		}
	})

	t.Run("deposed_leader_does_not_return_conflict_after_applied", func(t *testing.T) {
		dsn := storetest.PostgresURL(t)
		s := pgAgentHandlers(t, dsn)
		ctrl := pgConnect(t, dsn)
		replaceLeadToken(t, ctrl, "taken-over-l23")

		exists := httpjson.Errorf(api.CodeConflict, "there is already a machine named dup-node; remove it first or choose another name")
		got := s.leadError(context.Background(), exists)
		if !errors.Is(got, store.ErrNotLeader) {
			t.Fatalf("leadError on deposed leader = %v, want store.ErrNotLeader", got)
		}

		// After httpjson.Applied(ctx), ErrNotLeader maps to 500 unknown-outcome
		// rather than a misleading 409 Conflict.
		h := httpjson.Handle(s.log, func(r *http.Request) (any, error) {
			httpjson.Applied(r.Context())
			return nil, s.leadError(r.Context(), exists)
		})
		ts := httptest.NewServer(h)
		defer ts.Close()
		resp, err := http.Post(ts.URL, "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", resp.StatusCode)
		}
		var body api.Error
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(body.Message, "part of the request took effect") {
			t.Fatalf("body.Message = %q, want applied-step warning", body.Message)
		}
	})
}

func TestStoreEnrollAgentAtomic(t *testing.T) {
	ctx := t.Context()
	db := storetest.Open(t)
	now := time.Now().UTC()

	makeTok := func(uses int, labels map[string]string, expiresAt time.Time) (string, string) {
		t.Helper()
		tokID := id.New("jt")
		secret := id.Secret()
		if err := db.PutJoinToken(ctx, &store.JoinToken{
			ID: tokID, Hash: secrets.Hash(secret), Labels: labels, Uses: uses,
			CreatedBy: "admin", CreatedAt: now, ExpiresAt: expiresAt,
		}); err != nil {
			t.Fatal(err)
		}
		return tokID, secrets.Hash(secret)
	}
	checkHash := func(hash string) func(*store.JoinToken) error {
		return func(tok *store.JoinToken) error {
			if tok.Hash != hash {
				return errors.New("bad secret")
			}
			return nil
		}
	}
	auditOK := func(tok *store.JoinToken, ag *store.Agent) (*api.AuditEvent, error) {
		return &api.AuditEvent{
			Actor: tok.CreatedBy, Action: "machine.join", Object: ag.Name,
			Detail: map[string]any{"id": ag.ID, "token": tok.ID},
		}, nil
	}
	assertAuditCount := func(want int) {
		t.Helper()
		events, err := db.Audit(ctx, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != want {
			t.Fatalf("audit count = %d, want %d (%+v)", len(events), want, events)
		}
		if _, err := db.VerifyAudit(ctx, 0, ""); err != nil {
			t.Fatalf("VerifyAudit failed: %v", err)
		}
	}
	assertAgentCount := func(want int) {
		t.Helper()
		all, err := db.Agents(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(all) != want {
			t.Fatalf("agent count = %d, want %d", len(all), want)
		}
	}

	existing := &store.Agent{
		ID: "agt-existing", Name: "existing", CertSerial: "1",
		Labels: map[string]string{"keep": "yes"}, CreatedAt: now, LastSeen: now,
	}
	if err := db.PutAgent(ctx, existing); err != nil {
		t.Fatal(err)
	}

	tokID, hash := makeTok(1, map[string]string{"pool": "gpu"}, now.Add(time.Hour))

	// Nil guards fail closed without spending the token.
	if _, _, err := db.EnrollAgent(ctx, tokID, nil, &store.Agent{ID: "a1", Name: "a1"}, auditOK); err == nil {
		t.Fatal("nil check succeeded")
	}
	if _, _, err := db.EnrollAgent(ctx, tokID, checkHash(hash), nil, auditOK); err == nil {
		t.Fatal("nil agent succeeded")
	}
	if _, _, err := db.EnrollAgent(ctx, tokID, checkHash(hash), &store.Agent{ID: "a1", Name: "a1"}, nil); err == nil {
		t.Fatal("nil audit succeeded")
	}

	// Wrong secret fails without spending token, inserting agent, or auditing.
	if _, _, err := db.EnrollAgent(ctx, tokID, checkHash("wrong"), &store.Agent{ID: "a-bad-secret", Name: "bad-secret"}, auditOK); err == nil {
		t.Fatal("wrong secret succeeded")
	}

	// Duplicate name returns ErrExists without spending token or auditing.
	if _, _, err := db.EnrollAgent(ctx, tokID, checkHash(hash), &store.Agent{ID: "a-dup-name", Name: "existing"}, auditOK); !errors.Is(err, store.ErrExists) {
		t.Fatalf("duplicate name = %v, want ErrExists", err)
	}

	// Duplicate ID returns ErrExists without overwriting existing agent, spending token, or auditing.
	if _, _, err := db.EnrollAgent(ctx, tokID, checkHash(hash), &store.Agent{ID: "agt-existing", Name: "new-name"}, auditOK); !errors.Is(err, store.ErrExists) {
		t.Fatalf("duplicate id = %v, want ErrExists", err)
	}
	gotExisting, err := db.Agent(ctx, "agt-existing")
	if err != nil || gotExisting.Name != "existing" || gotExisting.Labels["keep"] != "yes" {
		t.Fatalf("existing agent overwritten: %+v err=%v", gotExisting, err)
	}

	// Agent marshal error rolls back without spending token or auditing.
	if _, _, err := db.EnrollAgent(ctx, tokID, checkHash(hash), &store.Agent{
		ID: "a-bad-time", Name: "bad-time", CreatedAt: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC),
	}, auditOK); err == nil {
		t.Fatal("invalid agent timestamp succeeded")
	}

	// Audit callback error rolls back token use and agent insert.
	wantAuditErr := errors.New("audit unavailable")
	if _, _, err := db.EnrollAgent(ctx, tokID, checkHash(hash), &store.Agent{ID: "a-audit-err", Name: "audit-err"}, func(*store.JoinToken, *store.Agent) (*api.AuditEvent, error) {
		return nil, wantAuditErr
	}); !errors.Is(err, wantAuditErr) {
		t.Fatalf("audit callback error = %v, want %v", err, wantAuditErr)
	}

	// Audit returning nil event rolls back token use and agent insert.
	if _, _, err := db.EnrollAgent(ctx, tokID, checkHash(hash), &store.Agent{ID: "a-audit-nil", Name: "audit-nil"}, func(*store.JoinToken, *store.Agent) (*api.AuditEvent, error) {
		return nil, nil
	}); err == nil {
		t.Fatal("nil audit event succeeded")
	}

	// Audit detail marshal error rolls back token use and agent insert.
	if _, _, err := db.EnrollAgent(ctx, tokID, checkHash(hash), &store.Agent{ID: "a-audit-marshal", Name: "audit-marshal"}, func(*store.JoinToken, *store.Agent) (*api.AuditEvent, error) {
		return &api.AuditEvent{Actor: "admin", Action: "machine.join", Detail: map[string]any{"bad": make(chan int)}}, nil
	}); err == nil {
		t.Fatal("unmarshalable audit detail succeeded")
	}

	// Pre-canceled context fails without spending token, inserting agent, or auditing.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := db.EnrollAgent(canceled, tokID, checkHash(hash), &store.Agent{ID: "a-canceled", Name: "canceled"}, auditOK); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled enroll = %v, want context.Canceled", err)
	}

	assertAgentCount(1)
	assertAuditCount(0)

	// Expired token fails with ErrNotFound without inserting agent or auditing.
	expTokID, expHash := makeTok(1, nil, now.Add(-time.Second))
	if _, _, err := db.EnrollAgent(ctx, expTokID, checkHash(expHash), &store.Agent{ID: "a-exp", Name: "expired"}, auditOK); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expired token = %v, want ErrNotFound", err)
	}
	assertAgentCount(1)
	assertAuditCount(0)

	// Control: after all failed attempts, the 1-use token succeeds atomically,
	// uses the token's labels (ignoring caller labels), writes a valid audit chain,
	// and cannot be reused.
	cand := &store.Agent{
		ID: "agt-winner", Name: "winner", CertSerial: "abc",
		Labels: map[string]string{"spoof": "no"}, CreatedAt: now, LastSeen: now,
	}
	var savedEv *api.AuditEvent
	tok, ag, err := db.EnrollAgent(ctx, tokID, checkHash(hash), cand, func(t *store.JoinToken, a *store.Agent) (*api.AuditEvent, error) {
		savedEv = &api.AuditEvent{Actor: t.CreatedBy, Action: "machine.join", Object: a.Name, Detail: map[string]any{"id": a.ID, "token": t.ID}}
		return savedEv, nil
	})
	if err != nil {
		t.Fatalf("valid enroll after rollbacks failed: %v", err)
	}
	if tok.Uses != 0 || ag.Labels["pool"] != "gpu" || ag.Labels["spoof"] != "" {
		t.Fatalf("unexpected enroll result: tok.Uses=%d ag.Labels=%v", tok.Uses, ag.Labels)
	}
	if savedEv.Seq != 1 || savedEv.Hash == "" || savedEv.At.IsZero() {
		t.Fatalf("audit event metadata not populated after commit: %+v", savedEv)
	}
	if _, _, err := db.EnrollAgent(ctx, tokID, checkHash(hash), &store.Agent{ID: "agt-second", Name: "second"}, auditOK); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("exhausted token = %v, want ErrNotFound", err)
	}
	assertAgentCount(2)
	assertAuditCount(1)

	// Concurrent same-name enrolls with distinct tokens spend only one token.
	const n = 6
	tokIDs := make([]string, n)
	hashes := make([]string, n)
	for i := range n {
		tokIDs[i], hashes[i] = makeTok(1, nil, now.Add(time.Hour))
	}
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			_, _, errs[i] = db.EnrollAgent(ctx, tokIDs[i], checkHash(hashes[i]), &store.Agent{
				ID: id.New("agt"), Name: "race-same-name", CreatedAt: now, LastSeen: now,
			}, auditOK)
		})
	}
	close(start)
	wg.Wait()
	okCount, existsCount := 0, 0
	for i, err := range errs {
		switch {
		case err == nil:
			okCount++
		case errors.Is(err, store.ErrExists):
			existsCount++
			if _, chkErr := db.CheckJoinToken(ctx, tokIDs[i], checkHash(hashes[i])); chkErr != nil {
				t.Errorf("losing enroll %d burned token: %v", i, chkErr)
			}
		default:
			t.Errorf("unexpected error %d: %v", i, err)
		}
	}
	if okCount != 1 || existsCount != n-1 {
		t.Fatalf("same-name race ok=%d exists=%d, want 1/%d", okCount, existsCount, n-1)
	}
	assertAgentCount(3)
	assertAuditCount(2)

	// Concurrent same-token (1 use) enrolls with distinct names allow only one.
	sharedID, sharedHash := makeTok(1, nil, now.Add(time.Hour))
	errs = make([]error, n)
	start = make(chan struct{})
	for i := range n {
		wg.Go(func() {
			<-start
			_, _, errs[i] = db.EnrollAgent(ctx, sharedID, checkHash(sharedHash), &store.Agent{
				ID: id.New("agt"), Name: id.New("node"), CreatedAt: now, LastSeen: now,
			}, auditOK)
		})
	}
	close(start)
	wg.Wait()
	okCount, notFoundCount := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			okCount++
		case errors.Is(err, store.ErrNotFound):
			notFoundCount++
		default:
			t.Errorf("unexpected same-token error: %v", err)
		}
	}
	if okCount != 1 || notFoundCount != n-1 {
		t.Fatalf("same-token race ok=%d notFound=%d, want 1/%d", okCount, notFoundCount, n-1)
	}
	assertAgentCount(4)
	assertAuditCount(3)
}

func TestFleetEnrollAgentVisibilityAndCancel(t *testing.T) {
	s := startServer(t)
	tokID, secret, _ := makeRawJoinToken(t, s.Server, 1)
	hash := secrets.Hash(secret)
	check := func(tok *store.JoinToken) error {
		if tok.Hash != hash {
			return errors.New("bad secret")
		}
		return nil
	}
	auditOK := func(tok *store.JoinToken, ag *store.Agent) (*api.AuditEvent, error) {
		return &api.AuditEvent{Actor: tok.CreatedBy, Action: "machine.join", Object: ag.Name, Detail: map[string]any{"id": ag.ID, "token": tok.ID}}, nil
	}
	ch := s.fleet.Changed(fleet.Machines)

	// Failed enroll does not change fleet or consume token.
	if _, _, err := s.fleet.EnrollAgent(t.Context(), tokID, check, &store.Agent{ID: "agt-f1", Name: "f1"}, func(*store.JoinToken, *store.Agent) (*api.AuditEvent, error) {
		return nil, errors.New("audit boom")
	}); err == nil {
		t.Fatal("expected audit failure")
	}
	if s.fleet.Agent("agt-f1") != nil {
		t.Fatal("failed enroll leaked agent into fleet")
	}
	select {
	case <-ch:
		t.Fatal("failed enroll triggered fleet change notification")
	default:
	}

	// Successful enroll is immediately visible and notifies watchers; returned copy is isolated.
	_, ag, err := s.fleet.EnrollAgent(t.Context(), tokID, check, &store.Agent{
		ID: "agt-f1", Name: "f1", Labels: map[string]string{"spoof": "no"}, CreatedAt: time.Now().UTC(), LastSeen: time.Now().UTC(),
	}, auditOK)
	if err != nil {
		t.Fatalf("fleet EnrollAgent failed: %v", err)
	}
	select {
	case <-ch:
	default:
		t.Fatal("successful enroll did not notify fleet.Changed(Machines)")
	}
	if got := s.fleet.Agent("agt-f1"); got == nil || got.Name != "f1" {
		t.Fatalf("enrolled agent not visible in fleet: %+v", got)
	}
	if ag.Labels != nil {
		ag.Labels["spoof"] = "mutated"
		if s.fleet.Agent("agt-f1").Labels["spoof"] != "" {
			t.Fatal("mutating returned Labels mutated fleet agent")
		}
	}

	// Verify DB-only duplicate fails without changing fleet or spending token.
	tok2ID, secret2, _ := makeRawJoinToken(t, s.Server, 1)
	hash2 := secrets.Hash(secret2)
	check2 := func(tok *store.JoinToken) error {
		if tok.Hash != hash2 {
			return errors.New("bad secret")
		}
		return nil
	}
	if err := s.db.PutAgent(t.Context(), &store.Agent{ID: "agt-db-only", Name: "db-only", CreatedAt: time.Now().UTC(), LastSeen: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.fleet.EnrollAgent(t.Context(), tok2ID, check2, &store.Agent{ID: "agt-dup", Name: "db-only"}, auditOK); !errors.Is(err, store.ErrExists) {
		t.Fatalf("db-only duplicate = %v, want ErrExists", err)
	}
	if s.fleet.Agent("agt-dup") != nil {
		t.Fatal("duplicate enroll leaked into fleet")
	}
	if _, err := s.db.CheckJoinToken(t.Context(), tok2ID, check2); err != nil {
		t.Fatalf("duplicate enroll spent token2: %v", err)
	}

	// Canceled fleet EnrollAgent leaves fleet and token untouched.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := s.fleet.EnrollAgent(canceled, tok2ID, check2, &store.Agent{ID: "agt-cancel", Name: "cancel-node"}, auditOK); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled fleet EnrollAgent = %v, want context.Canceled", err)
	}
	if _, err := s.db.CheckJoinToken(t.Context(), tok2ID, check2); err != nil {
		t.Fatalf("canceled fleet EnrollAgent spent token2: %v", err)
	}
	if s.fleet.Agent("agt-cancel") != nil {
		t.Fatal("canceled enroll leaked into fleet")
	}
}

func TestPostgresEnrollAgentAtomicAndFenced(t *testing.T) {
	dsn := storetest.PostgresURL(t)
	s := pgAgentHandlers(t, dsn)
	ctrl := pgConnect(t, dsn)
	tokID, secret, full := makeRawJoinToken(t, s.Server, 1)
	hash := secrets.Hash(secret)
	check := func(tok *store.JoinToken) error {
		if tok.Hash != hash {
			return errors.New("bad secret")
		}
		return nil
	}
	auditOK := func(tok *store.JoinToken, ag *store.Agent) (*api.AuditEvent, error) {
		return &api.AuditEvent{Actor: tok.CreatedBy, Action: "machine.join", Object: ag.Name, Detail: map[string]any{"id": ag.ID, "token": tok.ID}}, nil
	}

	// Hold lockAudit on a separate connection so EnrollAgent blocks before COMMIT;
	// caller cancellation must abort cleanly without spending the token, inserting
	// the agent, or losing leadership.
	const lockAudit = int64(0x7268657200000003)
	if _, err := ctrl.Exec(t.Context(), "SELECT pg_advisory_lock($1)", lockAudit); err != nil {
		t.Fatal(err)
	}
	unlocked := false
	defer func() {
		if !unlocked {
			_, _ = ctrl.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", lockAudit)
		}
	}()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, _, err := s.fleet.EnrollAgent(ctx, tokID, check, &store.Agent{
			ID: "agt-pg-cancel", Name: "pg-cancel", CreatedAt: time.Now().UTC(), LastSeen: time.Now().UTC(),
		}, auditOK)
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if errors.Is(err, store.ErrCommitUncertain) || !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled PG EnrollAgent = %v, want plain context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled PG EnrollAgent did not abort while blocked on lockAudit")
	}
	if _, err := ctrl.Exec(t.Context(), "SELECT pg_advisory_unlock($1)", lockAudit); err != nil {
		t.Fatal(err)
	}
	unlocked = true
	if err := s.db.CheckLead(t.Context()); err != nil {
		t.Fatalf("leader lost after pre-commit cancel: %v", err)
	}
	if s.fleet.Agent("agt-pg-cancel") != nil {
		t.Fatal("canceled PG enroll leaked into fleet")
	}
	if _, err := s.db.CheckJoinToken(t.Context(), tokID, check); err != nil {
		t.Fatalf("canceled PG enroll spent token: %v", err)
	}

	// Depose leader: HTTP enroll must return 503 not_leader without spending token.
	replaceLeadToken(t, ctrl, "taken-over-l23-atomic")
	_, csr, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	anon := &httpjson.Client{
		HTTP: &http.Client{Transport: &http.Transport{TLSClientConfig: pki.PinnedTLS(s.ca.Fingerprint())}},
		Base: s.base,
	}
	if _, err := anon.Do(t.Context(), http.MethodPost, "/agent/v1/enroll", api.EnrollRequest{
		Token: api.Secret(full), CSR: csr, Name: "pg-deposed",
	}, &api.EnrollResponse{}); !httpjson.IsCode(err, api.CodeNotLeader) {
		t.Fatalf("deposed PG enroll = %v, want %s", err, api.CodeNotLeader)
	}
	if _, err := s.db.CheckJoinToken(t.Context(), tokID, check); err != nil {
		t.Fatalf("deposed PG enroll spent token: %v", err)
	}
}
