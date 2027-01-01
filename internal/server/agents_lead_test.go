package server

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func rawTunnelRequest(t *testing.T, s *Server, base string, pair tls.Certificate, tunnelID, upgrade string) *http.Response {
	t.Helper()
	conf, err := pki.ClientTLS(s.ca.PEM(), func() (*tls.Certificate, error) { return &pair, nil })
	if err != nil {
		t.Fatal(err)
	}
	conf.NextProtos = []string{"http/1.1"}
	addr := base[len("https://"):]
	conn, err := tls.Dial("tcp", addr, conf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	req, err := http.NewRequest(http.MethodGet, base+"/agent/v1/tunnels/"+tunnelID, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	if upgrade != "" {
		req.Header.Set("Upgrade", upgrade)
	}
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestTunnelUpgradePreservesLeadErrors(t *testing.T) {
	s := new(Server)
	for _, cause := range []error{store.ErrNotLeader, store.ErrCommitUncertain} {
		err := errors.Join(errors.New("fleet stopped"), cause)
		if got := s.tunnelError(t.Context(), err, "no longer pending"); got != err {
			t.Errorf("upgrade changed %v to %v", err, got)
		}
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(api.ErrNotLeader)
	if got := s.tunnelError(ctx, store.ErrNotFound, "no longer pending"); !errors.Is(got, store.ErrNotLeader) {
		t.Errorf("upgrade on deposed leader: got %v", got)
	}
}

func TestTunnelRejectsInvalidOrAlreadyReservedBeforeUpgrade(t *testing.T) {
	s := startServer(t)
	facts := api.Facts{
		Hostname: "one", Platform: api.HostPlatform(),
		Backends: []api.BackendFacts{{Name: "test", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}},
	}
	state := api.AgentState{
		Accepting: true,
		Room:      api.Resources{CPU: 8, MemoryMiB: 32 << 10, DiskGiB: 500},
		CPURatio:  1,
		Images:    []api.ImageState{{Name: s.cfg.Sizes["runherd-linux"].Image, Phase: "ready"}},
	}
	m := s.machine("one", facts)
	if _, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "a", Seq: 1, Facts: facts, State: state}, &api.SyncResponse{}); err != nil {
		t.Fatal(err)
	}

	// Mint a second client cert with the current serial for direct raw HTTP/1.1 requests.
	key, csr, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	a := s.fleet.Agent(m.AgentID())
	certPEM, newSerial, err := s.ca.RenewAgent(csr, a.ID, a.CertSerial)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.fleet.UpdateAgent(t.Context(), a.ID, func(ag *store.Agent) error {
		ag.PrevSerial, ag.CertSerial = ag.CertSerial, newSerial
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(certPEM), []byte(key))
	if err != nil {
		t.Fatal(err)
	}

	// Unknown tunnel ID must return 404, not 101 Switching Protocols.
	resp := rawTunnelRequest(t, s.Server, s.base, pair, "tun-missing", api.TunnelProtocol)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown tunnel status = %d, want 404", resp.StatusCode)
	}

	// Real pending tunnel: wrong Upgrade header returns 400 and does NOT consume it.
	vm, err := s.fleet.Launch(t.Context(), fleet.Launch{Purpose: api.PurposeGitLab, Size: "runherd-linux", Group: "g"})
	if err != nil {
		t.Fatal(err)
	}
	dialCtx, cancelDial := context.WithCancel(t.Context())
	defer cancelDial()
	dialCh := make(chan io.ReadWriteCloser, 1)
	go func() {
		if c, err := s.fleet.Dial(dialCtx, vm.ID, 22); err == nil {
			dialCh <- c
		}
	}()
	var tid string
	seq := uint64(2)
	eventually(t, "tunnel offer created", func() bool {
		seq++
		sr, err := s.fleet.Sync(t.Context(), a.ID, api.SyncRequest{Session: "a", Seq: seq, Facts: facts, State: state})
		if err != nil {
			return false
		}
		if len(sr.Tunnels) == 1 {
			tid = sr.Tunnels[0].ID
			return true
		}
		return false
	})

	badUpgrade := rawTunnelRequest(t, s.Server, s.base, pair, tid, "websocket")
	if badUpgrade.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad upgrade status = %d, want 400", badUpgrade.StatusCode)
	}

	// Pre-reserve the tunnel and confirm a second request gets 409, not 101.
	res, err := s.fleet.ReserveTunnel(a.ID, tid)
	if err != nil {
		t.Fatalf("ReserveTunnel failed: %v", err)
	}
	conflict := rawTunnelRequest(t, s.Server, s.base, pair, tid, api.TunnelProtocol)
	if conflict.StatusCode != http.StatusConflict {
		t.Fatalf("reserved tunnel status = %d, want 409", conflict.StatusCode)
	}
	res.Release()

	// After release, the real upgrade succeeds with 101 Switching Protocols.
	okResp := rawTunnelRequest(t, s.Server, s.base, pair, tid, api.TunnelProtocol)
	if okResp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("valid tunnel status = %d, want 101", okResp.StatusCode)
	}
	select {
	case c := <-dialCh:
		_ = c.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Dial to receive upgraded conn")
	}
}

func TestTunnelRejectsDeposedPGLeaderBeforeUpgrade(t *testing.T) {
	dsn := storetest.PostgresURL(t)
	// CheckLead relinquishes leadership when the token changes. Keep the
	// real TLS handlers alive long enough to observe their HTTP response.
	s := pgAgentHandlers(t, dsn)
	s.cfg.URLs = []string{s.base}
	m := s.machine("one", api.Facts{})
	a := s.fleet.Agent(m.AgentID())
	key, csr, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	certPEM, newSerial, err := s.ca.RenewAgent(csr, a.ID, a.CertSerial)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.fleet.UpdateAgent(t.Context(), a.ID, func(ag *store.Agent) error {
		ag.PrevSerial, ag.CertSerial = ag.CertSerial, newSerial
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(certPEM), []byte(key))
	if err != nil {
		t.Fatal(err)
	}

	request := func() *http.Response {
		return rawTunnelRequest(t, s.Server, s.base, pair, "tun-from-new-leader", api.TunnelProtocol)
	}
	if resp := request(); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("active leader with unknown tunnel: got %d, want 404", resp.StatusCode)
	}
	ctrl := pgConnect(t, dsn)
	replaceLeadToken(t, ctrl, "taken-over-tunnel")
	resp := request()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("deposed leader tunnel status = %d, want 503", resp.StatusCode)
	}
}

func TestSyncLeadLossOnCanceledContextNeverReturns410(t *testing.T) {
	t.Run("not_leader_cause_returns_ErrNotLeader", func(t *testing.T) {
		s := startServer(t)
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(api.ErrNotLeader)
		err := s.leadLoss(ctx, store.ErrNotFound)
		if !errors.Is(err, store.ErrNotLeader) {
			t.Fatalf("leadLoss = %v, want ErrNotLeader", err)
		}
	})

	t.Run("plain_cancel_returns_cancel_not_nil", func(t *testing.T) {
		s := startServer(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := s.leadLoss(ctx, store.ErrNotFound)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("leadLoss = %v, want context.Canceled", err)
		}
	})

	t.Run("pg_deposed_token_with_canceled_context_returns_ErrNotLeader", func(t *testing.T) {
		dsn := storetest.PostgresURL(t)
		keyFile := filepath.Join(t.TempDir(), "master.key")
		s, _ := startPGServer(t, dsn, keyFile, nil, nil, true)
		ctrl := pgConnect(t, dsn)
		replaceLeadToken(t, ctrl, "taken-over-leadloss")

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := s.leadLoss(ctx, store.ErrNotFound)
		if !errors.Is(err, store.ErrNotLeader) {
			t.Fatalf("leadLoss on deposed PG = %v, want ErrNotLeader", err)
		}
	})
}

func TestAgentConcurrentNewerCertAuditsOnce(t *testing.T) {
	s := startServer(t)
	m := s.machine("one", api.Facts{})
	a := s.fleet.Agent(m.AgentID())

	// Issue a newer certificate directly from the CA without recording it in the DB
	// (simulating a database restored from an earlier snapshot).
	key, csr, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	certPEM, newSerial, err := s.ca.RenewAgent(csr, a.ID, a.CertSerial)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(certPEM), []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	conf, err := pki.ClientTLS(s.ca.PEM(), func() (*tls.Certificate, error) { return &pair, nil })
	if err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{TLSClientConfig: conf}
	t.Cleanup(tr.CloseIdleConnections)
	client := &httpjson.Client{HTTP: &http.Client{Transport: tr}, Base: s.base}

	const n = 12
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range n {
		wg.Go(func() {
			<-start
			var out api.WhoAmI
			if _, err := client.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, &out); err != nil {
				t.Errorf("whoami failed: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()

	events, err := s.db.Audit(t.Context(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, ev := range events {
		if ev.Action == "machine.cert_newer" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("machine.cert_newer audit count = %d, want 1", count)
	}
	got := s.fleet.Agent(a.ID)
	if got.CertSerial != newSerial || got.PrevSerial != "" {
		t.Fatalf("agent cert state = (%q, %q), want (%q, \"\")", got.CertSerial, got.PrevSerial, newSerial)
	}
}
