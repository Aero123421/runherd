// Package guestbin carries the runherd-guest programs that an agent puts into its
// VMs. scripts/build.sh builds them and shows them to the compiler as if they
// were in bin, for the platforms that the target system can run as guests.
package guestbin

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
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
	// because the name appears only after the content.
	sum := sha256.Sum256(data)
	path := filepath.Join(dir, name(p)+"-"+hex.EncodeToString(sum[:8]))
	if st, err := os.Stat(path); err == nil && st.Size() == int64(len(data)) {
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
