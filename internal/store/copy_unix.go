//go:build unix

package store

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func createPrivateFile(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

func syncSnapshot(path string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return errors.Join(err, f.Close())
	}
	if !info.Mode().IsRegular() {
		return errors.Join(&os.PathError{Op: "copy", Path: path, Err: errors.New("not a regular file")}, f.Close())
	}
	if info.Mode().Perm() != 0o600 {
		if err := f.Chmod(0o600); err != nil {
			return errors.Join(err, f.Close())
		}
	}
	return errors.Join(f.Sync(), f.Close())
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil && (errors.Is(syncErr, unix.EINVAL) || errors.Is(syncErr, unix.EROFS) ||
		errors.Is(syncErr, unix.ENOTSUP) || errors.Is(syncErr, unix.EOPNOTSUPP) || errors.Is(syncErr, unix.EBADF)) {
		syncErr = nil
	}
	return errors.Join(syncErr, closeErr)
}

func linkNoReplace(from, to string) error {
	fromInfo, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if err := os.Link(from, to); err != nil {
		return err
	}
	if err := os.Remove(from); err != nil {
		if rmErr := removeStagedMatch(fromInfo, to); rmErr != nil {
			return fmt.Errorf("remove staging link after publishing %s: %w", to, errors.Join(err, rmErr))
		}
		return fmt.Errorf("remove staging link for %s (destination rolled back): %w", to, err)
	}
	return nil
}
