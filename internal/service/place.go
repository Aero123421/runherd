//go:build !darwin

package service

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

// place returns the path of this program for a service to use. A service has more
// rights than most people on the machine, so its program must not lie where
// anybody can replace it, such as in a home directory. Then it is copied to dir.
func place(dir, name string, safe func(path string) bool) (string, error) {
	self, err := os.Executable()
	if err != nil || safe(self) {
		return self, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	src, err := os.Open(self)
	if err != nil {
		return "", err
	}
	defer src.Close()
	// A new file under a new name first: the old one may be running.
	path := filepath.Join(dir, name)
	next, err := os.OpenFile(path+".new", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(next, src)
	if err = errors.Join(err, next.Close()); err != nil {
		return "", err
	}
	_ = os.Remove(path + ".old")
	_ = os.Rename(path, path+".old")
	return path, os.Rename(path+".new", path)
}
