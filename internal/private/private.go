// Package private makes files and directories that nobody else on the machine can
// read.
package private

import (
	"errors"
	"os"
	"path/filepath"
)

// Write replaces a file so that a crash leaves either the old or the new one. Its
// directory must be private already.
func Write(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}
