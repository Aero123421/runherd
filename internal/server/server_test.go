package server

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/agent"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/vm/vmtest"
)

// TestMain lets this program take the place of others that only have to be there: the
// helper in a VM, and the command that signs for an App.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		time.Sleep(10 * time.Minute)
		return
	}
	os.Exit(m.Run())
}

// testServer is a running server without any GitHub App.
type testServer struct {
	*Server
	t    *testing.T
	base string
}

// startServer runs a server until the end of the test.
func startServer(t *testing.T, edit ...func(*config.Server)) *testServer {
	t.Helper()
	// Machines learn the address from the server, so it has to be known early.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Server{DataDir: t.TempDir(), Listen: l.Addr().String(), UI: config.UI{Listen: "off"}}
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

// room reports whether a VM could start right now.
func (s *testServer) room() bool {
	why, never := s.fleet.Blocked("runherd-linux", nil)
	return len(why) == 0 && !never
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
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

	guest, err := os.Executable() // see TestMain
	if err != nil {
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

	eventually(t, "the image", s.room)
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

func TestOtherMasterKey(t *testing.T) {
	s := startServer(t)
	cfg := s.cfg
	cfg.MasterKey.File = filepath.Join(t.TempDir(), "master.key")
	if _, err := New(t.Context(), cfg, s.log); err == nil || !strings.Contains(err.Error(), "wrong master key") {
		t.Errorf("a server that could never lead stands by: %v", err)
	}
}

func TestAccess(t *testing.T) {
	s := startServer(t)
	m := s.machine("one", api.Facts{})
	// A machine's certificate opens the machines' door only, a token only the
	// people's one.
	room := api.Resources{CPU: 8, MemoryMiB: 12 << 10, DiskGiB: 96}
	if _, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "a", Seq: 1, State: api.AgentState{Room: room, GPUs: map[string]int{"rtx": 1}}}, nil); err != nil {
		t.Errorf("sync: %v", err)
	}
	var who api.WhoAmI
	if _, err := m.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, &who); err != nil || who.Name != "one" || who.Room != room || who.GPUs["rtx"] != 1 || len(who.Sizes) != len(s.cfg.Sizes) {
		t.Errorf("whoami = %+v, %v", who, err)
	}
	if _, err := s.person(api.RoleAdmin).Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{}, nil); !httpjson.IsCode(err, api.CodeUnauthorized) {
		t.Errorf("a person may act as a machine: %v", err)
	}
	if err := s.fleet.RemoveAgent(t.Context(), s.fleet.Machines()[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "a", Seq: 2}, nil); !httpjson.IsCode(err, api.CodeRemoved) {
		t.Errorf("a removed machine does not hear that it was removed: %v", err)
	}
}

// TestJoinAgain checks that a bad certificate request or a name in use
// leaves the one-use token available for a corrected request.
func TestJoinAgain(t *testing.T) {
	s := startServer(t)
	s.machine("one", api.Facts{})
	join, err := s.JoinToken(t.Context(), "test", api.CreateJoinRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := agent.Join(t.Context(), t.TempDir(), join.Join.Reveal(), "one", api.Facts{}); !httpjson.IsCode(err, api.CodeConflict) {
		t.Errorf("two machines have the same name: %v", err)
	}
	token, err := pki.ParseJoin(join.Join.Reveal())
	if err != nil {
		t.Fatal(err)
	}
	c := httpjson.Client{HTTP: s.person(api.RoleAdmin).HTTP, Base: s.base}
	bad := api.EnrollRequest{Name: "two", Token: api.Secret(token.ID + "." + token.Secret), CSR: "invalid"}
	if _, err := c.Do(t.Context(), http.MethodPost, "/agent/v1/enroll", bad, nil); !httpjson.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("invalid certificate request: %v", err)
	}
	if err := agent.Join(t.Context(), t.TempDir(), join.Join.Reveal(), "two", api.Facts{}); err != nil {
		t.Errorf("the token is gone: %v", err)
	}
	if err := agent.Join(t.Context(), t.TempDir(), join.Join.Reveal(), "three", api.Facts{}); !httpjson.IsCode(err, api.CodeUnauthorized) {
		t.Errorf("the token works more than once: %v", err)
	}
	// The log leads from a machine to whoever made its token.
	events, err := s.db.Audit(t.Context(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range events {
		got = append(got, strings.TrimSpace(e.Actor+" "+e.Action+" "+e.Object))
	}
	if want := []string{"test join.create", "test machine.join one", "test join.create", "test machine.join two"}; !slices.Equal(got, want) {
		t.Fatalf("the audit log has %q", got)
	}
	if d := events[3].Detail; d["address"] != "127.0.0.1" || d["token"] != events[2].Detail["id"] || d["token"] == nil {
		t.Errorf("the machine came with %v, made as %v", d, events[2].Detail)
	}
}

// TestCertificates follows a machine through a renewal, and through a database
// that comes from an older copy.
func TestCertificates(t *testing.T) {
	s := startServer(t)
	first := s.machine("one", api.Facts{})
	id := first.AgentID()
	old := s.fleet.Agent(id).CertSerial
	whoami := func(c interface {
		Do(ctx context.Context, method, path string, in, out any) (bool, error)
	}) error {
		_, err := c.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, nil)
		return err
	}
	renew := func() *httpjson.Client {
		t.Helper()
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
		return &httpjson.Client{HTTP: &http.Client{Transport: tr}, Base: s.base}
	}

	lost := renew() // the answer with this one never arrives
	second := renew()
	if err := whoami(first); err != nil {
		t.Errorf("the old certificate stopped working before the new one was used: %v", err)
	}
	if err := whoami(lost); !httpjson.IsCode(err, api.CodeUnauthorized) {
		t.Errorf("a certificate that was given up works: %v", err)
	}
	for range 2 {
		if err := whoami(second); err != nil {
			t.Errorf("the new certificate does not work: %v", err)
		}
	}
	if err := whoami(first); !httpjson.IsCode(err, api.CodeUnauthorized) {
		t.Errorf("the old certificate still works: %v", err)
	}

	if _, err := s.fleet.UpdateAgent(t.Context(), id, func(a *store.Agent) error { a.CertSerial = old; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := whoami(second); err != nil {
		t.Errorf("the machine is locked out after the database was restored: %v", err)
	}
	if err := whoami(first); !httpjson.IsCode(err, api.CodeUnauthorized) {
		t.Errorf("the old certificate works again: %v", err)
	}
}

// TestStrangers sends more than somebody who has not signed in may.
func TestStrangers(t *testing.T) {
	s := startServer(t)
	stranger := s.person(api.RoleViewer)
	stranger.Token = ""
	in := api.EnrollRequest{Name: "x", CSR: strings.Repeat("x", 100<<10)}
	if _, err := stranger.Do(t.Context(), http.MethodPost, "/agent/v1/enroll", in, nil); !httpjson.IsCode(err, api.CodeBadRequest) {
		t.Errorf("a huge request was read: %v", err)
	}
	in.CSR = "x"
	if _, err := stranger.Do(t.Context(), http.MethodPost, "/agent/v1/enroll", in, nil); !httpjson.IsCode(err, api.CodeUnauthorized) {
		t.Errorf("no join token was needed: %v", err)
	}
}
