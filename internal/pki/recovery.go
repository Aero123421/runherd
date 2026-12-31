package pki

import (
	"context"
	"fmt"

	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

// OpenExisting loads an existing CA and signing key without generating new ones.
func OpenExisting(ctx context.Context, s *store.Store, box *secrets.Box) (*CA, error) {
	vals, err := s.GetValues(ctx, keyCA, keySigning)
	if err != nil {
		return nil, err
	}
	caPlain, err := openSealedValue(vals, box, keyCA)
	if err != nil {
		return nil, err
	}
	ca, err := parseCA(caPlain)
	if err != nil {
		return nil, err
	}
	seed, err := openSealedValue(vals, box, keySigning)
	if err != nil {
		return nil, err
	}
	if err := ca.setSigningSeed(seed); err != nil {
		return nil, err
	}
	return ca, nil
}

func openSealedValue(vals map[string][]byte, box *secrets.Box, key string) ([]byte, error) {
	sealed, ok := vals[key]
	if !ok {
		return nil, fmt.Errorf("recovery database is missing %s (wrong or uninitialized database)", key)
	}
	plain, err := box.Open(key, sealed)
	if err != nil {
		return nil, fmt.Errorf("recovery database %s cannot be opened with the configured master key: %w", key, err)
	}
	return plain, nil
}
