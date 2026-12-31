// Package secrets encrypts what the server must keep but nobody may read from a
// database dump: the CA key, GitHub App keys, runner registrations.
package secrets

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/private"
)

const (
	keySize = 32
	version = 1
)

// Box seals and opens secrets with the master key.
type Box struct{ master []byte }

// Open reads the master key. When it is to be a file that does not exist yet and
// create is set, a new key is made.
func Open(ctx context.Context, src config.KeySource, create bool) (*Box, error) {
	if len(src.Command) > 0 {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, src.Command[0], src.Command[1:]...).Output()
		if err != nil {
			return nil, fmt.Errorf("master key command: %w", err)
		}
		return parse(out)
	}
	data, err := os.ReadFile(src.File)
	if errors.Is(err, fs.ErrNotExist) && create {
		return generate(src.File)
	}
	if err != nil {
		return nil, fmt.Errorf("master key: %w", err)
	}
	return parse(data)
}

func parse(data []byte) (*Box, error) {
	key, err := base64.StdEncoding.DecodeString(string(bytes.TrimSpace(data)))
	if err != nil || len(key) != keySize {
		return nil, errors.New("master key: expected 32 bytes in base64")
	}
	return &Box{master: key}, nil
}

func generate(path string) (*Box, error) {
	key := make([]byte, keySize)
	_, _ = rand.Read(key) // never fails
	if err := private.Dir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("master key: %w", err)
	}
	_, err = f.WriteString(base64.StdEncoding.EncodeToString(key) + "\n")
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return nil, fmt.Errorf("master key: %w", err)
	}
	return &Box{master: key}, nil
}

func (b *Box) aead(purpose string) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, b.master, nil, "runherd/"+purpose, keySize)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// Seal encrypts plain. purpose names what it is, such as "app/" plus the app's
// ID; the result opens only for the same purpose, so that sealed values cannot
// be swapped in the database.
func (b *Box) Seal(purpose string, plain []byte) ([]byte, error) {
	a, err := b.aead(purpose)
	if err != nil {
		return nil, err
	}
	return a.Seal([]byte{version}, nil, plain, []byte(purpose)), nil
}

// Open decrypts what Seal returned.
func (b *Box) Open(purpose string, sealed []byte) ([]byte, error) {
	if len(sealed) == 0 || sealed[0] != version {
		return nil, fmt.Errorf("secret %s: unknown format", purpose)
	}
	a, err := b.aead(purpose)
	if err != nil {
		return nil, err
	}
	plain, err := a.Open(nil, nil, sealed[1:], []byte(purpose))
	if err != nil {
		return nil, fmt.Errorf("secret %s cannot be opened: wrong master key, or the database was changed", purpose)
	}
	return plain, nil
}

// Hash is how tokens are stored. They are 256 random bits, so a plain hash is
// enough.
func Hash(token string) string {
	h := sha256.Sum256([]byte(token))
	return base64.RawURLEncoding.EncodeToString(h[:])
}
