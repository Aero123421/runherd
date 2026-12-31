package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func openTestBox(t *testing.T) *secrets.Box {
	t.Helper()
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	return box
}

func TestExistsAndOpenAtomicInitialization(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.Store) {
		ctx := t.Context()
		box := openTestBox(t)

		// Fresh DB: Exists reports false and writes nothing.
		exists, err := Exists(ctx, db, box)
		if err != nil || exists {
			t.Fatalf("Exists(fresh) = (%v, %v), want (false, nil)", exists, err)
		}
		vals, err := db.GetValues(ctx, keyCA, keySigning, keyInitialized)
		if err != nil {
			t.Fatal(err)
		}
		if len(vals) != 0 {
			t.Fatalf("Exists wrote keys on fresh DB: %v", vals)
		}

		// Open creates all three keys atomically.
		ca, err := Open(ctx, db, box)
		if err != nil {
			t.Fatal(err)
		}
		vals, err = db.GetValues(ctx, keyCA, keySigning, keyInitialized)
		if err != nil {
			t.Fatal(err)
		}
		if len(vals) != 3 {
			t.Fatalf("after Open expected 3 PKI keys, got %d", len(vals))
		}
		exists, err = Exists(ctx, db, box)
		if err != nil || !exists {
			t.Fatalf("Exists(initialized) = (%v, %v), want (true, nil)", exists, err)
		}
		again, err := Open(ctx, db, box)
		if err != nil {
			t.Fatal(err)
		}
		if again.Fingerprint() != ca.Fingerprint() || again.SigningKey() != ca.SigningKey() {
			t.Fatalf("Open changed existing PKI identity")
		}
	})
}

func TestOpenAndExistsFailClosedOnPartialOrMarkerOnlyState(t *testing.T) {
	cases := []struct {
		name    string
		drop    []string
		wantErr string
	}{
		{name: "missing_signing_with_marker", drop: []string{keySigning}, wantErr: keySigning},
		{name: "missing_ca_with_marker", drop: []string{keyCA}, wantErr: keyCA},
		{name: "missing_signing_without_marker", drop: []string{keySigning, keyInitialized}, wantErr: keySigning},
		{name: "missing_ca_without_marker", drop: []string{keyCA, keyInitialized}, wantErr: keyCA},
		{name: "marker_only", drop: []string{keyCA, keySigning}, wantErr: keyInitialized},
	}

	storetest.Each(t, func(t *testing.T, db *store.Store) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ctx := t.Context()
				box := openTestBox(t)

				// Clean slate per subtest inside the same database.
				for _, k := range []string{keyCA, keySigning, keyInitialized} {
					if err := db.Set(ctx, k, nil); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := Open(ctx, db, box); err != nil {
					t.Fatal(err)
				}
				for _, k := range tc.drop {
					if err := db.Set(ctx, k, nil); err != nil {
						t.Fatal(err)
					}
				}
				before, err := db.GetValues(ctx, keyCA, keySigning, keyInitialized)
				if err != nil {
					t.Fatal(err)
				}

				if exists, err := Exists(ctx, db, box); err == nil || exists || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Exists = (%v, %v), want error mentioning %q", exists, err, tc.wantErr)
				}
				if _, err := Open(ctx, db, box); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Open = %v, want error mentioning %q", err, tc.wantErr)
				}

				// Keys must not have been regenerated or altered.
				after, err := db.GetValues(ctx, keyCA, keySigning, keyInitialized)
				if err != nil {
					t.Fatal(err)
				}
				if len(after) != len(before) {
					t.Fatalf("PKI key count changed on failure: before=%d after=%d", len(before), len(after))
				}
				for k, v := range before {
					if string(after[k]) != string(v) {
						t.Fatalf("key %s mutated on fail-closed error", k)
					}
				}
			})
		}
	})
}

func TestUpgradeBackfillsMarkerAndStandbyExistsStaysReadOnly(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.Store) {
		ctx := t.Context()
		box := openTestBox(t)

		created, err := Open(ctx, db, box)
		if err != nil {
			t.Fatal(err)
		}
		// Simulate a pre-upgrade DB: both keys present, marker absent.
		if err := db.Set(ctx, keyInitialized, nil); err != nil {
			t.Fatal(err)
		}

		// Standby read-only Exists succeeds without writing the marker.
		exists, err := Exists(ctx, db, box)
		if err != nil || !exists {
			t.Fatalf("Exists(upgrade) = (%v, %v), want (true, nil)", exists, err)
		}
		vals, err := db.GetValues(ctx, keyCA, keySigning, keyInitialized)
		if err != nil {
			t.Fatal(err)
		}
		if _, hasMarker := vals[keyInitialized]; hasMarker {
			t.Fatal("Exists wrote initialization marker during read-only check")
		}

		// Leader Open preserves both keys and backfills the marker.
		loaded, err := Open(ctx, db, box)
		if err != nil {
			t.Fatal(err)
		}
		if loaded.Fingerprint() != created.Fingerprint() || loaded.SigningKey() != created.SigningKey() {
			t.Fatal("Open changed pre-upgrade CA or signing key")
		}
		vals, err = db.GetValues(ctx, keyCA, keySigning, keyInitialized)
		if err != nil {
			t.Fatal(err)
		}
		if _, hasMarker := vals[keyInitialized]; !hasMarker {
			t.Fatal("Open did not backfill initialization marker for upgraded DB")
		}

		// After backfill, deleting both keys fails closed.
		if err := db.Set(ctx, keyCA, nil); err != nil {
			t.Fatal(err)
		}
		if err := db.Set(ctx, keySigning, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(ctx, db, box); err == nil {
			t.Fatal("Open regenerated keys after marker was backfilled and both keys were deleted")
		}
	})
}

func TestExistsChecksSigningKeyDecryption(t *testing.T) {
	ctx := t.Context()
	db := storetest.Open(t)
	box := openTestBox(t)
	otherBox := openTestBox(t)

	if _, err := Open(ctx, db, box); err != nil {
		t.Fatal(err)
	}
	wrong, err := otherBox.Seal(keySigning, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Set(ctx, keySigning, wrong); err != nil {
		t.Fatal(err)
	}
	if exists, err := Exists(ctx, db, box); err == nil || exists || !strings.Contains(err.Error(), "master key") {
		t.Fatalf("Exists = (%v, %v), want master key error", exists, err)
	}
}

func TestOpenConcurrentInitReturnsSameCA(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.Store) {
		ctx := t.Context()
		box := openTestBox(t)

		const n = 4
		results := make([]*CA, n)
		errs := make([]error, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range n {
			wg.Go(func() {
				<-start
				results[i], errs[i] = Open(ctx, db, box)
			})
		}
		close(start)
		wg.Wait()

		for i := range n {
			if errs[i] != nil {
				t.Fatalf("goroutine %d failed: %v", i, errs[i])
			}
			if results[i].Fingerprint() != results[0].Fingerprint() || results[i].SigningKey() != results[0].SigningKey() {
				t.Fatalf("goroutine %d returned different CA identity", i)
			}
		}
	})
}

func TestStorePutValuesIfAbsentAtomicity(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.Store) {
		ctx := t.Context()

		if err := db.Set(ctx, "k.b", []byte("existing")); err != nil {
			t.Fatal(err)
		}
		err := db.PutValuesIfAbsent(ctx, map[string][]byte{
			"k.a": []byte("new-a"),
			"k.b": []byte("new-b"),
			"k.c": []byte("new-c"),
		})
		if !errors.Is(err, store.ErrExists) {
			t.Fatalf("PutValuesIfAbsent = %v, want ErrExists", err)
		}
		vals, err := db.GetValues(ctx, "k.a", "k.b", "k.c")
		if err != nil {
			t.Fatal(err)
		}
		if len(vals) != 1 || string(vals["k.b"]) != "existing" {
			t.Fatalf("partial write or overwrite occurred: %v", vals)
		}
		if err := db.PutValuesIfAbsent(ctx, map[string][]byte{"lead.token": []byte("x")}); err == nil {
			t.Fatal("expected error for reserved lead.token key")
		}
		if err := db.PutValuesIfAbsent(ctx, map[string][]byte{"k.nil": nil}); err == nil {
			t.Fatal("expected error for nil value")
		}
	})
}

func TestParseCAHardening(t *testing.T) {
	makeCAPayload := func(t *testing.T, modify func(tmpl *x509.Certificate), parent *x509.Certificate, parentKey *ecdsa.PrivateKey) []byte {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          serial(""),
			Subject:               pkix.Name{CommonName: "Runherd CA"},
			NotBefore:             always,
			NotAfter:              time.Now().Add(caLife),
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
			BasicConstraintsValid: true,
			IsCA:                  true,
			MaxPathLenZero:        true,
		}
		if modify != nil {
			modify(tmpl)
		}
		signerCert := tmpl
		signerKey := key
		if parent != nil && parentKey != nil {
			signerCert = parent
			signerKey = parentKey
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, signerCert, key.Public(), signerKey)
		if err != nil {
			t.Fatal(err)
		}
		pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatal(err)
		}
		out, err := json.Marshal([2][]byte{der, pkcs8})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	parentKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	parentTmpl := &x509.Certificate{
		SerialNumber:          serial(""),
		Subject:               pkix.Name{CommonName: "Root"},
		NotBefore:             always,
		NotAfter:              time.Now().Add(caLife),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            1,
	}
	parentDER, err := x509.CreateCertificate(rand.Reader, parentTmpl, parentTmpl, parentKey.Public(), parentKey)
	if err != nil {
		t.Fatal(err)
	}
	parentCert, err := x509.ParseCertificate(parentDER)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name      string
		payload   []byte
		wantMatch string
	}{
		{
			name: "expired",
			payload: makeCAPayload(t, func(c *x509.Certificate) {
				c.NotAfter = time.Now().Add(-time.Hour)
			}, nil, nil),
			wantMatch: "expired",
		},
		{
			name: "not_yet_valid",
			payload: makeCAPayload(t, func(c *x509.Certificate) {
				c.NotBefore = time.Now().Add(24 * time.Hour)
				c.NotAfter = time.Now().Add(48 * time.Hour)
			}, nil, nil),
			wantMatch: "not yet valid",
		},
		{
			name: "inverted_validity",
			payload: makeCAPayload(t, func(c *x509.Certificate) {
				c.NotBefore = time.Now().Add(48 * time.Hour)
				c.NotAfter = time.Now().Add(24 * time.Hour)
			}, nil, nil),
			wantMatch: "validity window",
		},
		{
			name: "unbounded_path_len",
			payload: makeCAPayload(t, func(c *x509.Certificate) {
				c.MaxPathLenZero = false
				c.MaxPathLen = -1
			}, nil, nil),
			wantMatch: "pathLen=0",
		},
		{
			name: "positive_path_len",
			payload: makeCAPayload(t, func(c *x509.Certificate) {
				c.MaxPathLenZero = false
				c.MaxPathLen = 1
			}, nil, nil),
			wantMatch: "pathLen=0",
		},
		{
			name:      "not_self_signed",
			payload:   makeCAPayload(t, nil, parentCert, parentKey),
			wantMatch: "signature is invalid",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseCA(tc.payload); err == nil || !strings.Contains(err.Error(), tc.wantMatch) {
				t.Fatalf("parseCA = %v, want error containing %q", err, tc.wantMatch)
			}
		})
	}
}

func signCustomLeaf(t *testing.T, ca *CA, modify func(*x509.Certificate)) *tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial(""),
		Subject:      pkix.Name{CommonName: "agt-1"},
		NotBefore:    always,
		NotAfter:     time.Now().Add(AgentLife),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		URIs:         []*url.URL{{Scheme: agentScheme, Opaque: "agt-1"}},
	}
	modify(tmpl)
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, key.Public(), ca.key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

func TestAgentValidationHardening(t *testing.T) {
	ca := newCA(t)
	cases := []struct {
		name   string
		modify func(*x509.Certificate)
	}{
		{name: "not_yet_valid", modify: func(c *x509.Certificate) { c.NotBefore = time.Now().Add(time.Hour) }},
		{name: "inverted_window", modify: func(c *x509.Certificate) {
			c.NotBefore = time.Now().Add(2 * time.Hour)
			c.NotAfter = time.Now().Add(time.Hour)
		}},
		{name: "is_ca", modify: func(c *x509.Certificate) { c.BasicConstraintsValid = true; c.IsCA = true }},
		{name: "missing_digital_signature", modify: func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageKeyEncipherment }},
		{name: "missing_client_auth_eku", modify: func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pair := signCustomLeaf(t, ca, tc.modify)
			state := &tls.ConnectionState{PeerCertificates: []*x509.Certificate{pair.Leaf}}
			if id, ser := ca.Agent(state); id != "" || ser != "" {
				t.Fatalf("ca.Agent accepted %s: (%q, %q)", tc.name, id, ser)
			}
		})
	}

	// Valid agent cert issued by the CA is accepted.
	valid := signCustomLeaf(t, ca, func(*x509.Certificate) {})
	if id, ser := ca.Agent(&tls.ConnectionState{PeerCertificates: []*x509.Certificate{valid.Leaf}}); id != "agt-1" || ser == "" {
		t.Fatalf("ca.Agent rejected valid cert: (%q, %q)", id, ser)
	}
}

func TestPinPeerTLS(t *testing.T) {
	ca := newCA(t)
	srvCert := signCustomLeaf(t, ca, func(c *x509.Certificate) {
		c.URIs = []*url.URL{{Scheme: agentScheme, Opaque: "agt-server"}}
	})
	srvSerial := srvCert.Leaf.SerialNumber.Text(16)
	srvTLS, err := PeerTLS(ca.PEM(), func() (*tls.Certificate, error) { return srvCert, nil })
	if err != nil {
		t.Fatal(err)
	}
	cliBase, err := PeerTLS(ca.PEM(), agentCert(t, ca, "agt-client"))
	if err != nil {
		t.Fatal(err)
	}

	if PinPeerTLS(nil, "agt-server", srvSerial) != nil {
		t.Fatal("PinPeerTLS(nil) must return nil")
	}

	// Matching agent ID and serial (including uppercase hex) succeeds.
	for _, ser := range []string{"", srvSerial, strings.ToUpper(srvSerial)} {
		pinned := PinPeerTLS(cliBase, "agt-server", ser)
		if _, err1, err2 := handshake(srvTLS, pinned); err1 != nil || err2 != nil {
			t.Fatalf("pinned(id, %q) failed: server=%v client=%v", ser, err1, err2)
		}
	}

	// Mismatched ID or serial fails.
	for _, tc := range []struct {
		name   string
		id     string
		serial string
	}{
		{name: "wrong_id", id: "agt-other"},
		{name: "wrong_serial", id: "agt-server", serial: "1"},
		{name: "invalid_hex_serial", id: "agt-server", serial: "not-hex"},
		{name: "zero_serial", id: "agt-server", serial: "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pinned := PinPeerTLS(cliBase, tc.id, tc.serial)
			if _, err1, err2 := handshake(srvTLS, pinned); err1 == nil && err2 == nil {
				t.Fatalf("expected failure for %s", tc.name)
			}
		})
	}

	// Peer cert lacking ExtKeyUsageServerAuth is rejected by PinPeerTLS.
	clientOnly := signCustomLeaf(t, ca, func(c *x509.Certificate) {
		c.URIs = []*url.URL{{Scheme: agentScheme, Opaque: "agt-client-only"}}
		c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	})
	clientOnlyTLS, err := PeerTLS(ca.PEM(), func() (*tls.Certificate, error) { return clientOnly, nil })
	if err != nil {
		t.Fatal(err)
	}
	pinned := PinPeerTLS(cliBase, "agt-client-only", "")
	if _, err1, err2 := handshake(clientOnlyTLS, pinned); err1 == nil && err2 == nil {
		t.Fatal("PinPeerTLS accepted peer certificate without ExtKeyUsageServerAuth")
	}

	// Base PeerTLS rejects IsCA and non-digital-signature certs.
	for _, tc := range []struct {
		name   string
		modify func(*x509.Certificate)
	}{
		{name: "is_ca", modify: func(c *x509.Certificate) { c.BasicConstraintsValid = true; c.IsCA = true }},
		{name: "no_digital_sig", modify: func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageKeyEncipherment }},
	} {
		bad := signCustomLeaf(t, ca, tc.modify)
		badTLS, err := PeerTLS(ca.PEM(), func() (*tls.Certificate, error) { return bad, nil })
		if err != nil {
			t.Fatal(err)
		}
		if _, err1, err2 := handshake(srvTLS, badTLS); err1 == nil && err2 == nil {
			t.Fatalf("PeerTLS accepted %s", tc.name)
		}
	}

	// Original base config was not mutated by PinPeerTLS.
	if _, err1, err2 := handshake(srvTLS, cliBase); err1 != nil || err2 != nil {
		t.Fatalf("unpinned base config broken after PinPeerTLS: %v %v", err1, err2)
	}
}

func TestOpenAndExistsRefuseRegenerationOnPreexistingState(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.Store) {
		ctx := t.Context()
		box := openTestBox(t)

		// Fresh DB succeeds.
		if exists, err := Exists(ctx, db, box); err != nil || exists {
			t.Fatalf("Exists(fresh) = (%v, %v), want (false, nil)", exists, err)
		}
		if _, err := Open(ctx, db, box); err != nil {
			t.Fatalf("Open(fresh) = %v, want nil", err)
		}
		// Clean PKI keys back out for negative checks.
		for _, k := range []string{keyCA, keySigning, keyInitialized} {
			if err := db.Set(ctx, k, nil); err != nil {
				t.Fatal(err)
			}
		}

		// Non-empty audit table without PKI keys refuses Exists and Open.
		if err := db.AppendAudit(ctx, &api.AuditEvent{Actor: "token:admin", Action: "test"}); err != nil {
			t.Fatal(err)
		}
		if exists, err := Exists(ctx, db, box); err == nil || exists || !strings.Contains(err.Error(), "audit") {
			t.Fatalf("Exists(audit row without PKI) = (%v, %v), want error mentioning audit", exists, err)
		}
		if _, err := Open(ctx, db, box); err == nil || !strings.Contains(err.Error(), "audit") {
			t.Fatalf("Open(audit row without PKI) = %v, want error mentioning audit", err)
		}
		if err := db.DropAudit(ctx, 1<<30); err != nil {
			t.Fatal(err)
		}

		// Unrelated kv entry without PKI keys refuses Exists and Open.
		if err := db.Set(ctx, "paused", []byte("{}")); err != nil {
			t.Fatal(err)
		}
		if exists, err := Exists(ctx, db, box); err == nil || exists || !strings.Contains(err.Error(), "kv:paused") {
			t.Fatalf("Exists(paused without PKI) = (%v, %v), want error mentioning kv:paused", exists, err)
		}
		if _, err := Open(ctx, db, box); err == nil || !strings.Contains(err.Error(), "kv:paused") {
			t.Fatalf("Open(paused without PKI) = %v, want error mentioning kv:paused", err)
		}
		if err := db.Set(ctx, "paused", nil); err != nil {
			t.Fatal(err)
		}

		// Non-pristine / malformed / wrong-key / pristine-orphan audit.mark without
		// PKI keys all fail closed because audit.mark is now written atomically with
		// the PKI keys on first initialization.
		const auditMarkKey = "audit.mark"
		otherBox := openTestBox(t)
		badMarks := []struct {
			name string
			seal func() []byte
		}{
			{name: "pristine_empty", seal: func() []byte {
				b, err := box.Seal(auditMarkKey, []byte(`{"seq":0,"hash":""}`))
				if err != nil {
					t.Fatal(err)
				}
				return b
			}},
			{name: "nonzero_seq", seal: func() []byte {
				b, err := box.Seal(auditMarkKey, []byte(`{"seq":4,"hash":"abc"}`))
				if err != nil {
					t.Fatal(err)
				}
				return b
			}},
			{name: "damage_set", seal: func() []byte {
				b, err := box.Seal(auditMarkKey, []byte(`{"seq":0,"hash":"","damage":"tampered"}`))
				if err != nil {
					t.Fatal(err)
				}
				return b
			}},
			{name: "unknown_field", seal: func() []byte {
				b, err := box.Seal(auditMarkKey, []byte(`{"seq":0,"hash":"","extra":1}`))
				if err != nil {
					t.Fatal(err)
				}
				return b
			}},
			{name: "trailing_json", seal: func() []byte {
				b, err := box.Seal(auditMarkKey, []byte(`{"seq":0,"hash":""}{}`))
				if err != nil {
					t.Fatal(err)
				}
				return b
			}},
			{name: "corrupt_bytes", seal: func() []byte { return []byte("not-sealed") }},
			{name: "wrong_key", seal: func() []byte {
				b, err := otherBox.Seal(auditMarkKey, []byte(`{"seq":0,"hash":""}`))
				if err != nil {
					t.Fatal(err)
				}
				return b
			}},
		}
		for _, tc := range badMarks {
			t.Run(tc.name, func(t *testing.T) {
				sealed := tc.seal()
				if err := db.Set(ctx, auditMarkKey, sealed); err != nil {
					t.Fatal(err)
				}
				if exists, err := Exists(ctx, db, box); err == nil || exists || !strings.Contains(err.Error(), auditMarkKey) {
					t.Fatalf("Exists(%s) = (%v, %v), want error mentioning %s", tc.name, exists, err, auditMarkKey)
				}
				if _, err := Open(ctx, db, box); err == nil || !strings.Contains(err.Error(), auditMarkKey) {
					t.Fatalf("Open(%s) = %v, want error mentioning %s", tc.name, err, auditMarkKey)
				}
				if _, err := OpenWith(ctx, db, box, map[string][]byte{auditMarkKey: []byte("replacement")}); err == nil || !strings.Contains(err.Error(), auditMarkKey) {
					t.Fatalf("OpenWith(%s) = %v, want error mentioning %s", tc.name, err, auditMarkKey)
				}
				vals, err := db.GetValues(ctx, keyCA, keySigning, keyInitialized, auditMarkKey)
				if err != nil {
					t.Fatal(err)
				}
				if len(vals) != 1 || string(vals[auditMarkKey]) != string(sealed) {
					t.Fatalf("Open(%s) mutated DB state: %v", tc.name, vals)
				}
			})
		}
	})
}

func TestOpenWithAtomicInitialKeysAndStandbyConcurrency(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.Store) {
		ctx := t.Context()
		box := openTestBox(t)

		// Validation rejects reserved and nil initial entries before touching DB.
		for _, bad := range []map[string][]byte{
			{"": []byte("x")},
			{keyCA: []byte("x")},
			{keySigning: []byte("x")},
			{keyInitialized: []byte("x")},
			{"lead.token": []byte("x")},
			{"audit.mark": nil},
		} {
			if _, err := OpenWith(ctx, db, box, bad); err == nil {
				t.Fatalf("OpenWith(%v) succeeded, want error", bad)
			}
		}

		sealedMark, err := box.Seal("audit.mark", []byte(`{"seq":0,"hash":""}`))
		if err != nil {
			t.Fatal(err)
		}

		// Concurrent standby Exists checks during atomic OpenWith must never see
		// audit.mark without PKI keys or any transitional error.
		var wg sync.WaitGroup
		stop := make(chan struct{})
		standbyErrs := make(chan error, 8)
		for range 2 {
			wg.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
						if _, err := Exists(ctx, db, box); err != nil {
							select {
							case standbyErrs <- err:
							default:
							}
							return
						}
					}
				}
			})
		}

		ca, err := OpenWith(ctx, db, box, map[string][]byte{"audit.mark": sealedMark})
		close(stop)
		wg.Wait()
		if err != nil {
			t.Fatalf("OpenWith(fresh) = %v", err)
		}
		select {
		case err := <-standbyErrs:
			t.Fatalf("concurrent standby Exists saw transitional error: %v", err)
		default:
		}

		vals, err := db.GetValues(ctx, keyCA, keySigning, keyInitialized, "audit.mark")
		if err != nil {
			t.Fatal(err)
		}
		if len(vals) != 4 || string(vals["audit.mark"]) != string(sealedMark) {
			t.Fatalf("expected all 4 initial keys committed atomically, got keys=%d", len(vals))
		}

		// Existing initialized DB ignores initial (neither overwrites nor recreates).
		otherMark, err := box.Seal("audit.mark", []byte(`{"seq":9,"hash":"new"}`))
		if err != nil {
			t.Fatal(err)
		}
		again, err := OpenWith(ctx, db, box, map[string][]byte{"audit.mark": otherMark})
		if err != nil {
			t.Fatalf("OpenWith(existing) = %v", err)
		}
		if again.Fingerprint() != ca.Fingerprint() || again.SigningKey() != ca.SigningKey() {
			t.Fatal("OpenWith(existing) changed CA identity")
		}
		vals, err = db.GetValues(ctx, "audit.mark")
		if err != nil {
			t.Fatal(err)
		}
		if string(vals["audit.mark"]) != string(sealedMark) {
			t.Fatal("OpenWith(existing) overwrote existing audit.mark")
		}

		// Pre-upgrade DB (missing pki.initialized and missing audit.mark) backfills
		// only pki.initialized and does NOT recreate audit.mark.
		if err := db.Set(ctx, keyInitialized, nil); err != nil {
			t.Fatal(err)
		}
		if err := db.Set(ctx, "audit.mark", nil); err != nil {
			t.Fatal(err)
		}
		upgraded, err := OpenWith(ctx, db, box, map[string][]byte{"audit.mark": otherMark})
		if err != nil {
			t.Fatalf("OpenWith(pre-upgrade) = %v", err)
		}
		if upgraded.Fingerprint() != ca.Fingerprint() || upgraded.SigningKey() != ca.SigningKey() {
			t.Fatal("OpenWith(pre-upgrade) changed CA identity")
		}
		vals, err = db.GetValues(ctx, keyInitialized, "audit.mark")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := vals[keyInitialized]; !ok {
			t.Fatal("OpenWith(pre-upgrade) did not backfill pki.initialized")
		}
		if _, ok := vals["audit.mark"]; ok {
			t.Fatal("OpenWith(pre-upgrade) recreated missing audit.mark")
		}
	})
}

func TestOpenWithConcurrentInitReturnsSameCAAndMark(t *testing.T) {
	storetest.Each(t, func(t *testing.T, db *store.Store) {
		ctx := t.Context()
		box := openTestBox(t)

		const n = 4
		results := make([]*CA, n)
		errs := make([]error, n)
		marks := make([][]byte, n)
		for i := range n {
			var err error
			marks[i], err = box.Seal("audit.mark", []byte(`{"seq":0,"hash":""}`))
			if err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range n {
			wg.Go(func() {
				<-start
				results[i], errs[i] = OpenWith(ctx, db, box, map[string][]byte{"audit.mark": marks[i]})
			})
		}
		close(start)
		wg.Wait()

		for i := range n {
			if errs[i] != nil {
				t.Fatalf("goroutine %d failed: %v", i, errs[i])
			}
			if results[i].Fingerprint() != results[0].Fingerprint() || results[i].SigningKey() != results[0].SigningKey() {
				t.Fatalf("goroutine %d returned different CA identity", i)
			}
		}
		vals, err := db.GetValues(ctx, keyCA, keySigning, keyInitialized, "audit.mark")
		if err != nil {
			t.Fatal(err)
		}
		if len(vals) != 4 {
			t.Fatalf("expected 4 keys after concurrent OpenWith, got %d", len(vals))
		}
		matched := false
		for _, m := range marks {
			if string(vals["audit.mark"]) == string(m) {
				matched = true
				break
			}
		}
		if !matched {
			t.Fatal("stored audit.mark does not match any racer's sealed mark")
		}
	})
}
