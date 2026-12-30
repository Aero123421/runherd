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

// Own is like Dir, but for a directory that nobody else has anything to do with. One
// that exists loses the rights that others had.
func Own(path string) error {
	if err := Dir(path); err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm()&0o077 == 0 {
		return err
	}
	return os.Chmod(path, 0o700)
}

func replace(from, to string) error { return os.Rename(from, to) }
