package server

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"runherd/internal/agent"
	"runherd/internal/api"
	"runherd/internal/config"
	"runherd/internal/fleet"
	"runherd/internal/httpjson"
	"runherd/internal/id"
	"runherd/internal/pki"
	"runherd/internal/secrets"
	"runherd/internal/store"
	"runherd/internal/vm/vmtest"
)

// testServer is a running server without any GitHub App.
type testServer struct {
	*Server
	t    *testing.T
	base string
}

func startServer(t *testing.T, edit ...func(*config.Server)) *testServer {
	t.Helper()
	// Machines learn the address from the server, so it has to be known early.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Server{DataDir: t.TempDir(), Listen: l.Addr().String(), UI: config.UI{Listen: "off"}}
	l.Close()
	for _, e := range edit {
		e(&cfg)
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
		t.Fatal(err)
	}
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

// person is a client with an API token of the role.
func (s *testServer) person(role api.Role, targets ...string) *httpjson.Client {
	s.t.Helper()
	secret := id.Secret()
	tok := &store.Token{Token: api.Token{ID: id.New("tok"), Name: string(role), Role: role, Targets: targets}, Hash: secrets.Hash(secret)}
	if err := s.db.PutToken(s.t.Context(), tok); err != nil {
		s.t.Fatal(err)
	}
	tr := &http.Transport{TLSClientConfig: pki.PinnedTLS(s.ca.Fingerprint())}
	s.t.Cleanup(tr.CloseIdleConnections)
	return &httpjson.Client{HTTP: &http.Client{Transport: tr, Timeout: 30 * time.Second}, Base: s.base, Token: api.Secret(secret)}
}

// machine enrolls a machine and returns its connection. Nothing runs on it.
func (s *testServer) machine(name string, facts api.Facts) *agent.Link {
	s.t.Helper()
	join, err := s.JoinToken(s.t.Context(), "test", api.CreateJoinRequest{})
	if err != nil {
		s.t.Fatal(err)
	}
	dir := s.t.TempDir()
	if err := agent.Join(s.t.Context(), dir, join.Join.Reveal(), name, facts); err != nil {
		s.t.Fatal(err)
	}
	l, err := agent.OpenLink(dir)
	if err != nil {
		s.t.Fatal(err)
	}
	return l
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("gave up waiting for %s", what)
		}
	}
}

// TestTunnel reaches a port of a guest through server and agent.
func TestTunnel(t *testing.T) {
	s := startServer(t)
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); c.Close() }()
		}
	}()

	// A guest that never says anything is enough.
	guest := filepath.Join(t.TempDir(), "guest")
	if err := os.WriteFile(guest, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	b := &vmtest.Backend{Dir: t.TempDir(), Guest: guest}
	facts := func(ctx context.Context) (api.Facts, error) {
		f, err := b.Probe(ctx)
		return api.Facts{Hostname: "one", Platform: api.HostPlatform(), Backends: []api.BackendFacts{f}}, err
	}
	f, _ := facts(t.Context())
	ctx, stop := context.WithCancel(context.Background())
	a, err := agent.New(ctx, agent.Options{
		Link: s.machine("one", f), VMDir: t.TempDir(), Backend: b, Facts: facts, Log: s.log,
		GuestBinary: func(api.Platform) (string, error) { return guest, nil },
		State: func() api.AgentState {
			return api.AgentState{Accepting: true, Room: api.Resources{CPU: 8, MemoryMiB: 32 << 10, DiskGiB: 500}, CPURatio: 1}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	defer func() {
		stop()
		<-done
		vms, _ := b.List(context.Background())
		for _, v := range vms {
			_ = b.Destroy(context.Background(), v.ID)
		}
	}()

	eventually(t, "the image", func() bool { return s.fleet.Capacity(fleet.Launch{Size: "runherd-linux"}, 1) == 1 })
	i, err := s.fleet.Launch(t.Context(), fleet.Launch{Purpose: api.PurposeGitLab, Size: "runherd-linux", Group: "g"})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the VM", func() bool { return b.Count() == 1 })
	for range 3 {
		c, err := s.fleet.Dial(t.Context(), i.ID, echo.Addr().(*net.TCPAddr).Port)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(c, "hello\n"); err != nil {
			t.Fatal(err)
		}
		if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || line != "hello\n" {
			t.Errorf("got %q, %v", line, err)
		}
		c.Close()
	}
	if _, err := s.fleet.Dial(t.Context(), "ins-unknown", 1); err == nil {
		t.Error("an unknown VM was reached")
	}
}

func TestAccess(t *testing.T) {
	s := startServer(t)
	m := s.machine("one", api.Facts{})
	// A machine's certificate opens the machines' door only, a token only the
	// people's one.
	if _, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "a", Seq: 1}, nil); err != nil {
		t.Errorf("sync: %v", err)
	}
	if _, err := s.person(api.RoleAdmin).Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{}, nil); !httpjson.IsCode(err, api.CodeUnauthorized) {
		t.Errorf("a person may act as a machine: %v", err)
	}
	if err := s.fleet.RemoveAgent(t.Context(), s.fleet.Machines()[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "a", Seq: 2}, nil); !httpjson.IsCode(err, api.CodeUnauthorized) {
		t.Errorf("a removed machine is still let in: %v", err)
	}
}
