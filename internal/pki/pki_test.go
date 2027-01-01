package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func newCA(t *testing.T) *CA {
	t.Helper()
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	db := storetest.Open(t)
	ca, err := Open(t.Context(), db, box)
	if err != nil {
		t.Fatal(err)
	}
	again, err := Open(t.Context(), db, box)
	if err != nil || again.Fingerprint() != ca.Fingerprint() || again.SigningKey() != ca.SigningKey() {
		t.Fatalf("the CA must survive a restart: %v", err)
	}
	return ca
}

func agentCert(t *testing.T, ca *CA, id string) func() (*tls.Certificate, error) {
	t.Helper()
	return agentCertUntil(t, ca, id, time.Now().Add(AgentLife))
}

func agentCertUntil(t *testing.T, ca *CA, id string, end time.Time) func() (*tls.Certificate, error) {
	t.Helper()
	key, csr, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	cert, _, err := ca.issueAgent(csr, id, "", end)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair([]byte(cert), []byte(key))
	if err != nil {
		t.Fatal(err)
	}
	return func() (*tls.Certificate, error) { return &pair, nil }
}

// handshake returns what each side thinks of the connection.
func handshake(server, client *tls.Config) (state tls.ConnectionState, serverErr, clientErr error) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	s, c := tls.Server(a, server), tls.Client(b, client)
	done := make(chan error, 1)
	go func() {
		err := s.Handshake()
		if err != nil {
			a.Close()
		}
		done <- err
	}()
	clientErr = c.Handshake()
	if clientErr != nil {
		b.Close()
	} else {
		go c.Read(make([]byte, 1)) // TLS 1.3 servers judge the client afterwards
	}
	serverErr = <-done
	return s.ConnectionState(), serverErr, clientErr
}

func TestServerAndAgent(t *testing.T) {
	ca, other := newCA(t), newCA(t)

	client, err := ClientTLS(ca.PEM(), agentCert(t, ca, "agt-1"))
	if err != nil {
		t.Fatal(err)
	}
	state, err1, err2 := handshake(ca.ServerTLS(), client)
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	if id, serial := ca.Agent(&state); id != "agt-1" || serial == "" {
		t.Errorf("agent = %q, serial = %q", id, serial)
	}

	state, err1, err2 = handshake(ca.ServerTLS(), PinnedTLS(ca.Fingerprint()))
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	if id, _ := ca.Agent(&state); id != "" {
		t.Errorf("a client without a certificate is agent %q", id)
	}
	if _, _, err := handshake(other.ServerTLS(), PinnedTLS(ca.Fingerprint())); err == nil {
		t.Error("the pinned client accepted another server")
	}
	if _, _, err := handshake(other.ServerTLS(), client); err == nil {
		t.Error("the agent accepted another server")
	}
	stranger, _ := ClientTLS(ca.PEM(), agentCert(t, other, "agt-1"))
	state, _, _ = handshake(ca.ServerTLS(), stranger)
	if id, _ := ca.Agent(&state); id != "" || len(state.PeerCertificates) == 0 {
		t.Errorf("a certificate from another CA makes its owner agent %q", id)
	}
}

// TestSwitchedOff is about a machine that comes back after its certificate has
// ended.
func TestSwitchedOff(t *testing.T) {
	ca := newCA(t)
	fresh, _ := PeerTLS(ca.PEM(), agentCert(t, ca, "agt-2"))
	for days, known := range map[int]bool{1: true, 80: true, 100: false} {
		cert := agentCertUntil(t, ca, "agt-1", time.Now().AddDate(0, 0, -days))
		client, _ := ClientTLS(ca.PEM(), cert)
		state, err1, err2 := handshake(ca.ServerTLS(), client)
		if err1 != nil || err2 != nil {
			t.Fatal(err1, err2)
		}
		if id, _ := ca.Agent(&state); (id == "agt-1") != known {
			t.Errorf("after %d days it is agent %q", days, id)
		}
		peer, _ := PeerTLS(ca.PEM(), cert)
		if _, err1, err2 := handshake(fresh, peer); err1 == nil && err2 == nil {
			t.Errorf("another agent accepts a certificate that ended %d days ago", days)
		}
	}
}

// TestWrongClock is about certificates that the server made while its clock was
// ahead, and about a machine whose clock is behind.
func TestWrongClock(t *testing.T) {
	ca := newCA(t)
	client, _ := ClientTLS(ca.PEM(), agentCertUntil(t, ca, "agt-1", time.Now().Add(AgentLife+9*time.Hour)))
	for _, behind := range []int{0, 20} {
		client.Time = func() time.Time { return time.Now().AddDate(0, 0, -behind) }
		state, err1, err2 := handshake(ca.ServerTLS(), client)
		if err1 != nil || err2 != nil {
			t.Errorf("%d days behind: %v, %v", behind, err1, err2)
		} else if id, _ := ca.Agent(&state); id != "agt-1" {
			t.Errorf("a certificate from the future makes its owner agent %q", id)
		}
	}
}

func TestPeers(t *testing.T) {
	ca, other := newCA(t), newCA(t)
	a, err := PeerTLS(ca.PEM(), agentCert(t, ca, "agt-1"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := PeerTLS(ca.PEM(), agentCert(t, ca, "agt-2"))
	if _, err1, err2 := handshake(a, b); err1 != nil || err2 != nil {
		t.Errorf("two agents: %v, %v", err1, err2)
	}
	x, _ := PeerTLS(other.PEM(), agentCert(t, other, "agt-3"))
	if _, err1, err2 := handshake(a, x); err1 == nil && err2 == nil {
		t.Error("agents of different servers trust each other")
	}
	if _, _, err := handshake(ca.ServerTLS(), b); err == nil {
		t.Error("the server's certificate passes for an agent's")
	}
}

func TestPeerIdentity(t *testing.T) {
	ca := newCA(t)
	cert, err := agentCert(t, ca, "agt-42")()
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	id, ser := PeerIdentity(&tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}})
	if id != "agt-42" || ser != leaf.SerialNumber.Text(16) {
		t.Fatalf("PeerIdentity = (%q, %q), want (%q, %q)", id, ser, "agt-42", leaf.SerialNumber.Text(16))
	}

	for _, tc := range []struct {
		name  string
		state *tls.ConnectionState
	}{
		{name: "nil state", state: nil},
		{name: "empty certs", state: &tls.ConnectionState{}},
		{name: "nil serial", state: &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{
			URIs: []*url.URL{{Scheme: agentScheme, Opaque: "agt-1"}},
		}}}},
		{name: "zero serial", state: &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{
			SerialNumber: big.NewInt(0),
			URIs:         []*url.URL{{Scheme: agentScheme, Opaque: "agt-1"}},
		}}}},
		{name: "empty opaque", state: &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{
			SerialNumber: big.NewInt(1),
			URIs:         []*url.URL{{Scheme: agentScheme, Opaque: ""}},
		}}}},
		{name: "ambiguous URIs", state: &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{
			SerialNumber: big.NewInt(1),
			URIs: []*url.URL{
				{Scheme: agentScheme, Opaque: "agt-1"},
				{Scheme: agentScheme, Opaque: "agt-2"},
			},
		}}}},
	} {
		if id, ser := PeerIdentity(tc.state); id != "" || ser != "" {
			t.Errorf("%s: got (%q, %q), want empty", tc.name, id, ser)
		}
	}

	// PeerTLS itself rejects malformed agent URIs even when signed by the same CA.
	goodPeer, err := PeerTLS(ca.PEM(), agentCert(t, ca, "agt-server"))
	if err != nil {
		t.Fatal(err)
	}
	for _, uris := range [][]*url.URL{
		{{Scheme: agentScheme, Opaque: ""}},
		{{Scheme: agentScheme, Opaque: "agt-1"}, {Scheme: agentScheme, Opaque: "agt-2"}},
	} {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: serial(""),
			Subject:      pkix.Name{CommonName: "bad"},
			NotBefore:    always,
			NotAfter:     time.Now().Add(AgentLife),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
			URIs:         uris,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, key.Public(), ca.key)
		if err != nil {
			t.Fatal(err)
		}
		pair := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
		badPeer, err := PeerTLS(ca.PEM(), func() (*tls.Certificate, error) { return &pair, nil })
		if err != nil {
			t.Fatal(err)
		}
		if _, err1, err2 := handshake(goodPeer, badPeer); err1 == nil && err2 == nil {
			t.Errorf("PeerTLS accepted malformed agent URIs %+v", uris)
		}
	}
}

func TestSignature(t *testing.T) {
	ca := newCA(t)
	sig := ca.Sign([]byte("manifest"))
	if err := Verify(ca.SigningKey(), []byte("manifest"), sig); err != nil {
		t.Error(err)
	}
	if Verify(ca.SigningKey(), []byte("Manifest"), sig) == nil || Verify(newCA(t).SigningKey(), []byte("manifest"), sig) == nil || Verify("", nil, "") == nil {
		t.Error("a wrong signature passed")
	}
}

func TestJoin(t *testing.T) {
	j := Join{Servers: []string{"https://a:7443"}, Fingerprint: "f", ID: "i", Secret: "s"}
	got, err := ParseJoin(" " + j.String() + "\n")
	if err != nil || got.Secret != "s" || got.Servers[0] != "https://a:7443" {
		t.Errorf("got %+v, %v", got, err)
	}
	for _, in := range []string{"", "x", joinPrefix, strings.TrimPrefix(j.String(), joinPrefix), Join{}.String()} {
		if _, err := ParseJoin(in); err == nil {
			t.Errorf("ParseJoin(%q): want an error", in)
		}
	}
}

func TestAccess(t *testing.T) {
	a := Access{Servers: []string{"https://a:7443"}, Fingerprint: "f", Token: "t"}
	if got, err := ParseAccess(a.String()); err != nil || got.Token != "t" {
		t.Errorf("got %+v, %v", got, err)
	}
	if _, err := ParseAccess(Join{Servers: a.Servers, Fingerprint: "f", Secret: "s"}.String()); err == nil {
		t.Error("a join token passes for an access token")
	}
	for _, okURL := range []string{
		"https://a:7443",
		"https://a:7443/",
		"https://a:7443///",
		"https://runherd.example.com",
		"https://[::1]:7443",
	} {
		tok := Access{Servers: []string{okURL}, Fingerprint: "f", Token: "t"}.String()
		if _, err := ParseAccess(tok); err != nil {
			t.Errorf("ParseAccess(%q) = %v, want nil", okURL, err)
		}
	}
	for _, bad := range [][]string{
		{"http://a:7443"},
		{"ftp://a:7443"},
		{"https://user:pass@a:7443"},
		{"https://a:7443/api"},
		{"https://a:7443///api"},
		{"https://a:7443/%2f"},
		{"https://a:7443?x=1"},
		{"https://a:7443#frag"},
		{"https://a:7443#"},
		{"https://"},
		{"https://a:"},
		{"https://a:0"},
		{"https://a:70000"},
		{" https://a:7443"},
		{""},
		{"https://a:7443", "http://b:7443"},
	} {
		j := Join{Servers: bad, ID: "i", Fingerprint: "f", Secret: "s"}
		if _, err := ParseJoin(j.String()); err == nil {
			t.Errorf("ParseJoin(%v) succeeded, want error", bad)
		}
		tok := Access{Servers: bad, Fingerprint: "f", Token: "t"}.String()
		if _, err := ParseAccess(tok); err == nil {
			t.Errorf("ParseAccess(%v) succeeded, want error", bad)
		}
	}
}

func TestSerials(t *testing.T) {
	a := serial("").Text(16)
	time.Sleep(2 * time.Millisecond)
	b := serial(a).Text(16)
	if !Newer(b, a) || Newer(a, b) || Newer(a, a) || Newer("", a) || Newer(a, "") {
		t.Errorf("the order of %s and %s is wrong", a, b)
	}
	// The clock was a day ahead when this one was made.
	ahead := new(big.Int).Lsh(big.NewInt(time.Now().Add(24*time.Hour).UnixMilli()), serialRandom).Text(16)
	for last, i := ahead, 0; i < 3; i++ {
		next := serial(last).Text(16)
		if !Newer(next, last) {
			t.Errorf("%s is not newer than %s", next, last)
		}
		last = next
	}
}
