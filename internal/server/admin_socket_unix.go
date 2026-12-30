//go:build !windows

package server

import (
	"net"
	"os"
	"os/user"
	"strconv"
)

// adminPrivate closes a directory to everybody but its owner.
func adminPrivate(dir string) error {
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm()&0o077 == 0 {
		return err
	}
	return os.Chmod(dir, 0o700)
}

// adminPeer names the user at the other end of a connection.
func adminPeer(c net.Conn) string {
	u, ok := c.(*net.UnixConn)
	if !ok {
		return "unknown"
	}
	raw, err := u.SyscallConn()
	if err != nil {
		return "unknown"
	}
	name := "unknown"
	_ = raw.Control(func(fd uintptr) {
		uid, err := adminPeerID(int(fd))
		if err != nil {
			return
		}
		name = strconv.FormatUint(uint64(uid), 10)
	})
	if u, err := user.LookupId(name); err == nil {
		name = u.Username
	}
	return name
}
