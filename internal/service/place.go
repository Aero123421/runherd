//go:build !darwin

package service

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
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
	path := filepath.Join(dir, name)
	next, err := os.OpenFile(path+".new", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(next, src)
	// A file that was left there keeps its old rights, and a umask takes some away.
	if err = errors.Join(err, next.Chmod(0o755), next.Close()); err != nil {
		return "", err
	}
	// Windows cannot replace or remove a program that runs, only rename it, and the one
	// from the time before may still run as well.
	old, _ := filepath.Glob(path + ".*.old")
	for _, f := range old {
		_ = os.Remove(f)
	}
	_ = os.Rename(path, fmt.Sprintf("%s.%d.old", path, time.Now().UnixNano()))
	return path, os.Rename(path+".new", path)
}
