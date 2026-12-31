//go:build unix

package gitlab

import (
	"fmt"
	"os"
	"syscall"
)

func readAccessFile(path string) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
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
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return "", fmt.Errorf("%s has permissions %04o; must not be accessible to group or others (run chmod 600 %q)", path, perm, path)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid != uint32(os.Geteuid()) {
		return "", fmt.Errorf("%s is owned by uid %d, want %d", path, st.Uid, os.Geteuid())
	}
	return readBoundedAccess(f, path, info.Size())
}
