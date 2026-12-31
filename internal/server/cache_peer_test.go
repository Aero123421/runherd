package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptrace"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/agent"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/cache"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func peerCertSnapshot(t *testing.T, link *agent.Link) (*tls.Config, string, string) {
	t.Helper()
	peerTLS, err := link.PeerTLS()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := peerTLS.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	snap := peerTLS.Clone()
	snap.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return cert, nil }
	snap.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return cert, nil }
	id, serial := pki.PeerIdentity(&tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}})
	if id == "" || serial == "" {
		t.Fatalf("missing peer identity for %q", link.AgentID())
	}
	return snap, id, serial
}

func newPeerHTTPClient(t *testing.T, conf *tls.Config) *http.Client {
	t.Helper()
	tr := &http.Transport{
		TLSClientConfig:     conf.Clone(),
		IdleConnTimeout:     time.Minute,
		MaxIdleConnsPerHost: 4,
		DisableCompression:  true,
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

func peerGetOn(t *testing.T, client *http.Client, url string, hdr ...string) (status int, body []byte, reused bool) {
	t.Helper()
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body, reused
}

func TestCachePeerEndpoint(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		name := "cache_enabled"
		if disabled {
			name = "cache_disabled"
		}
		t.Run(name, func(t *testing.T) {
			s := startServer(t, func(c *config.Server) { c.Cache.Disabled = disabled })
			caller := s.machine("caller", api.Facts{})
			peerDir := t.TempDir()
			join, err := s.JoinToken(t.Context(), "test", api.CreateJoinRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if err := agent.Join(t.Context(), peerDir, join.Join.Reveal(), "peer", api.Facts{}); err != nil {
				t.Fatal(err)
			}
			peer, err := agent.OpenLink(peerDir)
			if err != nil {
				t.Fatal(err)
			}
			_, peerID, oldSerial := peerCertSnapshot(t, peer)

			// Unauthenticated client is rejected by s.forAgents.
			anon := &httpjson.Client{
				HTTP: &http.Client{Transport: &http.Transport{TLSClientConfig: pki.PinnedTLS(s.ca.Fingerprint())}},
				Base: s.base,
			}
			if _, err := anon.Do(t.Context(), http.MethodPost, api.PeerCheckPath, api.PeerCheckRequest{AgentID: peerID, CertSerial: oldSerial}, nil); !httpjson.IsCode(err, api.CodeUnauthorized) {
				t.Fatalf("unauthenticated check = %v, want unauthorized", err)
			}

			check := func(id, serial string) bool {
				t.Helper()
				var out api.PeerCheckResponse
				got, err := caller.Do(t.Context(), http.MethodPost, api.PeerCheckPath, api.PeerCheckRequest{AgentID: id, CertSerial: serial}, &out)
				if err != nil || !got {
					t.Fatalf("peer check(%q, %q) = (%v, %v)", id, serial, got, err)
				}
				return out.Allowed
			}

			for _, req := range []api.PeerCheckRequest{{}, {AgentID: peerID}, {CertSerial: oldSerial}} {
				if _, err := caller.Do(t.Context(), http.MethodPost, api.PeerCheckPath, req, nil); !httpjson.IsCode(err, api.CodeBadRequest) {
					t.Errorf("incomplete request %+v = %v, want bad_request", req, err)
				}
			}

			if !check(peerID, oldSerial) {
				t.Fatal("current serial should be allowed")
			}
			if check("agt_missing", oldSerial) {
				t.Error("unknown agent should be denied")
			}
			if check(peerID, "deadbeef") {
				t.Error("wrong serial should be denied")
			}
			// A serial that sorts newer than the recorded one must still be denied.
			unrecordedNewer := new(big.Int).Lsh(big.NewInt(time.Now().Add(24*time.Hour).UnixMilli()), 80).Text(16)
			if check(peerID, unrecordedNewer) {
				t.Error("unrecorded newer serial should be denied")
			}

			// Renew via /agent/v1/renew without using the new cert on the control link yet.
			newKey, newCSR, err := pki.NewKey()
			if err != nil {
				t.Fatal(err)
			}
			var renewed api.RenewResponse
			if _, err := peer.Do(t.Context(), http.MethodPost, "/agent/v1/renew", api.RenewRequest{CSR: newCSR}, &renewed); err != nil {
				t.Fatal(err)
			}
			newPair, err := tls.X509KeyPair([]byte(renewed.Certificate), []byte(newKey))
			if err != nil {
				t.Fatal(err)
			}
			newLeaf, err := x509.ParseCertificate(newPair.Certificate[0])
			if err != nil {
				t.Fatal(err)
			}
			newSerial := newLeaf.SerialNumber.Text(16)

			// Both old (PrevSerial) and new (CertSerial) are valid before the new cert hits the control link.
			if !check(peerID, newSerial) {
				t.Error("new serial should be allowed right after renew")
			}
			if !check(peerID, oldSerial) {
				t.Error("previous serial should remain allowed until new cert is used on control link")
			}
			// Checking the new serial must not retire PrevSerial.
			if rec := s.fleet.Agent(peerID); rec == nil || rec.PrevSerial != oldSerial || rec.CertSerial != newSerial {
				t.Fatalf("peer record mutated by peer check: %+v", rec)
			}

			// Once the peer uses its new cert on the control link, PrevSerial is retired.
			newClientTLS, err := pki.ClientTLS(renewed.CA, func() (*tls.Certificate, error) { return &newPair, nil })
			if err != nil {
				t.Fatal(err)
			}
			newClient := &httpjson.Client{
				HTTP: &http.Client{Transport: &http.Transport{TLSClientConfig: newClientTLS}},
				Base: s.base,
			}
			if _, err := newClient.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, nil); err != nil {
				t.Fatal(err)
			}
			if check(peerID, oldSerial) {
				t.Error("retired previous serial should be denied")
			}
			if !check(peerID, newSerial) {
				t.Error("active new serial should be allowed")
			}
		})
	}
}

func TestCachePeerTransferLifecycle(t *testing.T) {
	s := startServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	log := slog.New(slog.DiscardHandler)

	openPeer := func(link *agent.Link) (*blob.Store, *cache.Cache, string) {
		t.Helper()
		peerTLS, err := link.PeerTLS()
		if err != nil {
			t.Fatal(err)
		}
		blobs, err := blob.Open(ctx, blob.Options{
			Tiers: []config.Tier{{Path: t.TempDir(), Kind: "ssd"}}, Log: log,
			Space: func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 1 << 40, Free: 1 << 40}, nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		c := cache.New(cache.Options{Blobs: blobs, Server: link, Peer: peerTLS, Log: log})
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- c.ServePeers(ctx, ln) }()
		t.Cleanup(func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("ServePeers: %v", err)
			}
		})
		return blobs, c, "https://" + ln.Addr().String() + api.PeerBlobPath
	}

	one := s.machine("one", api.Facts{})
	oneBlobs, _, oneBase := openPeer(one)

	payload := []byte("runherd-peer-membership-payload")
	sum := sha256.Sum256(payload)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	missingSum := sha256.Sum256(nil)
	missingDigest := "sha256:" + hex.EncodeToString(missingSum[:])
	w, err := oneBlobs.Create(int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(payload); err != nil {
		w.Abort()
		t.Fatal(err)
	}
	if _, err := w.Commit(int64(len(payload))); err != nil {
		t.Fatal(err)
	}

	two := s.machine("two", api.Facts{})
	twoSnap, twoID, _ := peerCertSnapshot(t, two)
	twoBlobs, twoCache, _ := openPeer(two)

	// Normal Bring over mTLS works through the real server check.
	if err := twoCache.Bring(t.Context(), digest, int64(len(payload)), []api.BlobSource{{Agent: one.AgentID(), URL: oneBase + digest}}); err != nil {
		t.Fatalf("Bring: %v", err)
	}
	f, err := twoBlobs.Open(digest)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(payload))
	if _, err := f.ReadAt(got, 0); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	if !bytes.Equal(got, payload) {
		t.Fatalf("brought = %q, want %q", got, payload)
	}

	// Open a keep-alive connection from peer two to peer one.
	clientTwo := newPeerHTTPClient(t, twoSnap)
	if status, body, _ := peerGetOn(t, clientTwo, oneBase+digest); status != http.StatusOK || !bytes.Equal(body, payload) {
		t.Fatalf("initial peer GET = (%d, %q)", status, body)
	}

	// Remove peer two; its reused keep-alive connection must fail closed with 403.
	if err := s.fleet.RemoveAgent(t.Context(), twoID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		url  string
		hdr  []string
	}{
		{name: "reused full", url: oneBase + digest},
		{name: "reused range", url: oneBase + digest, hdr: []string{"Range", "bytes=1-"}},
		{name: "reused missing", url: oneBase + missingDigest},
	} {
		status, body, reused := peerGetOn(t, clientTwo, tc.url, tc.hdr...)
		if !reused {
			t.Errorf("%s: expected reused keep-alive connection", tc.name)
		}
		if status != http.StatusForbidden {
			t.Errorf("%s: removed peer got (%d, %q), want 403", tc.name, status, body)
		}
	}
	// A fresh connection from the removed peer is also denied.
	if status, _, _ := peerGetOn(t, newPeerHTTPClient(t, twoSnap), oneBase+digest); status != http.StatusForbidden {
		t.Errorf("fresh connection from removed peer got %d, want 403", status)
	}

	// Rejoin under a new identity; new peer succeeds while old removed peer stays denied.
	rejoined := s.machine("two", api.Facts{})
	rejoinedSnap, _, _ := peerCertSnapshot(t, rejoined)
	clientRejoined := newPeerHTTPClient(t, rejoinedSnap)
	if status, body, _ := peerGetOn(t, clientRejoined, oneBase+digest); status != http.StatusOK || !bytes.Equal(body, payload) {
		t.Fatalf("rejoined peer GET = (%d, %q)", status, body)
	}
	if status, _, _ := peerGetOn(t, clientTwo, oneBase+digest); status != http.StatusForbidden {
		t.Errorf("old removed peer after rejoin got %d, want 403", status)
	}

	// Renew rejoined peer and verify reused connection with PrevSerial is denied once retired.
	newKey, newCSR, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	var renewed api.RenewResponse
	if _, err := rejoined.Do(t.Context(), http.MethodPost, "/agent/v1/renew", api.RenewRequest{CSR: newCSR}, &renewed); err != nil {
		t.Fatal(err)
	}
	// Before the new cert is used on the control link, the old reused connection still works.
	if status, body, reused := peerGetOn(t, clientRejoined, oneBase+digest); !reused || status != http.StatusOK || !bytes.Equal(body, payload) {
		t.Fatalf("PrevSerial reused GET before retirement = (reused=%v, %d, %q)", reused, status, body)
	}
	newPair, err := tls.X509KeyPair([]byte(renewed.Certificate), []byte(newKey))
	if err != nil {
		t.Fatal(err)
	}
	newClientTLS, err := pki.ClientTLS(renewed.CA, func() (*tls.Certificate, error) { return &newPair, nil })
	if err != nil {
		t.Fatal(err)
	}
	newCtrl := &httpjson.Client{HTTP: &http.Client{Transport: &http.Transport{TLSClientConfig: newClientTLS}}, Base: s.base}
	if _, err := newCtrl.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, nil); err != nil {
		t.Fatal(err)
	}
	if status, _, reused := peerGetOn(t, clientRejoined, oneBase+digest); !reused || status != http.StatusForbidden {
		t.Errorf("retired PrevSerial reused GET = (reused=%v, %d), want (true, 403)", reused, status)
	}
	newPeerTLS, err := pki.PeerTLS(renewed.CA, func() (*tls.Certificate, error) { return &newPair, nil })
	if err != nil {
		t.Fatal(err)
	}
	clientNew := newPeerHTTPClient(t, newPeerTLS)
	if status, body, _ := peerGetOn(t, clientNew, oneBase+digest); status != http.StatusOK || !bytes.Equal(body, payload) {
		t.Fatalf("new cert peer GET = (%d, %q)", status, body)
	}

	// Removing the serving agent itself also fails closed.
	if err := s.fleet.RemoveAgent(t.Context(), one.AgentID()); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := peerGetOn(t, clientNew, oneBase+digest); status != http.StatusForbidden {
		t.Errorf("peer GET after serving agent removed = %d, want 403", status)
	}

	// Server outage fails closed with 503.
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := "https://" + deadLn.Addr().String()
	deadLn.Close()
	three := s.machine("three", api.Facts{})
	threeSnap, _, _ := peerCertSnapshot(t, three)
	oldCA, _ := three.PeerTLS()
	deadTLS, err := pki.ClientTLS(s.ca.PEM(), func() (*tls.Certificate, error) { return oldCA.GetCertificate(nil) })
	if err != nil {
		t.Fatal(err)
	}
	deadServerCache := cache.New(cache.Options{
		Blobs:  oneBlobs,
		Server: &httpjson.Client{HTTP: &http.Client{Transport: &http.Transport{TLSClientConfig: deadTLS}}, Base: deadAddr},
		Peer:   threeSnap,
		Log:    log,
	})
	deadPeerLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadDone := make(chan error, 1)
	go func() { deadDone <- deadServerCache.ServePeers(ctx, deadPeerLn) }()
	t.Cleanup(func() {
		cancel()
		if err := <-deadDone; err != nil {
			t.Errorf("deadServerCache.ServePeers: %v", err)
		}
	})
	if status, _, _ := peerGetOn(t, clientNew, "https://"+deadPeerLn.Addr().String()+api.PeerBlobPath+digest); status != http.StatusServiceUnavailable {
		t.Errorf("server outage peer GET = %d, want 503", status)
	}

	// Older unsupported server returning 404 on PeerCheckPath fails closed with 501.
	oldLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	oldSrv := &http.Server{Handler: http.NotFoundHandler(), TLSConfig: s.ca.ServerTLS()}
	go func() { _ = oldSrv.ServeTLS(oldLn, "", "") }()
	t.Cleanup(func() { _ = oldSrv.Close() })
	oldServerCache := cache.New(cache.Options{
		Blobs:  oneBlobs,
		Server: &httpjson.Client{HTTP: &http.Client{Transport: &http.Transport{TLSClientConfig: deadTLS.Clone()}}, Base: "https://" + oldLn.Addr().String()},
		Peer:   threeSnap,
		Log:    log,
	})
	oldPeerLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	oldDone := make(chan error, 1)
	go func() { oldDone <- oldServerCache.ServePeers(ctx, oldPeerLn) }()
	t.Cleanup(func() {
		cancel()
		if err := <-oldDone; err != nil {
			t.Errorf("oldServerCache.ServePeers: %v", err)
		}
	})
	if status, _, _ := peerGetOn(t, clientNew, "https://"+oldPeerLn.Addr().String()+api.PeerBlobPath+digest); status != http.StatusNotImplemented {
		t.Errorf("older unsupported server peer GET = %d, want 501", status)
	}
}

func TestCachePeerCertRotationRecovery(t *testing.T) {
	s := startServer(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	log := slog.New(slog.DiscardHandler)

	oneBlobs, err := blob.Open(ctx, blob.Options{
		Tiers: []config.Tier{{Path: t.TempDir(), Kind: "ssd"}}, Log: log,
		Space: func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 1 << 40, Free: 1 << 40}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	put := func(data []byte) string {
		t.Helper()
		sum := sha256.Sum256(data)
		digest := "sha256:" + hex.EncodeToString(sum[:])
		w, err := oneBlobs.Create(int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			w.Abort()
			t.Fatal(err)
		}
		if _, err := w.Commit(int64(len(data))); err != nil {
			t.Fatal(err)
		}
		return digest
	}
	payload1 := []byte("before-cert-rotation")
	payload2 := []byte("after-cert-rotation")
	digest1 := put(payload1)
	digest2 := put(payload2)

	one := s.machine("one", api.Facts{})
	onePeerTLS, err := one.PeerTLS()
	if err != nil {
		t.Fatal(err)
	}
	oneCache := cache.New(cache.Options{Blobs: oneBlobs, Server: one, Peer: onePeerTLS, Log: log})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- oneCache.ServePeers(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("ServePeers: %v", err)
		}
	})
	oneBase := "https://" + ln.Addr().String() + api.PeerBlobPath

	two := s.machine("two", api.Facts{})
	twoPeerTLS, err := two.PeerTLS()
	if err != nil {
		t.Fatal(err)
	}
	oldCert, err := twoPeerTLS.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	var curCert atomic.Pointer[tls.Certificate]
	var handshakes atomic.Int32
	curCert.Store(oldCert)
	dynTLS := twoPeerTLS.Clone()
	dynTLS.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return curCert.Load(), nil }
	dynTLS.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
		handshakes.Add(1)
		return curCert.Load(), nil
	}
	twoBlobs, err := blob.Open(ctx, blob.Options{
		Tiers: []config.Tier{{Path: t.TempDir(), Kind: "ssd"}}, Log: log,
		Space: func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 1 << 40, Free: 1 << 40}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	twoCache := cache.New(cache.Options{Blobs: twoBlobs, Server: two, Peer: dynTLS, Log: log})

	// Populate a pooled keep-alive peer connection presenting the initial certificate.
	if err := twoCache.Bring(t.Context(), digest1, int64(len(payload1)), []api.BlobSource{{Agent: one.AgentID(), URL: oneBase + digest1}}); err != nil {
		t.Fatalf("initial Bring: %v", err)
	}
	if got := handshakes.Load(); got != 1 {
		t.Fatalf("initial handshakes = %d, want 1", got)
	}

	// Renew peer two's certificate, swap the dynamic PeerTLS cert, and retire the old serial on the server.
	newKey, newCSR, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	var renewed api.RenewResponse
	if _, err := two.Do(t.Context(), http.MethodPost, "/agent/v1/renew", api.RenewRequest{CSR: newCSR}, &renewed); err != nil {
		t.Fatal(err)
	}
	newPair, err := tls.X509KeyPair([]byte(renewed.Certificate), []byte(newKey))
	if err != nil {
		t.Fatal(err)
	}
	curCert.Store(&newPair)
	newClientTLS, err := pki.ClientTLS(renewed.CA, func() (*tls.Certificate, error) { return &newPair, nil })
	if err != nil {
		t.Fatal(err)
	}
	newCtrl := &httpjson.Client{HTTP: &http.Client{Transport: &http.Transport{TLSClientConfig: newClientTLS}}, Base: s.base}
	if _, err := newCtrl.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, nil); err != nil {
		t.Fatal(err)
	}

	// Bring must recover from the 403 on the reused retired-cert connection with exactly one fresh handshake.
	if err := twoCache.Bring(t.Context(), digest2, int64(len(payload2)), []api.BlobSource{{Agent: one.AgentID(), URL: oneBase + digest2}}); err != nil {
		t.Fatalf("Bring after cert rotation: %v", err)
	}
	if got := handshakes.Load(); got != 2 {
		t.Fatalf("handshakes after rotation recovery = %d, want 2", got)
	}
	f, err := twoBlobs.Open(digest2)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(payload2))
	_, err = f.ReadAt(got, 0)
	f.Close()
	if err != nil || !bytes.Equal(got, payload2) {
		t.Fatalf("brought after rotation = (%q, %v), want %q", got, err, payload2)
	}
}

func TestCachePeerRejectsDeposedPGLeader(t *testing.T) {
	for _, missing := range []bool{false, true} {
		name := "existing_peer"
		if missing {
			name = "missing_peer"
		}
		t.Run(name, func(t *testing.T) {
			dsn := storetest.PostgresURL(t)
			keyFile := filepath.Join(t.TempDir(), "master.key")
			s, done := startPGServer(t, dsn, keyFile, nil, nil, true)
			caller := s.machine("caller", api.Facts{})
			peer := s.machine("peer", api.Facts{})
			_, peerID, peerSerial := peerCertSnapshot(t, peer)

			// Confirm the check succeeds while this server leads.
			var out api.PeerCheckResponse
			if _, err := caller.Do(t.Context(), http.MethodPost, api.PeerCheckPath, api.PeerCheckRequest{AgentID: peerID, CertSerial: peerSerial}, &out); err != nil || !out.Allowed {
				t.Fatalf("leader peer check = (%+v, %v), want allowed", out, err)
			}

			ctrl := pgConnect(t, dsn)
			replaceLeadToken(t, ctrl, "taken-over-peer-check")

			req := api.PeerCheckRequest{AgentID: peerID, CertSerial: peerSerial}
			if missing {
				req.AgentID = "agt_missing"
			}
			var resp api.PeerCheckResponse
			_, err := caller.Do(t.Context(), http.MethodPost, api.PeerCheckPath, req, &resp)
			if !httpjson.IsCode(err, api.CodeNotLeader) {
				t.Errorf("deposed leader peer check(%+v) = (%+v, %v), want not_leader", req, resp, err)
			}

			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("server did not stop after leadership loss")
			}
		})
	}

	t.Run("missing_caller", func(t *testing.T) {
		dsn := storetest.PostgresURL(t)
		keyFile := filepath.Join(t.TempDir(), "master.key")
		s, done := startPGServer(t, dsn, keyFile, nil, nil, true)
		peer := s.machine("peer", api.Facts{})
		_, peerID, peerSerial := peerCertSnapshot(t, peer)

		// Mint a valid CA-signed client cert absent from s's in-memory fleet,
		// matching an agent enrolled on a new primary.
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
		conf, err := pki.ClientTLS(s.ca.PEM(), func() (*tls.Certificate, error) { return &pair, nil })
		if err != nil {
			t.Fatal(err)
		}
		tr := &http.Transport{TLSClientConfig: conf}
		t.Cleanup(tr.CloseIdleConnections)
		unknown := &httpjson.Client{HTTP: &http.Client{Transport: tr}, Base: s.base}

		req := api.PeerCheckRequest{AgentID: peerID, CertSerial: peerSerial}
		if _, err := unknown.Do(t.Context(), http.MethodPost, api.PeerCheckPath, req, &api.PeerCheckResponse{}); !httpjson.IsCode(err, api.CodeRemoved) {
			t.Fatalf("missing caller while leading = %v, want %s", err, api.CodeRemoved)
		}

		ctrl := pgConnect(t, dsn)
		replaceLeadToken(t, ctrl, "taken-over-peer-missing-caller")
		select {
		case <-done:
			t.Fatal("watchdog stopped server prematurely")
		default:
		}
		if _, err := unknown.Do(t.Context(), http.MethodPost, api.PeerCheckPath, req, &api.PeerCheckResponse{}); !httpjson.IsCode(err, api.CodeNotLeader) {
			t.Fatalf("missing caller on deposed leader = %v, want %s", err, api.CodeNotLeader)
		}
	})

	t.Run("unauthorized_caller", func(t *testing.T) {
		dsn := storetest.PostgresURL(t)
		keyFile := filepath.Join(t.TempDir(), "master.key")
		s, done := startPGServer(t, dsn, keyFile, nil, nil, true)
		caller := s.machine("caller", api.Facts{})
		callerSnap, _, _ := peerCertSnapshot(t, caller)
		peer := s.machine("peer", api.Facts{})
		_, peerID, peerSerial := peerCertSnapshot(t, peer)

		// Rotate caller's certificate and retire the old serial on the server so
		// the old client cert triggers 401 unauthorized in s.agent.
		newKey, newCSR, err := pki.NewKey()
		if err != nil {
			t.Fatal(err)
		}
		var renewed api.RenewResponse
		if _, err := caller.Do(t.Context(), http.MethodPost, "/agent/v1/renew", api.RenewRequest{CSR: newCSR}, &renewed); err != nil {
			t.Fatal(err)
		}
		newPair, err := tls.X509KeyPair([]byte(renewed.Certificate), []byte(newKey))
		if err != nil {
			t.Fatal(err)
		}
		newClientTLS, err := pki.ClientTLS(renewed.CA, func() (*tls.Certificate, error) { return &newPair, nil })
		if err != nil {
			t.Fatal(err)
		}
		newCtrl := &httpjson.Client{HTTP: &http.Client{Transport: &http.Transport{TLSClientConfig: newClientTLS}}, Base: s.base}
		if _, err := newCtrl.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, nil); err != nil {
			t.Fatal(err)
		}

		oldClientTLS, err := pki.ClientTLS(renewed.CA, func() (*tls.Certificate, error) { return callerSnap.GetCertificate(nil) })
		if err != nil {
			t.Fatal(err)
		}
		oldTr := &http.Transport{TLSClientConfig: oldClientTLS}
		t.Cleanup(oldTr.CloseIdleConnections)
		oldCaller := &httpjson.Client{HTTP: &http.Client{Transport: oldTr}, Base: s.base}

		req := api.PeerCheckRequest{AgentID: peerID, CertSerial: peerSerial}
		if _, err := oldCaller.Do(t.Context(), http.MethodPost, api.PeerCheckPath, req, &api.PeerCheckResponse{}); !httpjson.IsCode(err, api.CodeUnauthorized) {
			t.Fatalf("retired caller while leading = %v, want %s", err, api.CodeUnauthorized)
		}

		ctrl := pgConnect(t, dsn)
		replaceLeadToken(t, ctrl, "taken-over-peer-unauthorized-caller")
		select {
		case <-done:
			t.Fatal("watchdog stopped server prematurely")
		default:
		}
		if _, err := oldCaller.Do(t.Context(), http.MethodPost, api.PeerCheckPath, req, &api.PeerCheckResponse{}); !httpjson.IsCode(err, api.CodeNotLeader) {
			t.Fatalf("retired caller on deposed leader = %v, want %s", err, api.CodeNotLeader)
		}
	})

	for _, missing := range []bool{false, true} {
		name := "post_db_read_existing_peer"
		if missing {
			name = "post_db_read_missing_peer"
		}
		t.Run(name, func(t *testing.T) {
			dsn := storetest.PostgresURL(t)
			keyFile := filepath.Join(t.TempDir(), "master.key")
			s, done := startPGServer(t, dsn, keyFile, nil, nil, true)
			caller := s.machine("caller", api.Facts{})
			peer := s.machine("peer", api.Facts{})
			_, peerID, peerSerial := peerCertSnapshot(t, peer)

			// Block s.db.Agent on agents without locking kv so pre-read CheckLead
			// succeeds, takeover commits while the read is paused, and the
			// post-DB-read CheckLead must catch the loss of leadership.
			lockConn := pgConnect(t, dsn)
			if _, err := lockConn.Exec(t.Context(), "BEGIN"); err != nil {
				t.Fatal(err)
			}
			if _, err := lockConn.Exec(t.Context(), "LOCK TABLE agents IN ACCESS EXCLUSIVE MODE"); err != nil {
				t.Fatal(err)
			}
			defer func() { _, _ = lockConn.Exec(context.Background(), "ROLLBACK") }()

			req := api.PeerCheckRequest{AgentID: peerID, CertSerial: peerSerial}
			if missing {
				req.AgentID = "agt_missing"
			}
			errCh := make(chan error, 1)
			go func() {
				var resp api.PeerCheckResponse
				_, err := caller.Do(t.Context(), http.MethodPost, api.PeerCheckPath, req, &resp)
				errCh <- err
			}()

			ctrl := pgConnect(t, dsn)
			eventually(t, "cachePeer waiting on agents table", func() bool {
				var waiting bool
				if err := ctrl.QueryRow(t.Context(), `
					SELECT EXISTS (
						SELECT 1 FROM pg_stat_activity
						WHERE datname = current_database()
						  AND wait_event_type = 'Lock'
						  AND query LIKE '%FROM agents%'
					)`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				return waiting
			})
			replaceLeadToken(t, ctrl, "taken-over-post-db-read")
			if _, err := lockConn.Exec(t.Context(), "COMMIT"); err != nil {
				t.Fatal(err)
			}

			select {
			case err := <-errCh:
				if !httpjson.IsCode(err, api.CodeNotLeader) {
					t.Fatalf("post-DB-read takeover peer check(%+v) = %v, want %s", req, err, api.CodeNotLeader)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("timed out waiting for peer check response")
			}
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("server did not stop after leadership loss")
			}
		})
	}
}
