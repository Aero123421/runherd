package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/agent"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/store"
)

type revocationLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *revocationLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *revocationLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func copyFileBytes(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func enrollDir(t *testing.T, s *testServer, name string) (dir string, agentID string) {
	t.Helper()
	join, err := s.JoinToken(t.Context(), "test", api.CreateJoinRequest{})
	if err != nil {
		t.Fatal(err)
	}
	dir = t.TempDir()
	if err := agent.Join(t.Context(), dir, join.Join.Reveal(), name, api.Facts{}); err != nil {
		t.Fatal(err)
	}
	l, err := agent.OpenLink(dir)
	if err != nil {
		t.Fatal(err)
	}
	return dir, l.AgentID()
}

func clientFromDir(t *testing.T, dir, base string) *httpjson.Client {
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

func startServerWithLog(t *testing.T, dataDir string, logOut io.Writer, edit ...func(*config.Server)) *testServer {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Server{DataDir: dataDir, Listen: l.Addr().String(), UI: config.UI{Listen: "off"}}
	for _, e := range edit {
		e(&cfg)
	}
	if err := cfg.Finish(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s, err := New(ctx, cfg, slog.New(slog.NewTextHandler(logOut, nil)))
	if err != nil {
		t.Fatal(err)
	}
	s.listener = l
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("server: %v", err)
		}
	})
	select {
	case addr := <-s.Addr:
		return &testServer{Server: s, t: t, base: "https://" + addr}
	case err := <-done:
		done <- err
		t.Fatalf("the server ended: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("the server did not start")
	}
	return nil
}

func auditEvents(t *testing.T, db *store.Store) []*api.AuditEvent {
	t.Helper()
	events, err := db.Audit(t.Context(), 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func TestRevokedAgentsConfigValidation(t *testing.T) {
	validID := id.New("agt")
	path := filepath.Join(t.TempDir(), "server.yaml")
	if err := os.WriteFile(path, []byte("revoked_agents:\n  - "+validID+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadServer(path)
	if err != nil {
		t.Fatalf("valid revoked_agents rejected: %v", err)
	}
	if !slices.Equal(cfg.RevokedAgents, []string{validID}) {
		t.Fatalf("RevokedAgents = %v, want [%s]", cfg.RevokedAgents, validID)
	}

	invalid := []string{
		"",
		"mac-mini",
		"agt-*",
		"agt-????????????????",
		"agt-0123456789abcde",      // 15 chars
		"agt-0123456789abcdef0",    // 17 chars
		"agt-0123456789abcdi0",     // excluded Crockford char 'i'
		"agt-0123456789abcdl0",     // excluded Crockford char 'l'
		"agt-0123456789abcdo0",     // excluded Crockford char 'o'
		"agt-0123456789abcdu0",     // excluded Crockford char 'u'
		strings.ToUpper(validID),   // uppercase
		"tok-" + validID[4:],       // wrong prefix
		" " + validID + " ",        // whitespace
		"agt-0123456789abcdef\x00", // control character
	}
	for _, bad := range invalid {
		c := config.Server{RevokedAgents: []string{bad}}
		if err := c.Finish(); err == nil {
			t.Errorf("Finish accepted invalid revoked_agents entry %q", bad)
		} else if !strings.Contains(err.Error(), "revoked_agents[0]") {
			t.Errorf("unexpected error for %q: %v", bad, err)
		}
	}
}

func TestRevokedAgentsSnapshotRecovery(t *testing.T) {
	origDir := t.TempDir()
	orig := startServerWithLog(t, origDir, io.Discard)

	revokedDir, revokedID := enrollDir(t, orig, "revoked-host")
	keptDir, keptID := enrollDir(t, orig, "kept-host")
	absentID := id.New("agt")

	if err := orig.db.PutInstance(t.Context(), &store.Instance{
		ID: "ins-revoked-1", Purpose: api.PurposeGitHub, AgentID: revokedID,
		State: api.InstanceRunning, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	backup := filepath.Join(t.TempDir(), store.File)
	if err := store.Copy(t.Context(), orig.cfg.DataDir, backup); err != nil {
		t.Fatal(err)
	}

	// Simulate removal happening after the snapshot was taken.
	admin := orig.person(api.RoleAdmin)
	if _, err := admin.Do(t.Context(), http.MethodDelete, "/api/v1/machines/"+revokedID, nil, nil); err != nil {
		t.Fatal(err)
	}

	// Restore the pre-removal snapshot and restart with revoked_agents configured.
	restoredDir := t.TempDir()
	copyFileBytes(t, backup, filepath.Join(restoredDir, store.File))
	copyFileBytes(t, orig.cfg.MasterKey.File, filepath.Join(restoredDir, "master.key"))

	revokedList := []string{revokedID, revokedID, absentID}
	var logs revocationLogBuffer
	ctx, cancel := context.WithCancel(context.Background())
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Server{
		DataDir: restoredDir, Listen: l.Addr().String(), UI: config.UI{Listen: "off"},
		RevokedAgents: revokedList,
	}
	if err := cfg.Finish(); err != nil {
		t.Fatal(err)
	}
	restored, err := New(ctx, cfg, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	restored.listener = l
	done := make(chan error, 1)
	go func() { done <- restored.Run(ctx) }()

	var restoredBase string
	select {
	case addr := <-restored.Addr:
		restoredBase = "https://" + addr
	case err := <-done:
		t.Fatalf("restored server failed: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("restored server did not start")
	}

	// Verify the revoked agent is already removed and the unrelated agent is retained.
	if restored.fleet.Agent(revokedID) != nil {
		t.Fatalf("revoked agent %s is still present after startup", revokedID)
	}
	if restored.fleet.Agent(keptID) == nil {
		t.Fatalf("unrelated agent %s was unexpectedly removed", keptID)
	}

	revokedClient := clientFromDir(t, revokedDir, restoredBase)
	if _, err := revokedClient.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, nil); !httpjson.IsCode(err, api.CodeRemoved) {
		t.Errorf("revoked agent got %v, want code %s", err, api.CodeRemoved)
	}
	keptClient := clientFromDir(t, keptDir, restoredBase)
	var who api.WhoAmI
	if _, err := keptClient.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, &who); err != nil || who.Name != "kept-host" {
		t.Errorf("kept agent whoami = %+v, %v", who, err)
	}
	if _, err := keptClient.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "s1", Seq: 1}, nil); err != nil {
		t.Errorf("kept agent sync failed: %v", err)
	}

	var configRemovals []*api.AuditEvent
	for _, ev := range auditEvents(t, restored.db) {
		if ev.Action == "machine.remove" && ev.Actor == "config:revoked_agents" {
			configRemovals = append(configRemovals, ev)
		}
	}
	if len(configRemovals) != 1 {
		t.Fatalf("got %d config:revoked_agents machine.remove events, want 1", len(configRemovals))
	}
	ev := configRemovals[0]
	if ev.Object != "revoked-host" || ev.Detail["id"] != revokedID || ev.Detail["source"] != "revoked_agents" || ev.Detail["vms"] != float64(1) {
		t.Errorf("unexpected audit event: %+v", ev)
	}

	// Shut down and restart with the same revoked_agents list: must be idempotent.
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("restored server stop: %v", err)
	}

	restarted := startServerWithLog(t, restoredDir, io.Discard, func(c *config.Server) {
		c.RevokedAgents = revokedList
	})
	if restarted.fleet.Agent(revokedID) != nil {
		t.Fatalf("revoked agent %s reappeared after restart", revokedID)
	}
	if restarted.fleet.Agent(keptID) == nil {
		t.Fatalf("unrelated agent %s disappeared after restart", keptID)
	}
	var afterRestart int
	for _, ev := range auditEvents(t, restarted.db) {
		if ev.Action == "machine.remove" && ev.Actor == "config:revoked_agents" {
			afterRestart++
		}
	}
	if afterRestart != 1 {
		t.Errorf("expected idempotent restart with 1 audit record, got %d", afterRestart)
	}
}

func TestRevokedAgentsBypassedInRecoveryMode(t *testing.T) {
	origDir := t.TempDir()
	orig := startServerWithLog(t, origDir, io.Discard)
	revoked := orig.machine("revoked-host", api.Facts{})
	revokedID := revoked.AgentID()

	backup := filepath.Join(t.TempDir(), store.File)
	if err := store.Copy(t.Context(), orig.cfg.DataDir, backup); err != nil {
		t.Fatal(err)
	}

	recDir := t.TempDir()
	copyFileBytes(t, backup, filepath.Join(recDir, store.File))
	copyFileBytes(t, orig.cfg.MasterKey.File, filepath.Join(recDir, "master.key"))

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Server{
		DataDir: recDir, Listen: l.Addr().String(), UI: config.UI{Listen: "off"},
		RevokedAgents: []string{revokedID},
	}
	if err := cfg.Finish(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	rec, err := NewRecovery(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	rec.listener = l
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()
	select {
	case <-rec.Addr:
	case err := <-done:
		t.Fatalf("recovery server failed: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("recovery server did not start")
	}

	// Observer mode must NOT remove the agent or append a revocation audit record.
	if _, err := rec.db.Agent(t.Context(), revokedID); err != nil {
		t.Fatalf("recovery mode removed or failed to read agent %s: %v", revokedID, err)
	}
	for _, ev := range auditEvents(t, rec.db) {
		if ev.Action == "machine.remove" {
			t.Errorf("recovery mode wrote unexpected machine.remove audit event: %+v", ev)
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("recovery server stop: %v", err)
	}
}

func TestRevokedAgentsFailClosedOnError(t *testing.T) {
	t.Run("missing database row while still in memory", func(t *testing.T) {
		s := startServerWithLog(t, t.TempDir(), io.Discard)
		id := s.machine("removed-from-db", api.Facts{}).AgentID()
		s.cfg.RevokedAgents = []string{id}
		if err := s.db.DeleteAgent(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		if err := s.applyRevokedAgents(t.Context()); err == nil {
			t.Fatal("startup accepted a failed removal of a machine still in memory")
		}
		if s.fleet.Agent(id) != nil {
			t.Fatal("machine absent from the database still present in memory")
		}
	})

	t.Run("malformed entry prevents partial removal", func(t *testing.T) {
		s := startServerWithLog(t, t.TempDir(), io.Discard)
		m := s.machine("named-host", api.Facts{})
		mID := m.AgentID()

		// Bypass config.Finish() to verify applyRevokedAgents also fails closed.
		s.cfg.RevokedAgents = []string{mID, "named-host", "agt-*"}
		if err := s.applyRevokedAgents(t.Context()); err == nil {
			t.Fatal("expected error for malformed revoked_agents entry")
		}
		if s.fleet.Agent(mID) == nil {
			t.Fatal("agent was removed despite malformed entry later in revoked_agents")
		}
		for _, ev := range auditEvents(t, s.db) {
			if ev.Action == "machine.remove" {
				t.Errorf("unexpected audit event on failed validation: %+v", ev)
			}
		}
	})

	t.Run("audit failure prevents removal", func(t *testing.T) {
		s := startServerWithLog(t, t.TempDir(), io.Discard)
		m := s.machine("audit-fail-host", api.Facts{})
		mID := m.AgentID()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		s.cfg.RevokedAgents = []string{mID}
		if err := s.applyRevokedAgents(ctx); err == nil {
			t.Fatal("expected error when audit fails with canceled context")
		}
		if s.fleet.Agent(mID) == nil {
			t.Fatal("agent was removed even though audit failed")
		}
	})
}

func TestAgentCertNewerAuditAndWarning(t *testing.T) {
	var logs revocationLogBuffer
	s := startServerWithLog(t, t.TempDir(), &logs)
	first := s.machine("one", api.Facts{})
	other := s.machine("two", api.Facts{})
	agentID := first.AgentID()
	oldSerial := s.fleet.Agent(agentID).CertSerial

	// Normal renewal must NOT emit a warning or machine.cert_newer audit record.
	key, csr, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	var resp api.RenewResponse
	if _, err := first.Do(t.Context(), http.MethodPost, "/agent/v1/renew", api.RenewRequest{CSR: csr}, &resp); err != nil {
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
	renewed := &httpjson.Client{HTTP: &http.Client{Transport: tr}, Base: s.base}
	newSerial := s.fleet.Agent(agentID).CertSerial

	for range 2 {
		if _, err := renewed.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, nil); err != nil {
			t.Fatalf("normal renewed cert failed: %v", err)
		}
	}
	for _, ev := range auditEvents(t, s.db) {
		if ev.Action == "machine.cert_newer" {
			t.Fatalf("normal renewal produced false-positive audit event: %+v", ev)
		}
	}
	if strings.Contains(logs.String(), "newer than the database record") {
		t.Fatalf("normal renewal produced false-positive warning: %s", logs.String())
	}

	// Simulate restoring an older snapshot where the DB still has oldSerial.
	if _, err := s.fleet.UpdateAgent(t.Context(), agentID, func(a *store.Agent) error {
		a.CertSerial, a.PrevSerial = oldSerial, ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := renewed.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, nil); err != nil {
		t.Fatalf("retained agent with newer signed cert failed after snapshot restore: %v", err)
	}
	// Repeat call must not emit a duplicate audit event.
	if _, err := renewed.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, nil); err != nil {
		t.Fatalf("repeat whoami failed: %v", err)
	}
	// Old certificate must remain rejected.
	if _, err := first.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, nil); !httpjson.IsCode(err, api.CodeUnauthorized) {
		t.Errorf("old certificate still accepted: %v", err)
	}
	// Unrelated machine keeps working normally.
	if _, err := other.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, nil); err != nil {
		t.Errorf("unrelated machine failed: %v", err)
	}

	var newerEvents []*api.AuditEvent
	for _, ev := range auditEvents(t, s.db) {
		if ev.Action == "machine.cert_newer" {
			newerEvents = append(newerEvents, ev)
		}
	}
	if len(newerEvents) != 1 {
		t.Fatalf("got %d machine.cert_newer audit events, want 1", len(newerEvents))
	}
	ev := newerEvents[0]
	if ev.Actor != "machine:one" || ev.Object != "one" || ev.Detail["id"] != agentID || ev.Detail["db_serial"] != oldSerial || ev.Detail["cert_serial"] != newSerial {
		t.Errorf("unexpected machine.cert_newer audit event: %+v", ev)
	}
	if !strings.Contains(logs.String(), "agent certificate serial is newer than the database record") {
		t.Errorf("expected warning log for newer serial, got: %s", logs.String())
	}
}
