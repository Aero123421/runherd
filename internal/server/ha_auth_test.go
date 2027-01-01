package server

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func newAgentClient(t *testing.T, s *Server, base string, pair tls.Certificate) *httpjson.Client {
	t.Helper()
	conf, err := pki.ClientTLS(s.ca.PEM(), func() (*tls.Certificate, error) { return &pair, nil })
	if err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{TLSClientConfig: conf}
	t.Cleanup(tr.CloseIdleConnections)
	return &httpjson.Client{HTTP: &http.Client{Transport: tr}, Base: base}
}

func mintNewerAgentCert(t *testing.T, s *Server, agentID, prevSerial string) (tls.Certificate, string) {
	t.Helper()
	key, csr, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	certPEM, serial, err := s.ca.RenewAgent(csr, agentID, prevSerial)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(certPEM), []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	return pair, serial
}

func makeRawJoinToken(t *testing.T, s *Server, uses int) (tokenID, secret, full string) {
	t.Helper()
	tokenID = id.New("jt")
	secret = id.Secret()
	tok := &store.JoinToken{
		ID:        tokenID,
		Hash:      secrets.Hash(secret),
		Uses:      uses,
		CreatedBy: "test",
		CreatedAt: time.Now().UTC(),
		ExpiresAt: time.Now().Add(time.Hour).UTC(),
	}
	if err := s.db.PutJoinToken(t.Context(), tok); err != nil {
		t.Fatal(err)
	}
	return tokenID, secret, tokenID + "." + secret
}

func enrollNameLockCount() int {
	enrollNameLocks.mu.Lock()
	defer enrollNameLocks.mu.Unlock()
	return len(enrollNameLocks.m)
}

// Run the real handlers with PostgreSQL leadership but no shutdown watcher.
// The first rejected request relinquishes leadership. A live server can close
// its listener before the remaining routes have a chance to answer.
func pgAgentHandlers(t *testing.T, dsn string) *testServer {
	t.Helper()
	cfg := config.Server{DataDir: t.TempDir(), Database: dsn, Listen: "127.0.0.1:7443", UI: config.UI{Listen: "off"}}
	if err := cfg.Finish(); err != nil {
		t.Fatal(err)
	}
	s, err := New(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Close() })
	_, release, err := s.db.Lead(t.Context(), func() {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	if err := s.open(t.Context()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(s.routes())
	srv.TLS = s.ca.ServerTLS()
	srv.StartTLS()
	t.Cleanup(srv.Close)
	// Enroll test machines against this listener, including after a renewal.
	s.cfg.URLs = []string{srv.URL}
	return &testServer{Server: s, t: t, base: srv.URL}
}

// H2: all agent routes must be lead-gated and return 503 not_leader on a deposed leader.
func TestAgentRoutesRejectDeposedPGLeader(t *testing.T) {
	dsn := storetest.PostgresURL(t)
	s := pgAgentHandlers(t, dsn)

	// Mint a valid CA-signed cert for an agent absent from s's in-memory fleet
	// to prove deposed leaders return 503 not_leader instead of 410 removed.
	key, csr, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	certPEM, _, err := s.ca.IssueAgent(csr, id.New("agt"))
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(certPEM), []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	unknown := newAgentClient(t, s.Server, s.base, pair)

	ctrl := pgConnect(t, dsn)
	replaceLeadToken(t, ctrl, "taken-over-h2-routes")

	routes := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/agent/v1/whoami", nil},
		{http.MethodPost, "/agent/v1/renew", api.RenewRequest{CSR: csr}},
		{http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "s", Seq: 1}},
		{http.MethodPost, "/agent/v1/cache/lookup", api.CacheLookupRequest{}},
		{http.MethodPost, "/agent/v1/cache/reserve", api.CacheReserveRequest{}},
		{http.MethodPost, "/agent/v1/cache/commit", api.CacheCommitRequest{}},
		{http.MethodPost, "/agent/v1/cache/abort", api.CacheAbortRequest{}},
		{http.MethodPost, "/agent/v1/cache/object", api.ObjectRequest{}},
		{http.MethodPost, "/agent/v1/cache/inventory", api.InventoryRequest{}},
		{http.MethodPost, "/agent/v1/images/built", api.ImageBuiltRequest{}},
		{http.MethodPost, api.PeerCheckPath, api.PeerCheckRequest{AgentID: "agt_x", CertSerial: "abc"}},
	}
	for _, rt := range routes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			_, err := unknown.Do(t.Context(), rt.method, rt.path, rt.body, nil)
			if !httpjson.IsCode(err, api.CodeNotLeader) {
				t.Fatalf("%s %s on deposed leader = %v, want %s", rt.method, rt.path, err, api.CodeNotLeader)
			}
		})
	}
}

func TestAgentRoutesRequireAuth(t *testing.T) {
	s := startServer(t)
	anon := &httpjson.Client{
		HTTP: &http.Client{Transport: &http.Transport{TLSClientConfig: pki.PinnedTLS(s.ca.Fingerprint())}},
		Base: s.base,
	}
	for _, rt := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/agent/v1/whoami", nil},
		{http.MethodPost, "/agent/v1/renew", api.RenewRequest{}},
		{http.MethodPost, "/agent/v1/sync", api.SyncRequest{}},
		{http.MethodPost, "/agent/v1/cache/lookup", api.CacheLookupRequest{}},
		{http.MethodPost, "/agent/v1/cache/reserve", api.CacheReserveRequest{}},
		{http.MethodPost, "/agent/v1/cache/commit", api.CacheCommitRequest{}},
		{http.MethodPost, "/agent/v1/cache/abort", api.CacheAbortRequest{}},
		{http.MethodPost, "/agent/v1/cache/object", api.ObjectRequest{}},
		{http.MethodPost, "/agent/v1/cache/inventory", api.InventoryRequest{}},
		{http.MethodPost, "/agent/v1/images/built", api.ImageBuiltRequest{}},
		{http.MethodPost, api.PeerCheckPath, api.PeerCheckRequest{}},
	} {
		if _, err := anon.Do(t.Context(), rt.method, rt.path, rt.body, nil); !httpjson.IsCode(err, api.CodeUnauthorized) {
			t.Errorf("unauthenticated %s %s = %v, want unauthorized", rt.method, rt.path, err)
		}
	}
}

// H4: precondition failures and duplicate names (in fleet or DB) never burn join tokens.
func TestEnrollPreconditionsPreserveJoinToken(t *testing.T) {
	s := startServer(t)
	stranger := s.person(api.RoleViewer)
	stranger.Token = ""

	_, csr, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}

	// Put one agent in DB only (not in s.fleet) to verify DB-level uniqueness check.
	dbOnly := &store.Agent{
		ID: id.New("agt"), Name: "db-only", CertSerial: "deadbeef",
		CreatedAt: time.Now().UTC(), LastSeen: time.Now().UTC(),
	}
	if err := s.db.PutAgent(t.Context(), dbOnly); err != nil {
		t.Fatal(err)
	}
	// And one normal enrolled machine in both DB and fleet.
	s.machine("taken-fleet", api.Facts{})

	tokID, _, full := makeRawJoinToken(t, s.Server, 1)

	// Bad name.
	if _, err := stranger.Do(t.Context(), http.MethodPost, "/agent/v1/enroll", api.EnrollRequest{
		Token: api.Secret(full), CSR: csr, Name: "   ",
	}, nil); !httpjson.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("empty name = %v, want bad_request", err)
	}
	// Wrong secret.
	if _, err := stranger.Do(t.Context(), http.MethodPost, "/agent/v1/enroll", api.EnrollRequest{
		Token: api.Secret(tokID + ".wrongsecret"), CSR: csr, Name: "fresh",
	}, nil); !httpjson.IsCode(err, api.CodeUnauthorized) {
		t.Fatalf("wrong secret = %v, want unauthorized", err)
	}
	// Invalid CSR.
	if _, err := stranger.Do(t.Context(), http.MethodPost, "/agent/v1/enroll", api.EnrollRequest{
		Token: api.Secret(full), CSR: "not-a-csr", Name: "fresh",
	}, nil); !httpjson.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("invalid csr = %v, want bad_request", err)
	}
	// Duplicate name in fleet.
	if _, err := stranger.Do(t.Context(), http.MethodPost, "/agent/v1/enroll", api.EnrollRequest{
		Token: api.Secret(full), CSR: csr, Name: "taken-fleet",
	}, nil); !httpjson.IsCode(err, api.CodeConflict) {
		t.Fatalf("fleet duplicate = %v, want conflict", err)
	}
	// Duplicate name in DB only.
	if _, err := stranger.Do(t.Context(), http.MethodPost, "/agent/v1/enroll", api.EnrollRequest{
		Token: api.Secret(full), CSR: csr, Name: "db-only",
	}, nil); !httpjson.IsCode(err, api.CodeConflict) {
		t.Fatalf("db-only duplicate = %v, want conflict", err)
	}

	// Token must still be usable for a fresh machine name.
	var resp api.EnrollResponse
	if _, err := stranger.Do(t.Context(), http.MethodPost, "/agent/v1/enroll", api.EnrollRequest{
		Token: api.Secret(full), CSR: csr, Name: "fresh",
	}, &resp); err != nil {
		t.Fatalf("valid enroll after failed preconditions failed: %v", err)
	}
	if resp.AgentID == "" || resp.Certificate == "" {
		t.Fatalf("incomplete enroll response: %+v", resp)
	}
	if got := enrollNameLockCount(); got != 0 {
		t.Fatalf("enrollNameLocks leaked %d entries", got)
	}
}

func TestEnrollCanceledWaitingOnNameLockPreservesToken(t *testing.T) {
	s := startServer(t)
	_, _, full := makeRawJoinToken(t, s.Server, 1)
	_, csr, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}

	unlock, err := s.lockEnrollName(t.Context(), "contended")
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(api.EnrollRequest{Token: api.Secret(full), CSR: csr, Name: "contended"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	req := httptest.NewRequest(http.MethodPost, "/agent/v1/enroll", strings.NewReader(string(body))).WithContext(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := s.enroll(req)
		done <- err
	}()
	time.Sleep(25 * time.Millisecond)
	cancel()
	unlock()

	err = <-done
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled enroll = %v, want context.Canceled", err)
	}
	// Token must still have its use intact.
	if _, err := s.db.CheckJoinToken(t.Context(), strings.Split(full, ".")[0], func(*store.JoinToken) error { return nil }); err != nil {
		t.Fatalf("token was consumed despite cancel before lock: %v", err)
	}
	if got := enrollNameLockCount(); got != 0 {
		t.Fatalf("enrollNameLocks leaked %d entries", got)
	}
}

func TestEnrollConcurrentDuplicateNameConsumesOneToken(t *testing.T) {
	s := startServer(t)
	stranger := s.person(api.RoleViewer)
	stranger.Token = ""

	const n = 6
	tokIDs := make([]string, n)
	fulls := make([]string, n)
	csrs := make([]string, n)
	for i := range n {
		tokIDs[i], _, fulls[i] = makeRawJoinToken(t, s.Server, 1)
		_, csr, err := pki.NewKey()
		if err != nil {
			t.Fatal(err)
		}
		csrs[i] = csr
	}

	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			_, errs[i] = stranger.Do(t.Context(), http.MethodPost, "/agent/v1/enroll", api.EnrollRequest{
				Token: api.Secret(fulls[i]), CSR: csrs[i], Name: "raced-name",
			}, &api.EnrollResponse{})
		})
	}
	close(start)
	wg.Wait()

	okCount, conflictCount := 0, 0
	unused := 0
	for i, err := range errs {
		switch {
		case err == nil:
			okCount++
		case httpjson.IsCode(err, api.CodeConflict):
			conflictCount++
			if _, chkErr := s.db.CheckJoinToken(t.Context(), tokIDs[i], func(*store.JoinToken) error { return nil }); chkErr != nil {
				t.Errorf("losing enroll %d burned its join token: %v", i, chkErr)
			} else {
				unused++
			}
		default:
			t.Errorf("unexpected error from enroll %d: %v", i, err)
		}
	}
	if okCount != 1 || conflictCount != n-1 || unused != n-1 {
		t.Fatalf("ok=%d conflict=%d unused=%d, want 1/%d/%d", okCount, conflictCount, unused, n-1, n-1)
	}
	if got := enrollNameLockCount(); got != 0 {
		t.Fatalf("enrollNameLocks leaked %d entries", got)
	}
}

func TestEnrollDeposedPGLeaderReturnsNotLeader(t *testing.T) {
	dsn := storetest.PostgresURL(t)
	s := pgAgentHandlers(t, dsn)
	_, _, full := makeRawJoinToken(t, s.Server, 1)
	_, csr, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	ctrl := pgConnect(t, dsn)
	replaceLeadToken(t, ctrl, "taken-over-h4-enroll")
	anon := &httpjson.Client{
		HTTP: &http.Client{Transport: &http.Transport{TLSClientConfig: pki.PinnedTLS(s.ca.Fingerprint())}},
		Base: s.base,
	}
	if _, err := anon.Do(t.Context(), http.MethodPost, "/agent/v1/enroll", api.EnrollRequest{
		Token: api.Secret(full), CSR: csr, Name: "new-node",
	}, &api.EnrollResponse{}); !httpjson.IsCode(err, api.CodeNotLeader) {
		t.Fatalf("enroll on deposed leader = %v, want %s", err, api.CodeNotLeader)
	}
}

// H4: DB-level UseJoinTokenForName rejects duplicate names without decrementing uses.
func TestStoreUseJoinTokenForName(t *testing.T) {
	s := startServer(t)
	tokID, secret, _ := makeRawJoinToken(t, s.Server, 1)
	hash := secrets.Hash(secret)
	if err := s.db.PutAgent(t.Context(), &store.Agent{
		ID: id.New("agt"), Name: "existing", CertSerial: "1",
		CreatedAt: time.Now().UTC(), LastSeen: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	check := func(tok *store.JoinToken) error {
		if tok.Hash != hash {
			return errors.New("bad secret")
		}
		return nil
	}
	if _, err := s.db.UseJoinTokenForName(t.Context(), tokID, "existing", check); !errors.Is(err, store.ErrExists) {
		t.Fatalf("duplicate name = %v, want ErrExists", err)
	}
	if _, err := s.db.UseJoinTokenForName(t.Context(), tokID, "unique", check); err != nil {
		t.Fatalf("token should still be usable: %v", err)
	}
	if _, err := s.db.UseJoinTokenForName(t.Context(), tokID, "unique-2", check); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("exhausted token = %v, want ErrNotFound", err)
	}
}

// M1: cert promotion audit must NOT mark the request non-replayable, while
// subsequent non-idempotent steps (s.audit / appsConnect) still turn 503 into 500.
func TestCertPromotionRemainsReplayableWhileEffectsDoNot(t *testing.T) {
	t.Run("cert_promote_then_not_leader_returns_503", func(t *testing.T) {
		s := startServer(t)
		m := s.machine("one", api.Facts{})
		a := s.fleet.Agent(m.AgentID())
		pair, newSerial := mintNewerAgentCert(t, s.Server, a.ID, a.CertSerial)

		mux := http.NewServeMux()
		mux.Handle("POST /test/sync", s.forLeadAgents(func(r *http.Request, _ *store.Agent) (any, error) {
			return nil, store.ErrNotLeader
		}))
		srv := httptest.NewUnstartedServer(mux)
		srv.TLS = s.ca.ServerTLS()
		srv.StartTLS()
		defer srv.Close()

		c := newAgentClient(t, s.Server, srv.URL, pair)
		_, err := c.Do(t.Context(), http.MethodPost, "/test/sync", nil, nil)
		if !httpjson.IsCode(err, api.CodeNotLeader) {
			t.Fatalf("err after cert promotion + ErrNotLeader = %v, want %s", err, api.CodeNotLeader)
		}
		got := s.fleet.Agent(a.ID)
		if got.CertSerial != newSerial || got.PrevSerial != "" {
			t.Fatalf("cert state = (%q, %q), want (%q, \"\")", got.CertSerial, got.PrevSerial, newSerial)
		}
	})

	t.Run("cert_promote_then_non_replayable_audit_returns_500", func(t *testing.T) {
		s := startServer(t)
		m := s.machine("one", api.Facts{})
		a := s.fleet.Agent(m.AgentID())
		pair, _ := mintNewerAgentCert(t, s.Server, a.ID, a.CertSerial)

		mux := http.NewServeMux()
		mux.Handle("POST /test/effect", s.forLeadAgents(func(r *http.Request, a *store.Agent) (any, error) {
			if err := s.audit(r.Context(), auth.Identity{Name: "machine:" + a.Name}, "test.effect", a.Name, nil); err != nil {
				return nil, err
			}
			return nil, store.ErrNotLeader
		}))
		srv := httptest.NewUnstartedServer(mux)
		srv.TLS = s.ca.ServerTLS()
		srv.StartTLS()
		defer srv.Close()

		c := newAgentClient(t, s.Server, srv.URL, pair)
		_, err := c.Do(t.Context(), http.MethodPost, "/test/effect", nil, nil)
		if !httpjson.IsCode(err, api.CodeInternal) || !httpjson.Decided(err) {
			t.Fatalf("err after non-replayable audit + ErrNotLeader = %v (decided=%v), want terminal internal", err, httpjson.Decided(err))
		}
	})

	t.Run("cert_promote_then_uncertain_commit_returns_500", func(t *testing.T) {
		s := startServer(t)
		m := s.machine("one", api.Facts{})
		a := s.fleet.Agent(m.AgentID())
		pair, _ := mintNewerAgentCert(t, s.Server, a.ID, a.CertSerial)

		mux := http.NewServeMux()
		mux.Handle("POST /test/uncertain", s.forLeadAgents(func(r *http.Request, _ *store.Agent) (any, error) {
			return nil, fmt.Errorf("save: %w", store.ErrCommitUncertain)
		}))
		srv := httptest.NewUnstartedServer(mux)
		srv.TLS = s.ca.ServerTLS()
		srv.StartTLS()
		defer srv.Close()

		c := newAgentClient(t, s.Server, srv.URL, pair)
		_, err := c.Do(t.Context(), http.MethodPost, "/test/uncertain", nil, nil)
		if !httpjson.IsCode(err, api.CodeInternal) || !httpjson.Decided(err) {
			t.Fatalf("err after cert promotion + ErrCommitUncertain = %v (decided=%v), want terminal internal", err, httpjson.Decided(err))
		}
	})
}

func TestAppsConnectPostTradeNotLeaderReturns500(t *testing.T) {
	dsn := storetest.PostgresURL(t)
	keyFile := filepath.Join(t.TempDir(), "master.key")
	s, _ := startPGServer(t, dsn, keyFile, nil, nil, true)
	ctrl := pgConnect(t, dsn)

	var traded atomic.Int32
	fake := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		traded.Add(1)
		// Replace the leader token as GitHub answers 200 so the subsequent audit/PutApp fails with ErrNotLeader.
		replaceLeadToken(t, ctrl, "taken-over-after-trade")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":1,"slug":"test-app","client_id":"cid-1","html_url":"https://github.example/apps/test-app","pem":"fake-pem"}`))
	}))
	defer fake.Close()

	s.http = fake.Client()
	admin := s.person(api.RoleAdmin)
	_, err := admin.Do(t.Context(), http.MethodPost, "/api/v1/apps", api.ConnectGitHubRequest{
		Name: "traded-then-deposed", URL: fake.URL, Code: api.Secret("once-code"),
	}, nil)
	if traded.Load() != 1 {
		t.Fatalf("Trade called %d times, want 1", traded.Load())
	}
	if !httpjson.IsCode(err, api.CodeInternal) || !httpjson.Decided(err) {
		t.Fatalf("appsConnect after trade + leader loss = %v (decided=%v), want terminal internal", err, httpjson.Decided(err))
	}
}

// M2: concurrent renew and newer-cert promotion must never roll back CertSerial
// or resurrect PrevSerial after promotion.
func TestConcurrentRenewAndPromoteNeverRollBackSerial(t *testing.T) {
	s := startServer(t)
	m := s.machine("one", api.Facts{})
	a := s.fleet.Agent(m.AgentID())
	oldSerial := a.CertSerial

	// Mint a newer certificate directly from the CA (simulating a restored DB snapshot).
	snapPair, snapSerial := mintNewerAgentCert(t, s.Server, a.ID, oldSerial)
	snapClient := newAgentClient(t, s.Server, s.base, snapPair)

	// Prepare CSRs for concurrent renewals using the old certificate.
	const n = 8
	csrs := make([]string, n)
	for i := range n {
		_, csr, err := pki.NewKey()
		if err != nil {
			t.Fatal(err)
		}
		csrs[i] = csr
	}

	var (
		snapOK atomic.Bool
		start  = make(chan struct{})
		wg     sync.WaitGroup
	)
	wg.Go(func() {
		<-start
		_, err := snapClient.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, &api.WhoAmI{})
		if err == nil {
			snapOK.Store(true)
		} else if !httpjson.IsCode(err, api.CodeUnauthorized) {
			t.Errorf("snap whoami unexpected error: %v", err)
		}
	})
	for i := range n {
		wg.Go(func() {
			<-start
			var resp api.RenewResponse
			_, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/renew", api.RenewRequest{CSR: csrs[i]}, &resp)
			if err != nil && !httpjson.IsCode(err, api.CodeUnauthorized) {
				t.Errorf("renew %d unexpected error: %v", i, err)
			}
		})
	}
	close(start)
	wg.Wait()

	after := s.fleet.Agent(a.ID)
	if !pki.Newer(after.CertSerial, oldSerial) {
		t.Fatalf("CertSerial regressed or stalled: after=%q old=%q", after.CertSerial, oldSerial)
	}
	if snapOK.Load() {
		if after.CertSerial != snapSerial && !pki.Newer(after.CertSerial, snapSerial) {
			t.Fatalf("CertSerial rolled back below promoted snapshot cert: after=%q snap=%q", after.CertSerial, snapSerial)
		}
		if after.CertSerial == snapSerial && after.PrevSerial != "" {
			t.Fatalf("PrevSerial resurrected after snapshot promotion: %+v", after)
		}
		if after.CertSerial == snapSerial {
			if _, err := m.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, nil); !httpjson.IsCode(err, api.CodeUnauthorized) {
				t.Fatalf("old cert accepted after snapshot promotion: %v", err)
			}
		}
	} else {
		// Snapshot cert was rejected, so a concurrent renew must have beaten it with a newer serial.
		if !pki.Newer(after.CertSerial, snapSerial) {
			t.Fatalf("snapshot cert rejected even though CertSerial=%q is not newer than snap=%q", after.CertSerial, snapSerial)
		}
	}
}

func TestRenewWaitingBehindCertPromotionIsRejectedWithoutRollback(t *testing.T) {
	s := startServer(t)
	m := s.machine("one", api.Facts{})
	a := s.fleet.Agent(m.AgentID())
	oldSerial := a.CertSerial

	snapPair, snapSerial := mintNewerAgentCert(t, s.Server, a.ID, oldSerial)
	snapClient := newAgentClient(t, s.Server, s.base, snapPair)

	// Prepare a renew request presenting the old cert, holding lockCertPromote
	// so renew stalls after leadAgent succeeded while snapshot promotion completes.
	_, csr, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	unlock := s.lockCertPromote(a.ID)
	renewErr := make(chan error, 1)
	go func() {
		_, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/renew", api.RenewRequest{CSR: csr}, &api.RenewResponse{})
		renewErr <- err
	}()
	// Wait briefly for renew to authenticate and block on lockCertPromote.
	time.Sleep(30 * time.Millisecond)

	// Simulate snapshot promotion directly on the agent record while lock is held
	// (equivalent to s.agent having won lockCertPromote first).
	if _, err := s.fleet.UpdateAgent(t.Context(), a.ID, func(ag *store.Agent) error {
		ag.CertSerial, ag.PrevSerial = snapSerial, ""
		return nil
	}); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()

	err = <-renewErr
	if !httpjson.IsCode(err, api.CodeUnauthorized) {
		t.Fatalf("stale renew after promotion = %v, want unauthorized", err)
	}
	after := s.fleet.Agent(a.ID)
	if after.CertSerial != snapSerial || after.PrevSerial != "" {
		t.Fatalf("agent cert state after stale renew = (%q, %q), want (%q, \"\")", after.CertSerial, after.PrevSerial, snapSerial)
	}
	if _, err := snapClient.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, &api.WhoAmI{}); err != nil {
		t.Fatalf("promoted cert stopped working: %v", err)
	}
}
