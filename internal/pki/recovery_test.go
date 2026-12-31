package pki

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

func openTestPKIStore(t *testing.T) (*store.Store, *secrets.Box) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	box, err := secrets.Open(ctx, config.KeySource{File: filepath.Join(dir, "master.key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, "", filepath.Join(dir, store.File))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, box
}

func TestOpenExistingValid(t *testing.T) {
	ctx := t.Context()
	s, box := openTestPKIStore(t)
	created, err := Open(ctx, s, box)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := OpenExisting(ctx, s, box)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Fingerprint() != created.Fingerprint() {
		t.Fatalf("fingerprint = %q, want %q", loaded.Fingerprint(), created.Fingerprint())
	}
	msg := []byte("manifest")
	sig := loaded.Sign(msg)
	if err := Verify(created.SigningKey(), msg, sig); err != nil {
		t.Fatalf("signature from OpenExisting failed verification: %v", err)
	}
}

func TestOpenExistingRejectsBadSigningSeedLength(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed []byte
	}{
		{name: "empty", seed: []byte{}},
		{name: "short_16", seed: make([]byte, 16)},
		{name: "long_33", seed: make([]byte, 33)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, box := openTestPKIStore(t)
			if _, err := Open(ctx, s, box); err != nil {
				t.Fatal(err)
			}
			sealed, err := box.Seal(keySigning, tc.seed)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Set(ctx, keySigning, sealed); err != nil {
				t.Fatal(err)
			}
			if _, err := OpenExisting(ctx, s, box); err == nil {
				t.Fatalf("OpenExisting succeeded with %d-byte signing seed", len(tc.seed))
			} else if !strings.Contains(err.Error(), keySigning) || !strings.Contains(err.Error(), "seed length") {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestOpenExistingRejectsInvalidCAPayload(t *testing.T) {
	t.Run("bad_json", func(t *testing.T) {
		ctx := t.Context()
		s, box := openTestPKIStore(t)
		if _, err := Open(ctx, s, box); err != nil {
			t.Fatal(err)
		}
		sealed, err := box.Seal(keyCA, []byte("{not-json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Set(ctx, keyCA, sealed); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenExisting(ctx, s, box); err == nil || !strings.Contains(err.Error(), keyCA) {
			t.Fatalf("OpenExisting = %v, want error mentioning %s", err, keyCA)
		}
	})

	t.Run("mismatched_key", func(t *testing.T) {
		ctx := t.Context()
		s, box := openTestPKIStore(t)
		ca, err := Open(ctx, s, box)
		if err != nil {
			t.Fatal(err)
		}
		other, otherBox := openTestPKIStore(t)
		otherCA, err := Open(ctx, other, otherBox)
		if err != nil {
			t.Fatal(err)
		}
		key, err := x509.MarshalPKCS8PrivateKey(otherCA.key)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal([2][]byte{ca.cert.Raw, key})
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := box.Seal(keyCA, data)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Set(ctx, keyCA, sealed); err != nil {
			t.Fatal(err)
		}
		for _, open := range []func(context.Context, *store.Store, *secrets.Box) (*CA, error){OpenExisting, Open} {
			if _, err := open(ctx, s, box); err == nil || !strings.Contains(err.Error(), "do not match") {
				t.Fatalf("mismatched key: %v", err)
			}
		}
	})

	t.Run("non_signer_pkcs8_key", func(t *testing.T) {
		ctx := t.Context()
		s, box := openTestPKIStore(t)
		ca, err := Open(ctx, s, box)
		if err != nil {
			t.Fatal(err)
		}
		xKey, err := ecdh.X25519().GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		pkcs8, err := x509.MarshalPKCS8PrivateKey(xKey)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal([2][]byte{ca.cert.Raw, pkcs8})
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := box.Seal(keyCA, payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Set(ctx, keyCA, sealed); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenExisting(ctx, s, box); err == nil || !strings.Contains(err.Error(), keyCA) {
			t.Fatalf("OpenExisting = %v, want error mentioning %s", err, keyCA)
		}
	})
}
