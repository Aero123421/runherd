//go:build !darwin && !windows

package service

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

func placeFile(self, dir, name string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	src, err := os.Open(self)
	if err != nil {
		return "", err
	}
	defer src.Close()

	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()

	var tmpName string
	var tmp *os.File
	for range 5 {
		tok, err := randomToken()
		if err != nil {
			return "", err
		}
		candidate := ".runherd." + tok + ".tmp"
		f, err := root.OpenFile(candidate, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		tmpName, tmp = candidate, f
		break
	}
	if tmp == nil {
		return "", errors.New("could not create a unique temporary file")
	}

	renamed := false
	defer func() {
		if !renamed {
			_ = root.Remove(tmpName)
		}
	}()

	_, err = copyVerified(tmp, src)
	if err == nil {
		// Apply final permissions on the open fd so umask and path races cannot interfere.
		err = tmp.Chmod(0o755)
	}
	if err == nil {
		info, statErr := tmp.Stat()
		if statErr != nil {
			err = statErr
		} else if !info.Mode().IsRegular() || info.Mode().Perm() != 0o755 {
			err = fmt.Errorf("staged executable mode is %#o, want 0755", info.Mode().Perm())
		}
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}

	// POSIX rename replaces name atomically without ever leaving the target missing.
	if err := root.Rename(tmpName, name); err != nil {
		return "", err
	}
	renamed = true
	syncDir(dir)
	return filepath.Join(dir, name), nil
}

func syncDir(dir string) {
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return
	}
	_ = f.Sync()
	_ = f.Close()
}
