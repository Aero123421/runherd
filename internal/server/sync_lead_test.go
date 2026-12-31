package server

import (
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func startPGServer(t *testing.T, dsn, keyFile string, l net.Listener, urls []string, expectErr bool) (*testServer, <-chan struct{}) {
	t.Helper()
	if l == nil {
		var err error
		if l, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			t.Fatal(err)
		}
	}
	cfg := config.Server{
		DataDir:   t.TempDir(),
		Listen:    l.Addr().String(),
		URLs:      urls,
		Database:  dsn,
		MasterKey: config.KeySource{File: keyFile},
		UI:        config.UI{Listen: "off"},
	}
	if err := cfg.Finish(); err != nil {
		t.Fatal(err)
	}
	var out io.Writer = io.Discard
	if testing.Verbose() {
		out = t.Output()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s, err := New(ctx, cfg, slog.New(slog.NewTextHandler(out, nil)))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	s.listener = l
	done := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		done <- s.Run(ctx)
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
		err := <-done
		if !expectErr && err != nil {
			t.Errorf("server: %v", err)
		}
	})
	select {
	case addr := <-s.Addr:
		return &testServer{Server: s, t: t, base: "https://" + addr}, stopped
	case <-stopped:
		err := <-done
		done <- err
		t.Fatalf("the server ended before ready: %v", err)
	case <-time.After(20 * time.Second):
		t.Fatal("the server did not start")
	}
	return nil, nil
}

func pgConnect(t *testing.T, dsn string) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func replaceLeadToken(t *testing.T, c *pgx.Conn, tok string) {
	t.Helper()
	if _, err := c.Exec(t.Context(), "UPDATE kv SET value = $1 WHERE id = 'lead.token'", []byte(tok)); err != nil {
		t.Fatal(err)
	}
}

func killLeadAdvisoryLock(t *testing.T, c *pgx.Conn) {
	t.Helper()
	const lockLead = int64(0x7268657200000001)
	var pid int32
	if err := c.QueryRow(t.Context(), `SELECT pid FROM pg_locks
		WHERE locktype = 'advisory' AND granted
		  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		  AND ((classid::bigint << 32) | (objid::bigint & 4294967295)) = $1`, lockLead).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exec(t.Context(), "SELECT pg_terminate_backend($1)", pid); err != nil {
		t.Fatal(err)
	}
}

func TestSyncRejectsDeposedPGLeaderBeforeWatchdog(t *testing.T) {
	// Each subtest replaces kv.lead.token directly while keeping the advisory lock
	// connection alive so the 3-second watchdog cannot have noticed takeover.
	t.Run("immediate_readonly", func(t *testing.T) {
		dsn := storetest.PostgresURL(t)
		keyFile := filepath.Join(t.TempDir(), "master.key")
		s, done := startPGServer(t, dsn, keyFile, nil, nil, true)
		m := s.machine("one", api.Facts{})
		var resp1 api.SyncResponse
		if _, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "a", Seq: 1}, &resp1); err != nil {
			t.Fatal(err)
		}
		ctrl := pgConnect(t, dsn)
		replaceLeadToken(t, ctrl, "taken-over-immediate")

		select {
		case <-done:
			t.Fatal("watchdog stopped server prematurely")
		default:
		}
		// Different revision and zero wait forces a pure read-only immediate reply.
		_, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "a", Seq: 2, Revision: "stale", WaitSeconds: 0}, &api.SyncResponse{})
		if !httpjson.IsCode(err, api.CodeNotLeader) {
			t.Fatalf("immediate sync after takeover = %v, want %s", err, api.CodeNotLeader)
		}
	})

	t.Run("long_poll_wake", func(t *testing.T) {
		dsn := storetest.PostgresURL(t)
		keyFile := filepath.Join(t.TempDir(), "master.key")
		s, done := startPGServer(t, dsn, keyFile, nil, nil, true)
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
		vm, err := s.fleet.Launch(t.Context(), fleet.Launch{Purpose: api.PurposeGitLab, Size: "runherd-linux", Group: "g"})
		if err != nil {
			t.Fatal(err)
		}
		var resp1 api.SyncResponse
		if _, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "a", Seq: 2, Facts: facts, State: state}, &resp1); err != nil {
			t.Fatal(err)
		}
		if len(resp1.Instances) != 1 || resp1.Instances[0].ID != vm.ID {
			t.Fatalf("expected vm %s in initial sync, got %+v", vm.ID, resp1.Instances)
		}
		ctrl := pgConnect(t, dsn)

		parkedFacts := facts
		parkedFacts.Hostname = "parked-wake"
		pollErr := make(chan error, 1)
		go func() {
			_, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{
				Session: "a", Seq: 3, Facts: parkedFacts, State: state,
				Instances: []api.InstanceStatus{{ID: vm.ID, Phase: api.PhaseBooting}},
				Revision:  resp1.Revision, WaitSeconds: 25,
			}, &api.SyncResponse{})
			pollErr <- err
		}()
		eventually(t, "long poll parked", func() bool {
			ms := s.fleet.Machines()
			return len(ms) == 1 && ms[0].Facts.Hostname == "parked-wake"
		})

		replaceLeadToken(t, ctrl, "taken-over-wake")
		select {
		case <-done:
			t.Fatal("watchdog stopped server prematurely")
		default:
		}
		// Dial mutates only in-memory tunnel offers and pokes the agent, waking
		// fleet.Sync with a changed revision and no database write.
		dialCtx, cancelDial := context.WithCancel(t.Context())
		defer cancelDial()
		dialDone := make(chan struct{})
		go func() {
			defer close(dialDone)
			if c, err := s.fleet.Dial(dialCtx, vm.ID, 22); err == nil {
				_ = c.Close()
			}
		}()
		defer func() { cancelDial(); <-dialDone }()

		select {
		case err := <-pollErr:
			if !httpjson.IsCode(err, api.CodeNotLeader) {
				t.Fatalf("long-poll wake after takeover = %v, want %s", err, api.CodeNotLeader)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for long-poll rejection")
		}
	})

	t.Run("long_poll_timeout", func(t *testing.T) {
		dsn := storetest.PostgresURL(t)
		keyFile := filepath.Join(t.TempDir(), "master.key")
		s, done := startPGServer(t, dsn, keyFile, nil, nil, true)
		m := s.machine("one", api.Facts{})
		var resp1 api.SyncResponse
		if _, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "a", Seq: 1}, &resp1); err != nil {
			t.Fatal(err)
		}
		ctrl := pgConnect(t, dsn)

		pollErr := make(chan error, 1)
		go func() {
			_, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{
				Session: "a", Seq: 2, Facts: api.Facts{Hostname: "parked-timeout"}, Revision: resp1.Revision, WaitSeconds: 1,
			}, &api.SyncResponse{})
			pollErr <- err
		}()
		eventually(t, "long poll timeout parked", func() bool {
			ms := s.fleet.Machines()
			return len(ms) == 1 && ms[0].Facts.Hostname == "parked-timeout"
		})

		replaceLeadToken(t, ctrl, "taken-over-timeout")
		select {
		case <-done:
			t.Fatal("watchdog stopped server prematurely")
		default:
		}

		select {
		case err := <-pollErr:
			if !httpjson.IsCode(err, api.CodeNotLeader) {
				t.Fatalf("long-poll timeout after takeover = %v, want %s", err, api.CodeNotLeader)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for long-poll timeout rejection")
		}
	})

	t.Run("long_poll_lost_cancel_returns_503", func(t *testing.T) {
		dsn := storetest.PostgresURL(t)
		keyFile := filepath.Join(t.TempDir(), "master.key")
		s, stopped := startPGServer(t, dsn, keyFile, nil, nil, true)
		m := s.machine("one", api.Facts{})
		var resp1 api.SyncResponse
		if _, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "a", Seq: 1}, &resp1); err != nil {
			t.Fatal(err)
		}
		ctrl := pgConnect(t, dsn)

		pollErr := make(chan error, 1)
		go func() {
			_, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{
				Session: "a", Seq: 2, Facts: api.Facts{Hostname: "parked-cancel"}, Revision: resp1.Revision, WaitSeconds: 25,
			}, &api.SyncResponse{})
			pollErr <- err
		}()
		eventually(t, "long poll cancel parked", func() bool {
			ms := s.fleet.Machines()
			return len(ms) == 1 && ms[0].Facts.Hostname == "parked-cancel"
		})

		// Replace token and trigger loseLead so Server.Run cancels BaseContext with api.ErrNotLeader.
		replaceLeadToken(t, ctrl, "taken-over-cancel")
		if err := s.db.CheckLead(t.Context()); err == nil {
			t.Fatal("expected CheckLead to detect takeover")
		}

		select {
		case err := <-pollErr:
			if !httpjson.IsCode(err, api.CodeNotLeader) {
				t.Fatalf("long-poll canceled by lost = %v, want %s", err, api.CodeNotLeader)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for canceled long-poll 503")
		}
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for deposed server to exit")
		}
	})

	t.Run("stale_seq_returns_not_leader_not_conflict", func(t *testing.T) {
		dsn := storetest.PostgresURL(t)
		keyFile := filepath.Join(t.TempDir(), "master.key")
		s, _ := startPGServer(t, dsn, keyFile, nil, nil, true)
		m := s.machine("one", api.Facts{})
		if _, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "dup", Seq: 5}, &api.SyncResponse{}); err != nil {
			t.Fatal(err)
		}
		ctrl := pgConnect(t, dsn)
		replaceLeadToken(t, ctrl, "taken-over-stale-seq")
		_, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "dup", Seq: 5}, &api.SyncResponse{})
		if !httpjson.IsCode(err, api.CodeNotLeader) {
			t.Fatalf("stale seq after takeover = %v, want %s", err, api.CodeNotLeader)
		}
	})
}

func TestSyncAgentFailoverToNewPGLeader(t *testing.T) {
	dsn := storetest.PostgresURL(t)
	keyFile := filepath.Join(t.TempDir(), "master.key")
	l1, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	urls := []string{"https://" + l1.Addr().String(), "https://" + l2.Addr().String()}

	s1, _ := startPGServer(t, dsn, keyFile, l1, urls, true)
	facts := api.Facts{
		Hostname: "one", Platform: api.HostPlatform(),
		Backends: []api.BackendFacts{{Name: "test", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}}},
	}
	m := s1.machine("one", facts)
	var resp1 api.SyncResponse
	if _, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{
		Session: "s", Seq: 1, Facts: facts,
		State: api.AgentState{Accepting: true, Room: api.Resources{CPU: 8, MemoryMiB: 32 << 10, DiskGiB: 500}, CPURatio: 1},
	}, &resp1); err != nil {
		t.Fatal(err)
	}

	ctrl := pgConnect(t, dsn)
	killLeadAdvisoryLock(t, ctrl)
	s2, _ := startPGServer(t, dsn, keyFile, l2, urls, false)

	// Record the agent online on s2 with a ready image and launch a VM that s1
	// does not have in memory.
	state := api.AgentState{
		Accepting: true,
		Room:      api.Resources{CPU: 8, MemoryMiB: 32 << 10, DiskGiB: 500},
		CPURatio:  1,
		Images:    []api.ImageState{{Name: s2.cfg.Sizes["runherd-linux"].Image, Phase: "ready"}},
	}
	if _, err := s2.fleet.Sync(t.Context(), m.AgentID(), api.SyncRequest{
		Session: "probe", Seq: 1, Facts: facts, State: state,
	}); err != nil {
		t.Fatal(err)
	}
	vm, err := s2.fleet.Launch(t.Context(), fleet.Launch{Purpose: api.PurposeGitLab, Size: "runherd-linux", Group: "g"})
	if err != nil {
		t.Fatal(err)
	}
	if vm.AgentID != m.AgentID() {
		t.Fatalf("vm agent = %q, want %q", vm.AgentID, m.AgentID())
	}

	// m still prefers s1, which must return 503 not_leader so m retries s2 and gets vm.
	var resp2 api.SyncResponse
	if _, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{
		Session: "s", Seq: 2, Facts: facts, Revision: resp1.Revision, WaitSeconds: 0, State: state,
	}, &resp2); err != nil {
		t.Fatalf("agent failover sync failed: %v", err)
	}
	if len(resp2.Instances) != 1 || resp2.Instances[0].ID != vm.ID {
		t.Fatalf("sync instances = %+v, want instance %s from new leader", resp2.Instances, vm.ID)
	}
}

func TestSyncUnknownAgentOnDeposedLeaderReturnsNotLeaderNotRemoved(t *testing.T) {
	dsn := storetest.PostgresURL(t)
	keyFile := filepath.Join(t.TempDir(), "master.key")
	s1, done1 := startPGServer(t, dsn, keyFile, nil, nil, true)

	// Mint a valid CA-signed client cert for an agent absent from s1's memory.
	key, csr, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	certPEM, _, err := s1.ca.IssueAgent(csr, id.New("agt"))
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(certPEM), []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	conf, err := pki.ClientTLS(s1.ca.PEM(), func() (*tls.Certificate, error) { return &pair, nil })
	if err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{TLSClientConfig: conf}
	t.Cleanup(tr.CloseIdleConnections)
	unknown := &httpjson.Client{HTTP: &http.Client{Transport: tr}, Base: s1.base}

	// Positive control: while s1 leads, an unknown agent gets 410 removed.
	if _, err := unknown.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "s", Seq: 1}, &api.SyncResponse{}); !httpjson.IsCode(err, api.CodeRemoved) {
		t.Fatalf("unknown agent while leading = %v, want %s", err, api.CodeRemoved)
	}

	// After takeover (before watchdog fires), the same unknown agent must get 503 not_leader, not 410 removed.
	ctrl := pgConnect(t, dsn)
	replaceLeadToken(t, ctrl, "taken-over-unknown-agent")
	select {
	case <-done1:
		t.Fatal("watchdog stopped s1 prematurely")
	default:
	}
	if _, err := unknown.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "s", Seq: 2}, &api.SyncResponse{}); !httpjson.IsCode(err, api.CodeNotLeader) {
		t.Fatalf("unknown agent sync on deposed s1 = %v, want %s", err, api.CodeNotLeader)
	}
}

func TestSyncSQLiteUnchanged(t *testing.T) {
	s := startServer(t)
	m := s.machine("one", api.Facts{})
	var resp1 api.SyncResponse
	if _, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "a", Seq: 1}, &resp1); err != nil {
		t.Fatal(err)
	}
	var resp2 api.SyncResponse
	if _, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "a", Seq: 2, Revision: resp1.Revision, WaitSeconds: 1}, &resp2); err != nil {
		t.Fatal(err)
	}
	if resp2.Revision != resp1.Revision {
		t.Fatalf("revision changed across idle poll: %q vs %q", resp2.Revision, resp1.Revision)
	}
	if _, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "a", Seq: 2}, &api.SyncResponse{}); !httpjson.IsCode(err, api.CodeConflict) {
		t.Fatalf("stale seq on sqlite = %v, want %s", err, api.CodeConflict)
	}
}
