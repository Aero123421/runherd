// Package clienttest provides fixtures for the local admin API.
package clienttest

import (
	"os"
	"runtime"
	"testing"
)

// SocketDir leaves room for server/admin.sock in the 104-byte Unix socket
// path on macOS. A test name inside t.TempDir can use up that space alone.
func SocketDir(t testing.TB) string {
	t.Helper()
	base := os.TempDir()
	if runtime.GOOS != "windows" && len(base) > 70 {
		base = "/tmp"
	}
	dir, err := os.MkdirTemp(base, "rh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}
