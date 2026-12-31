package cache

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

// TestServePeersChecksAdmissionBeforeStreamSlot verifies that deleted or
// unauthorized peers are rejected before claiming a stream slot so they cannot
// occupy transfer capacity or be masked as 503 when all slots are busy.
func TestServePeersChecksAdmissionBeforeStreamSlot(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	host := newMachine(t, s, conf())
	content := randomBytes(24 << 20)
	host.save("k", content)
	url := host.servePeers()
	digest := digestOf(content)

	good := conf()
	deleted := conf()
	goodID, goodSerial := peerCertInfo(t, good)
	delID, delSerial := peerCertInfo(t, deleted)

	var delChecks atomic.Int32
	s.set(func() {
		s.peerCheck = func(_ context.Context, req api.PeerCheckRequest) (api.PeerCheckResponse, error) {
			if req.AgentID == goodID && req.CertSerial == goodSerial {
				return api.PeerCheckResponse{Allowed: true}, nil
			}
			if req.AgentID == delID && req.CertSerial == delSerial {
				delChecks.Add(1)
				return api.PeerCheckResponse{Allowed: false}, nil
			}
			return api.PeerCheckResponse{Allowed: false}, nil
		}
	})

	goodClient := peerClient(good)
	defer goodClient.CloseIdleConnections()
	delClient := peerClient(deleted)
	defer delClient.CloseIdleConnections()

	// Fill all stream slots with authorized transfers.
	open := make([]*http.Response, 0, maxPeerStreams)
	defer func() {
		for _, resp := range open {
			resp.Body.Close()
		}
	}()
	for range maxPeerStreams {
		resp, err := goodClient.Get(url + digest)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			t.Fatalf("authorized stream got %s, want 200", resp.Status)
		}
		open = append(open, resp)
	}

	// Deleted peer still receives 403 because admission runs before slot acquisition.
	resp, err := delClient.Get(url + digest)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("deleted peer got %s, want 403", resp.Status)
	}
	if delChecks.Load() != 1 {
		t.Fatalf("deleted peer check count = %d, want 1", delChecks.Load())
	}

	// An authorized peer past maxPeerStreams still receives 503.
	resp, err = goodClient.Get(url + digest)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("extra authorized peer got %s, want 503", resp.Status)
	}
}

// TestPeerTransferPinsExpectedAgent verifies that every peer fetch binds the
// TLS peer certificate to source.Agent using pki.PinPeerTLS (including server
// authentication EKU), rejects missing/padded agent IDs and plaintext URLs,
// keeps legitimate pinned fetches working, and bounds cached transports.
func TestPeerTransferPinsExpectedAgent(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	payload := randomBytes(16 << 10)
	digest := digestOf(payload)

	peerAConf := conf()
	peerAConf2 := conf()
	idA, _ := peerCertInfo(t, peerAConf)
	idB, _ := peerCertInfo(t, peerAConf2)

	var hitsA, hitsB atomic.Int32
	peerA := newMachine(t, s, peerAConf)
	peerA.save("k", payload)
	urlA := peerA.servePeers()

	badURLA := badPeer(t, peerAConf, func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		_, _ = w.Write(payload)
	})
	badURLB := badPeer(t, peerAConf2, func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		_, _ = w.Write(payload)
	})

	cli := newMachine(t, newServer(), conf())

	// Control: legitimate fetch with matching Agent ID succeeds and populates pool.
	if err := cli.Bring(t.Context(), digest, int64(len(payload)), []api.BlobSource{{Agent: idA, URL: urlA + digest}}); err != nil {
		t.Fatalf("legitimate pinned peer fetch failed: %v", err)
	}
	cli.blobs.Delete(digest)

	// Wrong Agent ID (same CA, different enrolled agent) is rejected before HTTP request.
	if err := cli.Bring(t.Context(), digest, int64(len(payload)), []api.BlobSource{{Agent: idB, URL: badURLA + digest}}); err == nil || !strings.Contains(err.Error(), "expected") {
		t.Fatalf("impostor agent A serving as B: err = %v, want agent mismatch", err)
	}
	if err := cli.Bring(t.Context(), digest, int64(len(payload)), []api.BlobSource{{Agent: idA, URL: badURLB + digest}}); err == nil || !strings.Contains(err.Error(), "expected") {
		t.Fatalf("impostor agent B serving as A: err = %v, want agent mismatch", err)
	}
	if hitsA.Load() != 0 || hitsB.Load() != 0 {
		t.Fatalf("impostor peer handlers were reached: hitsA=%d hitsB=%d", hitsA.Load(), hitsB.Load())
	}

	// Missing, whitespace, and padded Agent IDs fail closed without dialing.
	for _, badID := range []string{"", "   ", " " + idA, idA + " "} {
		if err := cli.Bring(t.Context(), digest, int64(len(payload)), []api.BlobSource{{Agent: badID, URL: badURLA + digest}}); err == nil {
			t.Errorf("empty/padded agent ID %q unexpectedly succeeded", badID)
		}
	}
	if hitsA.Load() != 0 {
		t.Fatalf("peer reached despite invalid agent ID: hitsA=%d", hitsA.Load())
	}

	// Plaintext HTTP peer URL is rejected without dialing.
	var plainHits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits.Add(1)
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		_, _ = w.Write(payload)
	}))
	t.Cleanup(plain.Close)
	if err := cli.Bring(t.Context(), digest, int64(len(payload)), []api.BlobSource{{Agent: idA, URL: plain.URL + api.PeerBlobPath + digest}}); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("plaintext peer URL: err = %v, want https error", err)
	}
	if plainHits.Load() != 0 {
		t.Fatalf("plaintext peer received %d requests, want 0", plainHits.Load())
	}

	// Verify pinning survives a 403-triggered transport reset.
	var denyOnce atomic.Int32
	resetURL := badPeer(t, peerAConf, func(w http.ResponseWriter, r *http.Request) {
		if denyOnce.Add(1) == 1 {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			_, _ = w.Write(payload)
			return
		}
		http.Error(w, "rotated", http.StatusForbidden)
	})
	if err := cli.Bring(t.Context(), digest, int64(len(payload)), []api.BlobSource{{Agent: idA, URL: resetURL + digest}}); err != nil {
		t.Fatalf("warm pinned transport: %v", err)
	}
	cli.blobs.Delete(digest)
	// Trigger reset on reused 403, then verify the swapped transport still rejects agent B.
	_ = cli.Bring(t.Context(), digest, int64(len(payload)), []api.BlobSource{{Agent: idA, URL: resetURL + digest}})
	if err := cli.Bring(t.Context(), digest, int64(len(payload)), []api.BlobSource{{Agent: idB, URL: badURLA + digest}}); err == nil || !strings.Contains(err.Error(), "expected") {
		t.Fatalf("post-reset mismatched agent: err = %v, want agent mismatch", err)
	}
	if hitsA.Load() != 0 {
		t.Fatalf("impostor reached after reset: hitsA=%d", hitsA.Load())
	}

	// Verify per-agent transport pool is bounded and stale entries are pruned.
	for i := range maxPeerTransports + 15 {
		if _, err := cli.peerFor(fmt.Sprintf("churn-%d", i)); err != nil {
			t.Fatalf("peerFor churn-%d: %v", i, err)
		}
	}
	cli.mu.Lock()
	poolLen := len(cli.peerPool)
	cli.mu.Unlock()
	if poolLen != maxPeerTransports {
		t.Fatalf("peerPool len = %d, want capped at %d", poolLen, maxPeerTransports)
	}
	cli.prunePeerTransports(time.Now().Add(peerTransportTTL + time.Second))
	cli.mu.Lock()
	poolLen = len(cli.peerPool)
	cli.mu.Unlock()
	if poolLen != 0 {
		t.Fatalf("peerPool len after prune = %d, want 0", poolLen)
	}
}

// TestPeerTransferRequiresServerAuthEKU checks rejection of a peer certificate
// issued by the same CA with matching Agent ID if it lacks ExtKeyUsageServerAuth.
func TestPeerTransferRequiresServerAuthEKU(t *testing.T) {
	t.Parallel()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	makeCert := func(id string, serial int64, ekus []x509.ExtKeyUsage) tls.Certificate {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  ekus,
			URIs:         []*url.URL{{Scheme: "runherd-agent", Opaque: id}},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &k.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: leaf}
	}

	clientOnlyCert := makeCert("agt-client-only", 2, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth})
	bothCert := makeCert("agt-client-only", 3, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth})
	cliCert := makeCert("agt-cli", 4, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth})

	baseTLS := &tls.Config{
		MinVersion:         tls.VersionTLS13,
		RootCAs:            pool,
		ClientCAs:          pool,
		ClientAuth:         tls.RequireAndVerifyClientCert,
		InsecureSkipVerify: true,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return &cliCert, nil
		},
	}
	srvTLS := func(cert *tls.Certificate) *tls.Config {
		return &tls.Config{
			MinVersion: tls.VersionTLS13,
			ClientCAs:  pool,
			ClientAuth: tls.RequireAndVerifyClientCert,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
				return cert, nil
			},
		}
	}

	payload := []byte("hello")
	digest := digestOf(payload)
	var clientOnlyHits atomic.Int32
	clientOnlyURL := badPeer(t, srvTLS(&clientOnlyCert), func(w http.ResponseWriter, r *http.Request) {
		clientOnlyHits.Add(1)
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		_, _ = w.Write(payload)
	})
	bothURL := badPeer(t, srvTLS(&bothCert), func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		_, _ = w.Write(payload)
	})

	cli := newMachine(t, newServer(), baseTLS)
	if err := cli.Bring(t.Context(), digest, int64(len(payload)), []api.BlobSource{{Agent: "agt-client-only", URL: clientOnlyURL + digest}}); err == nil {
		t.Fatal("accepted peer certificate lacking ExtKeyUsageServerAuth")
	}
	if clientOnlyHits.Load() != 0 {
		t.Fatalf("client-only peer received %d requests, want 0", clientOnlyHits.Load())
	}
	if err := cli.Bring(t.Context(), digest, int64(len(payload)), []api.BlobSource{{Agent: "agt-client-only", URL: bothURL + digest}}); err != nil {
		t.Fatalf("rejected valid peer certificate with ServerAuth+ClientAuth: %v", err)
	}
}
