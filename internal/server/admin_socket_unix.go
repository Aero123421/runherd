//go:build !windows

package server

import (
	"net"
	"os/user"
	"strconv"
)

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
