// Package guestbin carries the runherd-guest programs that an agent puts into its
// VMs. scripts/build.sh builds them and shows them to the compiler as if they
// were in bin, for the platforms that the target system can run as guests.
package guestbin

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/private"
)

//go:embed all:bin
var files embed.FS

func name(p api.Platform) string { return fmt.Sprintf("runherd-guest-%s-%s", p.OS, p.Arch) }

// Extract writes the program for a platform to dir and returns its path. It does
// nothing when it is there already.
func Extract(dir string, p api.Platform) (string, error) { return extract(files, dir, p) }

func extract(files fs.FS, dir string, p api.Platform) (string, error) {
	data, err := fs.ReadFile(files, "bin/"+name(p))
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("this build of runherd contains no guest helper for %s; build it with `make`", p)
	}
	if err != nil {
		return "", err
	}
	// The digest in the name tells versions apart and finds half-written files,
	// because the name appears only after the content. Verify the full digest
	// before reusing an existing file so same-size corruption cannot persist.
	sum := sha256.Sum256(data)
	path := filepath.Join(dir, name(p)+"-"+hex.EncodeToString(sum[:8]))
	if matchesDigest(path, sum, int64(len(data))) {
		return path, nil
	}
	if err := private.Dir(dir); err != nil {
		return "", err
	}
	if err := private.Write(path, data); err != nil {
		return "", err
	}
	old, _ := filepath.Glob(filepath.Join(dir, name(p)+"-*"))
	for _, o := range old {
		if !strings.HasPrefix(o, path) {
			os.Remove(o)
		}
	}
	return path, nil
}

func matchesDigest(path string, want [sha256.Size]byte, wantSize int64) bool {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() != wantSize {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	fst, err := f.Stat()
	if err != nil || !os.SameFile(st, fst) || !fst.Mode().IsRegular() || fst.Size() != wantSize {
		return false
	}
	h := sha256.New()
	if n, err := io.Copy(h, f); err != nil || n != wantSize {
		return false
	}
	return bytes.Equal(h.Sum(nil), want[:])
}
