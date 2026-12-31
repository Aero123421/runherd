package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Prepare creates a fresh, standalone, migrated SQLite database at path
// atomically without replacing any existing file, symlink, or companion
// sidecar file. Its parent directory must already exist and be private.
func Prepare(ctx context.Context, path string) (err error) {
	if err := validateCopyDest(path); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	rawDir, base := splitRawPath(path)
	realDir, err := filepath.EvalSymlinks(rawDir)
	if err != nil {
		return err
	}
	dir, err := filepath.Abs(realDir)
	if err != nil {
		return err
	}
	dstPath := filepath.Join(dir, base)
	if _, err := os.Lstat(dstPath); err == nil {
		return &os.PathError{Op: "prepare", Path: path, Err: os.ErrExist}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := checkNoDestSidecars(path, dstPath); err != nil {
		return err
	}
	tmpDir, err := os.MkdirTemp(dir, ".runherd-init-*")
	if err != nil {
		return err
	}
	defer func() {
		if rmErr := os.RemoveAll(tmpDir); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("remove database staging directory %s: %w", tmpDir, rmErr))
		}
	}()
	tmpPath := filepath.Join(tmpDir, File)
	s, err := Open(ctx, "", tmpPath)
	if err != nil {
		return err
	}
	var mode string
	err = s.db.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&mode)
	if err == nil && !strings.EqualFold(mode, "delete") {
		err = fmt.Errorf("prepare database %s: expected rollback journal mode, got %q", path, mode)
	}
	if err = errors.Join(err, s.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkNoSidecars(tmpPath); err != nil {
		return err
	}
	if err := syncPreparedFile(tmpPath); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := os.Lstat(dstPath); err == nil {
		return &os.PathError{Op: "prepare", Path: path, Err: os.ErrExist}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := checkNoDestSidecars(path, dstPath); err != nil {
		return err
	}
	if err := publishNoReplace(tmpPath, dstPath); err != nil {
		return err
	}
	return syncDir(dir)
}
