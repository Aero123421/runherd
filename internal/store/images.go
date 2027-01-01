package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

const schemaImages = `
CREATE TABLE images (id TEXT PRIMARY KEY, doc TEXT NOT NULL, name TEXT NOT NULL, created_at BIGINT NOT NULL);
`

// Image is one build of an image.
type Image struct {
	ID         string
	Name       string
	Platform   api.Platform
	Digest     string
	Size       int64
	Manifest   string
	Signature  string
	Recipe     string    // a hash of what it was made from; empty when a person imported it
	Active     bool      // new VMs use it
	RetiredAt  time.Time // when another build took its place
	RetiredSeq uint64    `json:",omitempty"` // monotonic retirement order within Name; 0 when never retired or pre-upgrade
	BuiltOn    string    // name of the machine
	CreatedAt  time.Time
}

// Retired also covers older records without a sequence and newer records
// whose retirement time was unavailable.
func (i *Image) Retired() bool {
	return i.RetiredSeq != 0 || !i.RetiredAt.IsZero()
}

var images = table[Image]{"images", func(v *Image) string { return v.ID }, []string{"name", "created_at"}, func(v *Image) []any { return []any{v.Name, ms(v.CreatedAt)} }}

func (s *Store) Images(ctx context.Context) ([]*Image, error) {
	return images.list(ctx, s, s.db, "ORDER BY name, created_at DESC")
}
func (s *Store) PutImage(ctx context.Context, i *Image) error { return images.put(ctx, s, s.db, i) }
func (s *Store) DeleteImage(ctx context.Context, id string) error {
	n, err := images.delete(ctx, s, s.db, "id = ?", id)
	if err == nil && n == 0 {
		return ErrNotFound
	}
	return err
}

func (s *Store) activateImage(ctx context.Context, id string, after func(querier) error) (*Image, error) {
	var out *Image
	err := s.tx(ctx, func(q querier) error {
		chosen, err := images.get(ctx, s, q, "id = ?", id)
		if err != nil {
			return err
		}
		rest := "WHERE name = ? ORDER BY id"
		if s.postgres {
			rest += " FOR UPDATE"
		}
		all, err := images.list(ctx, s, q, rest, chosen.Name)
		if err != nil {
			return err
		}
		var maxSeq uint64
		retiring := false
		for _, i := range all {
			if i.ID == id {
				out = i
			}
			if i.RetiredSeq > maxSeq {
				maxSeq = i.RetiredSeq
			}
			if i.Active && i.ID != id {
				retiring = true
			}
		}
		if out == nil {
			return ErrNotFound
		}
		var now time.Time
		var nextSeq uint64
		if retiring {
			now = s.now()
			nextSeq = maxSeq + 1
		}
		for _, i := range all {
			if want := i.ID == id; i.Active != want {
				i.Active, i.RetiredAt, i.RetiredSeq = want, time.Time{}, 0
				if !want {
					i.RetiredAt, i.RetiredSeq = now, nextSeq
				}
				doc, err := json.Marshal(i)
				if err != nil {
					return err
				}
				res, err := s.execOn(ctx, q, s.sql("UPDATE images SET doc = ?, name = ?, created_at = ? WHERE id = ?"), string(doc), i.Name, ms(i.CreatedAt), i.ID)
				if err != nil {
					return s.wrap(err)
				}
				if n, err := res.RowsAffected(); err != nil {
					return err
				} else if n == 0 {
					return ErrNotFound
				}
			}
		}
		if after != nil {
			return after(q)
		}
		return nil
	})
	return out, err
}

// ActivateImage makes one build the one that new VMs of its name use.
func (s *Store) ActivateImage(ctx context.Context, id string) (*Image, error) {
	return s.activateImage(ctx, id, nil)
}

// ActivateImageWithKV makes one build the one that new VMs of its name use and
// updates the named key-value entry in the same transaction. A nil value deletes
// the key.
func (s *Store) ActivateImageWithKV(ctx context.Context, id, key string, value []byte) (*Image, error) {
	if isReservedLeadKey(key) {
		return nil, fmt.Errorf("key %q is reserved", key)
	}
	return s.activateImage(ctx, id, func(q querier) error {
		if value == nil {
			_, err := s.execOn(ctx, q, s.sql("DELETE FROM kv WHERE id = ?"), key)
			return err
		}
		_, err := s.execOn(ctx, q, s.sql("INSERT INTO kv (id, value) VALUES (?, ?) ON CONFLICT (id) DO UPDATE SET value = excluded.value"), key, value)
		return err
	})
}
