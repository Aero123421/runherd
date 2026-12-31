//go:build !unix

package gitlab

import (
	"fmt"
	"os"
)

func readAccessFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s must be a regular file", path)
	}
	return readBoundedAccess(f, path, info.Size())
}
