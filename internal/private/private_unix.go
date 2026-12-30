//go:build unix

package private

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// Dir makes a directory for the current user only, unless it exists. If those above
// it are missing as well, everybody may enter them, whatever the umask says: other
// accounts may get directories of their own there.
func Dir(path string) error {
	var above []string
	for p := filepath.Dir(path); ; p = filepath.Dir(p) {
		if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
			break
		}
		above = append(above, p)
	}
	err := os.MkdirAll(path, 0o700)
	for _, p := range above {
		if e := os.Chmod(p, 0o755); err == nil {
			err = e
		}
	}
	return err
}
