package vm

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ReadStateDir treats missing VM storage as empty but keeps an unreadable
// directory from looking empty during cleanup, migration or image pruning.
func ReadStateDir(dir string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(dir)
	if !errors.Is(err, os.ErrNotExist) {
		return entries, err
	}
	// On Windows ENOTDIR is ERROR_PATH_NOT_FOUND. A regular file at the
	// requested path or in a parent must still stop the operation.
	if _, statErr := os.Lstat(dir); statErr == nil {
		return nil, fmt.Errorf("cannot list existing VM path %s: %w", dir, err)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	for parent := filepath.Dir(dir); parent != dir; parent = filepath.Dir(parent) {
		info, statErr := os.Stat(parent)
		if statErr == nil {
			if !info.IsDir() {
				return nil, fmt.Errorf("%s is not a directory", parent)
			}
			break
		}
		if !errors.Is(statErr, os.ErrNotExist) {
			return nil, statErr
		}
		dir = parent
	}
	return nil, nil
}
