package server

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	_ "modernc.org/sqlite"

	"github.com/Aero123421/runherd/internal/agent"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/client"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
	"github.com/Aero123421/runherd/internal/vm"
	"github.com/Aero123421/runherd/internal/vm/vmtest"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "rhrec-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func startRecoveryServer(t *testing.T, cfg config.Server, logOut io.Writer) (*Server, string, context.CancelFunc, <-chan error) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Listen = l.Addr().String()
	cfg.UI.Listen = "off"
	if err := cfg.Finish(); err != nil {
		l.Close()
		t.Fatal(err)
	}
	if logOut == nil {
		logOut = io.Discard
	}
	ctx, cancel := context.WithCancel(context.Background())
	s, err := NewRecovery(ctx, cfg, slog.New(slog.NewTextHandler(logOut, nil)))
	if err != nil {
		cancel()
		l.Close()
		t.Fatalf("NewRecovery: %v", err)
	}
	s.listener = l
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	select {
	case addr := <-s.Addr:
		return s, "https://" + addr, cancel, done
	case err := <-done:
		cancel()
		t.Fatalf("recovery server exited early: %v", err)
	case <-time.After(20 * time.Second):
		cancel()
		t.Fatal("recovery server did not start")
	}
	return nil, "", nil, nil
}

func agentDirClient(t *testing.T, dir, base string) *httpjson.Client {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "identity.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ident struct{ Certificate, Key, CA string }
	if err := json.Unmarshal(data, &ident); err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(ident.Certificate), []byte(ident.Key))
	if err != nil {
		t.Fatal(err)
	}
	conf, err := pki.ClientTLS(ident.CA, func() (*tls.Certificate, error) { return &pair, nil })
	if err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{TLSClientConfig: conf}
	t.Cleanup(tr.CloseIdleConnections)
	return &httpjson.Client{HTTP: &http.Client{Transport: tr, Timeout: 10 * time.Second}, Base: base}
}

func renewAgentClient(t *testing.T, link *agent.Link, base string) *httpjson.Client {
	t.Helper()
	key, csr, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	var resp api.RenewResponse
	if _, err := link.Do(t.Context(), http.MethodPost, "/agent/v1/renew", api.RenewRequest{CSR: csr}, &resp); err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(resp.Certificate), []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	conf, err := pki.ClientTLS(resp.CA, func() (*tls.Certificate, error) { return &pair, nil })
	if err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{TLSClientConfig: conf}
	t.Cleanup(tr.CloseIdleConnections)
	return &httpjson.Client{HTTP: &http.Client{Transport: tr, Timeout: 10 * time.Second}, Base: base}
}

func foreignAgentClient(t *testing.T, caPEM, base string) *httpjson.Client {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Foreign CA"},
		NotBefore: time.Unix(0, 0), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	caDER, _ := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	caCert, _ := x509.ParseCertificate(caDER)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "agt-foreign"},
		NotBefore: time.Unix(0, 0), NotAfter: time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		URIs:        []*url.URL{{Scheme: "runherd-agent", Opaque: "agt-foreign"}},
	}
	leafDER, _ := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, leafKey.Public(), caKey)
	keyDER, _ := x509.MarshalPKCS8PrivateKey(leafKey)
	pair, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
	)
	if err != nil {
		t.Fatal(err)
	}
	conf, err := pki.ClientTLS(caPEM, func() (*tls.Certificate, error) { return &pair, nil })
	if err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{TLSClientConfig: conf}
	t.Cleanup(tr.CloseIdleConnections)
	return &httpjson.Client{HTTP: &http.Client{Transport: tr, Timeout: 10 * time.Second}, Base: base}
}

func assertStatus(t *testing.T, client *http.Client, method, target, body string, headers map[string]string, want int, wantCode string) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, target, r)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		t.Errorf("%s %s: status = %d, want %d; body = %s", method, target, resp.StatusCode, want, data)
		return
	}
	var e api.Error
	if err := json.Unmarshal(data, &e); err != nil || e.Code != wantCode {
		t.Errorf("%s %s: body = %s, want code %q", method, target, data, wantCode)
	}
	if want == http.StatusServiceUnavailable && (resp.Header.Get("Retry-After") == "" || e.RetryAfterSeconds <= 0) {
		t.Errorf("%s %s: missing Retry-After", method, target)
	}
}

func TestRecoveryFailClosed(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	makeCfg := func(dir string) config.Server {
		cfg := config.Server{DataDir: dir, Listen: "127.0.0.1:0", UI: config.UI{Listen: "off"}}
		if err := cfg.Finish(); err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	t.Run("missing_sqlite_and_datadir", func(t *testing.T) {
		parent := t.TempDir()
		missing := filepath.Join(parent, "nope")
		key := filepath.Join(parent, "master.key")
		if _, err := secrets.Open(t.Context(), config.KeySource{File: key}, true); err != nil {
			t.Fatal(err)
		}
		cfg := makeCfg(missing)
		cfg.MasterKey = config.KeySource{File: key}
		if _, err := NewRecovery(t.Context(), cfg, log); err == nil {
			t.Fatal("expected error for missing SQLite DB")
		}
		if _, err := os.Stat(missing); !os.IsNotExist(err) {
			t.Fatalf("missing data_dir was created: %v", err)
		}
	})

	t.Run("empty_and_blank_sqlite", func(t *testing.T) {
		for _, mode := range []string{"empty", "garbage", "blank"} {
			dir := t.TempDir()
			cfg := makeCfg(dir)
			if _, err := secrets.Open(t.Context(), cfg.MasterKey, true); err != nil {
				t.Fatal(err)
			}
			dbPath := filepath.Join(dir, store.File)
			switch mode {
			case "empty":
				_ = os.WriteFile(dbPath, nil, 0o600)
			case "garbage":
				_ = os.WriteFile(dbPath, []byte("not sqlite"), 0o600)
			case "blank":
				db, err := sql.Open("sqlite", dbPath)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.Exec("CREATE TABLE other (id INT)"); err != nil {
					t.Fatal(err)
				}
				db.Close()
			}
			if _, err := NewRecovery(t.Context(), cfg, log); err == nil {
				t.Errorf("%s: expected error", mode)
			}
		}
	})

	t.Run("missing_pki_keys", func(t *testing.T) {
		dir := t.TempDir()
		cfg := makeCfg(dir)
		box, err := secrets.Open(t.Context(), cfg.MasterKey, true)
		if err != nil {
			t.Fatal(err)
		}
		db, err := store.Open(t.Context(), "", filepath.Join(dir, store.File))
		if err != nil {
			t.Fatal(err)
		}
		db.Close()
		if _, err := NewRecovery(t.Context(), cfg, log); err == nil {
			t.Fatal("expected error when pki.ca/pki.signing are missing")
		}
		db, _ = store.Open(t.Context(), "", filepath.Join(dir, store.File))
		sealed, _ := box.Seal("pki.ca", []byte("x"))
		_ = db.Set(t.Context(), "pki.ca", sealed)
		db.Close()
		if _, err := NewRecovery(t.Context(), cfg, log); err == nil {
			t.Fatal("expected error when pki.signing is missing")
		}
	})

	t.Run("missing_and_wrong_master_key", func(t *testing.T) {
		src := startServer(t)
		backup := filepath.Join(shortTempDir(t), store.File)
		if err := store.Copy(t.Context(), src.cfg.DataDir, backup); err != nil {
			t.Fatal(err)
		}
		dir := shortTempDir(t)
		copyFile(t, backup, filepath.Join(dir, store.File))
		cfg := makeCfg(dir)
		if _, err := NewRecovery(t.Context(), cfg, log); err == nil {
			t.Fatal("expected error for missing master key")
		}
		if _, err := os.Stat(cfg.MasterKey.File); !os.IsNotExist(err) {
			t.Fatalf("recovery created master.key: %v", err)
		}
		wrongKey := filepath.Join(t.TempDir(), "wrong.key")
		if _, err := secrets.Open(t.Context(), config.KeySource{File: wrongKey}, true); err != nil {
			t.Fatal(err)
		}
		cfg.MasterKey = config.KeySource{File: wrongKey}
		if _, err := NewRecovery(t.Context(), cfg, log); err == nil {
			t.Fatal("expected error for wrong master key")
		}
	})

	t.Run("empty_and_wrong_key_postgres", func(t *testing.T) {
		pgURL := storetest.PostgresURL(t)
		dir := t.TempDir()
		cfg := makeCfg(dir)
		cfg.Database = pgURL
		box, err := secrets.Open(t.Context(), cfg.MasterKey, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := NewRecovery(t.Context(), cfg, log); err == nil {
			t.Fatal("expected error for empty PostgreSQL DB")
		}
		conn, err := pgx.Connect(t.Context(), pgURL)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(t.Context())
		var exists bool
		if err := conn.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = 'schema_version')").Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Fatal("recovery migrated an empty PostgreSQL DB")
		}
		db, err := store.Open(t.Context(), pgURL, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pki.Open(t.Context(), db, box); err != nil {
			t.Fatal(err)
		}
		db.Close()
		wrongKey := filepath.Join(t.TempDir(), "wrong.key")
		if _, err := secrets.Open(t.Context(), config.KeySource{File: wrongKey}, true); err != nil {
			t.Fatal(err)
		}
		cfg.MasterKey = config.KeySource{File: wrongKey}
		if _, err := NewRecovery(t.Context(), cfg, log); err == nil {
			t.Fatal("expected error for wrong master key on PostgreSQL")
		}
	})
}

func TestRecoveryModeHTTPFlow(t *testing.T) {
	orig := startServer(t)
	join := func(name string) (string, *agent.Link) {
		t.Helper()
		tok, err := orig.JoinToken(t.Context(), "test", api.CreateJoinRequest{})
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := agent.Join(t.Context(), dir, tok.Join.Reveal(), name, api.Facts{Hostname: name, Platform: api.HostPlatform()}); err != nil {
			t.Fatal(err)
		}
		l, err := agent.OpenLink(dir)
		if err != nil {
			t.Fatal(err)
		}
		return dir, l
	}

	knownDir, knownLink := join("known-host")
	knownID := knownLink.AgentID()
	replacedDir, replacedLink := join("replaced-host")
	replacedOldClient := agentDirClient(t, replacedDir, orig.base)
	replacedNewClient := renewAgentClient(t, replacedLink, orig.base)
	if _, err := replacedNewClient.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, nil); err != nil {
		t.Fatal(err)
	}

	oldTime := time.Now().UTC().Add(-60 * 24 * time.Hour)
	if err := orig.db.PutJob(t.Context(), &store.Job{ID: "job-old", ScaleSetID: "s1", RequestID: 1, State: api.JobCompleted, Repo: "org/private-repo", QueuedAt: oldTime, FinishedAt: oldTime}); err != nil {
		t.Fatal(err)
	}
	preJoin, err := orig.JoinToken(t.Context(), "test", api.CreateJoinRequest{Uses: 1, TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	adminSecret := id.Secret()
	if err := orig.db.PutToken(t.Context(), &store.Token{Token: api.Token{ID: id.New("tok"), Name: "adm", Role: api.RoleAdmin}, Hash: secrets.Hash(adminSecret)}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, inst := range []*store.Instance{
		{ID: "ins-pre", Purpose: api.PurposeGitHub, AgentID: knownID, State: api.InstanceRunning, CreatedAt: now},
		{ID: "ins-ending", Purpose: api.PurposeGitHub, AgentID: knownID, State: api.InstanceEnding, CreatedAt: now},
		{ID: "ins-missing", Purpose: api.PurposeGitLab, AgentID: knownID, State: api.InstanceReady, CreatedAt: now},
		{ID: "ins-other-agent", Purpose: api.PurposeGitHub, AgentID: knownID, State: api.InstanceRunning, CreatedAt: now},
	} {
		if err := orig.db.PutInstance(t.Context(), inst); err != nil {
			t.Fatal(err)
		}
	}

	origCA, origFP := orig.ca.PEM(), orig.ca.Fingerprint()
	backup := filepath.Join(shortTempDir(t), store.File)
	if err := store.Copy(t.Context(), orig.cfg.DataDir, backup); err != nil {
		t.Fatal(err)
	}

	staleClient := agentDirClient(t, knownDir, orig.base)
	newerCertClient := renewAgentClient(t, knownLink, orig.base)
	newerDir, newerLink := join("newer-host")
	newerID := newerLink.AgentID()

	recDir := shortTempDir(t)
	copyFile(t, backup, filepath.Join(recDir, store.File))
	copyFile(t, orig.cfg.MasterKey.File, filepath.Join(recDir, "master.key"))
	var logs syncBuffer
	_, recBase, cancel, done := startRecoveryServer(t, config.Server{DataDir: recDir, MasterKey: config.KeySource{File: filepath.Join(recDir, "master.key")}}, &logs)
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("recovery server: %v", err)
		}
	})

	newerCertClient.Base, staleClient.Base, replacedOldClient.Base = recBase, recBase, recBase
	newerClient := agentDirClient(t, newerDir, recBase)
	jsonHdr := map[string]string{"Content-Type": "application/json"}

	knownBody, _ := json.Marshal(api.SyncRequest{
		Session: "s1", Seq: 1,
		Facts: api.Facts{Hostname: "known-host", Platform: api.Platform{OS: api.Linux, Arch: api.X64}},
		Instances: []api.InstanceStatus{
			{ID: "ins-pre", Phase: api.PhaseRunning, Job: &api.JobReport{Repository: "org/secret-repo"}},
			{ID: "ins-post", Phase: api.PhaseRunning, Job: &api.JobReport{Repository: "org/post-secret-repo"}},
			{ID: "ins-ending", Phase: api.PhaseExited},
		},
	})
	assertStatus(t, newerCertClient.HTTP, http.MethodPost, recBase+"/agent/v1/sync", string(knownBody), jsonHdr, http.StatusServiceUnavailable, api.CodeUnavailable)
	// Repeat sync must not spam duplicate logs.
	afterFirst := strings.Count(logs.String(), "recovery observed known agent drift")
	assertStatus(t, newerCertClient.HTTP, http.MethodPost, recBase+"/agent/v1/sync", string(knownBody), jsonHdr, http.StatusServiceUnavailable, api.CodeUnavailable)
	if got := strings.Count(logs.String(), "recovery observed known agent drift"); got != afterFirst {
		t.Errorf("steady-state sync spammed logs: %d -> %d", afterFirst, got)
	}
	// Stale cert after newer cert synced gets 503 without overwriting inventory.
	assertStatus(t, staleClient.HTTP, http.MethodPost, recBase+"/agent/v1/sync", `{"facts":{"hostname":"stale-overwrite"},"instances":[]}`, jsonHdr, http.StatusServiceUnavailable, api.CodeUnavailable)

	// Unknown post-snapshot agent gets 503 unavailable (never removed) on every agent endpoint.
	newerBody, _ := json.Marshal(api.SyncRequest{
		Session: "s2", Seq: 1,
		Facts:     api.Facts{Hostname: "newer-host", Platform: api.Platform{OS: api.Linux, Arch: api.X64}},
		Instances: []api.InstanceStatus{{ID: "ins-newer-vm", Phase: api.PhaseRunning}, {ID: "ins-other-agent", Phase: api.PhaseRunning}},
	})
	for _, ep := range []struct{ method, path, body string }{
		{http.MethodPost, "/agent/v1/sync", string(newerBody)},
		{http.MethodGet, "/agent/v1/whoami", ""},
		{http.MethodPost, "/agent/v1/renew", `{"csr":"ignored"}`},
		{http.MethodPost, "/agent/v1/cache/lookup", `{}`},
		{http.MethodPost, "/agent/v1/images/built", `{}`},
		{http.MethodGet, "/agent/v1/tunnels/t1", ""},
	} {
		assertStatus(t, newerClient.HTTP, ep.method, recBase+ep.path, ep.body, jsonHdr, http.StatusServiceUnavailable, api.CodeUnavailable)
	}

	// Unauthenticated, foreign CA, and replaced cert get 401 unauthorized.
	noCertTr := &http.Transport{TLSClientConfig: pki.PinnedTLS(origFP)}
	t.Cleanup(noCertTr.CloseIdleConnections)
	noCert := &http.Client{Transport: noCertTr, Timeout: 10 * time.Second}
	assertStatus(t, noCert, http.MethodPost, recBase+"/agent/v1/sync", "{}", jsonHdr, http.StatusUnauthorized, api.CodeUnauthorized)
	assertStatus(t, foreignAgentClient(t, origCA, recBase).HTTP, http.MethodPost, recBase+"/agent/v1/sync", "{}", jsonHdr, http.StatusUnauthorized, api.CodeUnauthorized)
	assertStatus(t, replacedOldClient.HTTP, http.MethodPost, recBase+"/agent/v1/sync", "{}", jsonHdr, http.StatusUnauthorized, api.CodeUnauthorized)

	// Enrollment, /healthz, and admin routes return 503.
	parsedJoin, _ := pki.ParseJoin(preJoin.Join.Reveal())
	_, csr, _ := pki.NewKey()
	enrollBody, _ := json.Marshal(api.EnrollRequest{Token: api.Secret(parsedJoin.ID + "." + parsedJoin.Secret), CSR: csr, Name: "blocked"})
	assertStatus(t, noCert, http.MethodPost, recBase+"/agent/v1/enroll", string(enrollBody), jsonHdr, http.StatusServiceUnavailable, api.CodeUnavailable)
	assertStatus(t, noCert, http.MethodGet, recBase+"/healthz", "", nil, http.StatusServiceUnavailable, api.CodeUnavailable)
	assertStatus(t, noCert, http.MethodGet, recBase+"/api/v1/overview", "", map[string]string{"Authorization": "Bearer " + adminSecret}, http.StatusServiceUnavailable, api.CodeUnavailable)

	// Verify bounded, non-secret reconciliation logs.
	out := logs.String()
	for _, want := range []string{
		"recovery mode active",
		"ca_fingerprint=" + origFP,
		"exit_instructions=",
		"recovery observed known agent with certificate newer than restored snapshot",
		"recovery observed known agent drift",
		"ins-post",
		"ins-ending",
		"ins-missing",
		"recovery observed unknown agent without granting access",
		newerID,
		"ins-newer-vm",
		"ins-other-agent(db_agent=" + knownID + ")",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q:\n%s", want, out)
		}
	}
	for _, secret := range []string{adminSecret, preJoin.Join.Reveal(), parsedJoin.Secret, "secret-repo", "post-secret-repo", "stale-overwrite", "PRIVATE KEY", "BEGIN CERTIFICATE"} {
		if strings.Contains(out, secret) {
			t.Errorf("log leaked %q", secret)
		}
	}

	// Verify restored DB was untouched.
	checkDB, err := store.Open(t.Context(), "", filepath.Join(recDir, store.File))
	if err != nil {
		t.Fatal(err)
	}
	defer checkDB.Close()
	if _, err := checkDB.Agent(t.Context(), newerID); err == nil {
		t.Error("unknown agent was written to DB")
	}
	if _, err := checkDB.Job(t.Context(), "job-old"); err != nil {
		t.Errorf("old completed job was pruned: %v", err)
	}
	if _, err := checkDB.UseJoinToken(t.Context(), parsedJoin.ID, func(*store.JoinToken) error { return nil }); err != nil {
		t.Errorf("join token was consumed: %v", err)
	}
}

func TestRecoveryKeepsRealAgentVMsAlive(t *testing.T) {
	orig := startServer(t)
	guest, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	facts := api.Facts{Hostname: "host", Platform: api.HostPlatform()}
	join := func(name string) string {
		t.Helper()
		tok, err := orig.JoinToken(t.Context(), "test", api.CreateJoinRequest{})
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := agent.Join(t.Context(), dir, tok.Join.Reveal(), name, facts); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	knownDir := join("live-known")
	backup := filepath.Join(shortTempDir(t), store.File)
	if err := store.Copy(t.Context(), orig.cfg.DataDir, backup); err != nil {
		t.Fatal(err)
	}
	newerDir := join("live-newer")

	recDir := shortTempDir(t)
	copyFile(t, backup, filepath.Join(recDir, store.File))
	copyFile(t, orig.cfg.MasterKey.File, filepath.Join(recDir, "master.key"))
	var logs syncBuffer
	_, recBase, cancel, done := startRecoveryServer(t, config.Server{DataDir: recDir, MasterKey: config.KeySource{File: filepath.Join(recDir, "master.key")}}, &logs)
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("recovery server: %v", err)
		}
	})

	startLive := func(dir, vmID string) (*agent.Agent, *vmtest.Backend) {
		t.Helper()
		p := filepath.Join(dir, "identity.json")
		raw, _ := os.ReadFile(p)
		var ident map[string]any
		_ = json.Unmarshal(raw, &ident)
		ident["servers"] = []string{recBase}
		updated, _ := json.Marshal(ident)
		_ = os.WriteFile(p, updated, 0o600)
		l, err := agent.OpenLink(dir)
		if err != nil {
			t.Fatal(err)
		}
		vmDir, b := t.TempDir(), &vmtest.Backend{Dir: t.TempDir(), Guest: guest}
		if err := b.Start(t.Context(), vm.Spec{ID: vmID, Resources: api.Resources{CPU: 1, MemoryMiB: 512, DiskGiB: 10}}); err != nil {
			t.Fatal(err)
		}
		rec, _ := json.Marshal(map[string]any{
			"spec":       api.InstanceSpec{ID: vmID, Purpose: api.PurposeGitHub, Platform: api.HostPlatform(), BootSeconds: 300},
			"token_hash": secrets.Hash("tok-" + vmID),
			"status":     api.InstanceStatus{ID: vmID, Phase: api.PhaseRunning},
			"created_at": time.Now(),
		})
		_ = os.WriteFile(filepath.Join(vmDir, vmID+".json"), rec, 0o600)
		a, err := agent.New(t.Context(), agent.Options{
			Link: l, VMDir: vmDir, Backend: b,
			Facts:       func(context.Context) (api.Facts, error) { return facts, nil },
			State:       func() api.AgentState { return api.AgentState{Accepting: true} },
			GuestBinary: func(api.Platform) (string, error) { return guest, nil },
			Log:         slog.New(slog.DiscardHandler),
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(context.Background())
		stopped := make(chan error, 1)
		go func() { stopped <- a.Run(ctx) }()
		t.Cleanup(func() {
			stop()
			<-stopped
			if vms, err := b.List(context.Background()); err == nil {
				for _, v := range vms {
					_ = b.Destroy(context.Background(), v.ID)
				}
			}
		})
		return a, b
	}

	knownAgent, knownBackend := startLive(knownDir, "ins-post-snapshot")
	newerAgent, newerBackend := startLive(newerDir, "ins-newer-agent-vm")
	eventually(t, "both agents logged", func() bool {
		out := logs.String()
		return strings.Contains(out, "ins-post-snapshot") && strings.Contains(out, "ins-newer-agent-vm")
	})
	time.Sleep(1500 * time.Millisecond) // allow follow-up 503 retries
	if knownAgent.VMs() != 1 || knownBackend.Count() != 1 {
		t.Fatalf("known agent lost post-snapshot VM: agent=%d backend=%d", knownAgent.VMs(), knownBackend.Count())
	}
	if newerAgent.VMs() != 1 || newerBackend.Count() != 1 {
		t.Fatalf("newer agent abandoned its VM: agent=%d backend=%d", newerAgent.VMs(), newerBackend.Count())
	}
}

func TestRecoveryDetectsWorkAcceptedAfterSnapshot(t *testing.T) {
	ctx := t.Context()
	db := storetest.Open(t)
	if err := db.PutAgent(ctx, &store.Agent{ID: "machine", Name: "worker"}); err != nil {
		t.Fatal(err)
	}
	for _, vm := range []*store.Instance{
		{ID: "idle", AgentID: "machine", Purpose: api.PurposeWarm, State: api.InstanceReady},
		{ID: "runner", AgentID: "machine", Purpose: api.PurposeGitHub, State: api.InstanceAssigned},
		{ID: "existing", AgentID: "machine", Purpose: api.PurposeGitHub, State: api.InstanceRunning},
	} {
		if err := db.PutInstance(ctx, vm); err != nil {
			t.Fatal(err)
		}
	}
	var logs bytes.Buffer
	rec, err := newRecoveryState(ctx, db, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	in := api.SyncRequest{Instances: []api.InstanceStatus{
		{ID: "idle", Phase: api.PhaseReady},
		{ID: "runner", Phase: api.PhaseRunning},
		{ID: "existing", Phase: api.PhaseRunning, Job: &api.JobReport{}},
	}}
	observe := func() { rec.observeSync("machine", rec.known["machine"], "current", "1", in) }
	observe()
	if !strings.Contains(logs.String(), "advanced_vms=0") {
		t.Fatal(logs.String())
	}
	logs.Reset()
	in.Instances[0].Phase = api.PhaseRunning
	in.Instances[1].Job = &api.JobReport{Repository: "private/repository"}
	observe()
	observe()
	out := logs.String()
	if strings.Count(out, "recovery observed known agent drift") != 1 || !strings.Contains(out, "advanced_vms=2") ||
		!strings.Contains(out, "[idle runner]") || strings.Contains(out, "private/repository") {
		t.Fatal(out)
	}
}

func TestRecoveryBoundsAndSanitization(t *testing.T) {
	var logs syncBuffer
	rs := &recoveryState{
		database: "sqlite", log: slog.New(slog.NewTextHandler(&logs, nil)),
		known:     map[string]*recoveryKnown{"agt-k": {id: "agt-k", name: "k", certSerial: "1", expected: map[string]recoveryVM{}, ending: map[string]struct{}{}}},
		dbVMOwner: map[string]string{},
		observed:  map[string]*recoveryObserved{},
		unknown:   map[string]*recoveryObserved{},
	}
	var statuses []api.InstanceStatus
	for i := range recoveryMaxLoggedVMs + 10 {
		id := fmt.Sprintf("ins-%03d", i)
		statuses = append(statuses, api.InstanceStatus{ID: id, Phase: api.PhaseRunning})
	}
	statuses = append(statuses, api.InstanceStatus{ID: "ins-bad\x1b[31m\u202e", Phase: api.PhaseRunning})
	rs.observeSync("agt-k", rs.known["agt-k"], "current", "1", api.SyncRequest{
		Facts:     api.Facts{Hostname: "host\x00\x1b[2J\u202e" + strings.Repeat("a", 200)},
		Instances: statuses,
	})
	for i := range recoveryMaxUnknownAgents + 5 {
		id := fmt.Sprintf("agt-unk-%04d", i)
		rs.observeSync(id, nil, "unknown_agent", "1", api.SyncRequest{Facts: api.Facts{Hostname: id}})
	}
	out := logs.String()
	if !strings.Contains(out, "vms_truncated=true") || !strings.Contains(out, "untracked_vms=75") {
		t.Errorf("expected bounded truncation metadata in log:\n%s", out)
	}
	if strings.Contains(out, "\x1b") || strings.Contains(out, "\u202e") || strings.Contains(out, "\x00") {
		t.Error("log contained unsanitized control/bidi characters")
	}
	if got := strings.Count(out, "recovery unknown agent tracking limit reached"); got != 1 {
		t.Errorf("expected tracking limit warning once, got %d", got)
	}
	if len(rs.unknown) != recoveryMaxUnknownAgents {
		t.Errorf("unknown map grew to %d, want %d", len(rs.unknown), recoveryMaxUnknownAgents)
	}
}

func TestRecoveryPostgresLeadership(t *testing.T) {
	pgURL := storetest.PostgresURL(t)
	dir1, dir2 := shortTempDir(t), shortTempDir(t)
	keyPath := filepath.Join(dir1, "master.key")
	box, err := secrets.Open(t.Context(), config.KeySource{File: keyPath}, true)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), pgURL, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pki.Open(t.Context(), db, box); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(t.Context(), pgURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(t.Context())
	if _, err := conn.Exec(t.Context(), "INSERT INTO kv (id, value) VALUES ('lead.token', 'old-token') ON CONFLICT (id) DO UPDATE SET value = EXCLUDED.value"); err != nil {
		t.Fatal(err)
	}
	db.Close()

	_, _, cancel1, done1 := startRecoveryServer(t, config.Server{DataDir: dir1, Database: pgURL, MasterKey: config.KeySource{File: keyPath}}, nil)
	var tok1 []byte
	if err := conn.QueryRow(t.Context(), "SELECT value FROM kv WHERE id = 'lead.token'").Scan(&tok1); err != nil || string(tok1) == "old-token" {
		cancel1()
		t.Fatalf("expected fresh lead.token, got %q (%v)", tok1, err)
	}

	cfg2 := config.Server{DataDir: dir2, Database: pgURL, Listen: "127.0.0.1:0", UI: config.UI{Listen: "off"}, MasterKey: config.KeySource{File: keyPath}}
	if err := cfg2.Finish(); err != nil {
		cancel1()
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	s2, err := NewRecovery(ctx2, cfg2, slog.New(slog.DiscardHandler))
	if err != nil {
		cancel1()
		cancel2()
		t.Fatal(err)
	}
	done2 := make(chan error, 1)
	go func() { done2 <- s2.Run(ctx2) }()
	defer func() {
		cancel1()
		cancel2()
		if err := <-done2; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("second recovery server: %v", err)
		}
	}()
	c2 := client.Local(filepath.Join(dir2, client.SocketName))
	eventually(t, "second recovery stands by", func() bool {
		err := c2.Do(t.Context(), http.MethodGet, "whoami", nil, nil)
		return errors.Is(err, client.ErrStandby)
	})
	cancel1()
	if err := <-done1; err != nil {
		t.Fatalf("first recovery server: %v", err)
	}
	select {
	case <-s2.ready:
	case <-time.After(20 * time.Second):
		t.Fatal("second recovery did not take over")
	}
	var tok2 []byte
	if err := conn.QueryRow(t.Context(), "SELECT value FROM kv WHERE id = 'lead.token'").Scan(&tok2); err != nil || string(tok2) == string(tok1) {
		t.Fatalf("expected second fresh lead.token, got %q (%v)", tok2, err)
	}
}

func TestNormalModeUnaffected(t *testing.T) {
	s := startServer(t)
	known := s.machine("known", api.Facts{})
	if _, err := s.fleet.Launch(t.Context(), fleet.Launch{Purpose: api.PurposeGitLab, Size: "runherd-linux", Group: "g"}); err != nil {
		t.Fatal(err)
	}
	var syncResp api.SyncResponse
	if _, err := known.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{
		Session: "n1", Seq: 1,
		Facts:     api.Facts{Platform: api.Platform{OS: api.Linux, Arch: api.X64}, Backends: []api.BackendFacts{{Name: "test", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}}},
		State:     api.AgentState{Accepting: true, Room: api.Resources{CPU: 8, MemoryMiB: 32 << 10, DiskGiB: 500}, CPURatio: 1, Images: []api.ImageState{{Name: "linux-x64", Phase: "ready"}}},
		Instances: []api.InstanceStatus{{ID: "ins-untracked", Phase: api.PhaseRunning}},
	}, &syncResp); err != nil {
		t.Fatalf("normal sync: %v", err)
	}
	for _, spec := range syncResp.Instances {
		if spec.ID == "ins-untracked" {
			t.Fatalf("normal sync returned untracked VM: %+v", syncResp.Instances)
		}
	}
	removed := s.machine("removed", api.Facts{})
	if err := s.fleet.RemoveAgent(t.Context(), removed.AgentID()); err != nil {
		t.Fatal(err)
	}
	if _, err := removed.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "r1", Seq: 1}, nil); !httpjson.IsCode(err, api.CodeRemoved) {
		t.Fatalf("expected CodeRemoved in normal mode, got %v", err)
	}
}
