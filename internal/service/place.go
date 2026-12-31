//go:build !darwin

package service

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// place returns the path of this program for a service to use. A service has more
// rights than most people on the machine, so its program must not lie where
// anybody can replace it, such as in a home directory. Then it is copied to dir.
func place(dir, name string, safe func(path string) bool) (string, error) {
	self, err := os.Executable()
	if err != nil || (safe != nil && safe(self)) {
		return self, err
	}
	if err := validatePlaceTarget(dir, name); err != nil {
		return "", err
	}
	return placeFile(self, dir, name)
}

func validatePlaceTarget(dir, name string) error {
	if dir == "" || strings.ContainsRune(dir, 0) {
		return errors.New("install directory must not be empty or contain NUL")
	}
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("install directory %q must be an absolute path", dir)
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, 0) {
		return fmt.Errorf("invalid executable name %q", name)
	}
	return nil
}

func randomToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// copyVerified copies src into dst while ensuring src is a non-empty regular
// file and dst ends up with the exact expected byte count flushed to disk.
func copyVerified(dst, src *os.File) (int64, error) {
	info, err := src.Stat()
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("source executable %s is not a regular file", src.Name())
	}
	want := info.Size()
	if want <= 0 {
		return 0, fmt.Errorf("source executable %s is empty", src.Name())
	}
	n, err := io.Copy(dst, io.LimitReader(src, want+1))
	if err != nil {
		return 0, err
	}
	if n != want {
		return 0, fmt.Errorf("copied %d bytes from %s, want %d", n, src.Name(), want)
	}
	if err := dst.Sync(); err != nil {
		return 0, err
	}
	dstInfo, err := dst.Stat()
	if err != nil {
		return 0, err
	}
	if !dstInfo.Mode().IsRegular() || dstInfo.Size() != want {
		return 0, fmt.Errorf("staged executable %s verification failed: size %d, want %d", dst.Name(), dstInfo.Size(), want)
	}
	return want, nil
}
