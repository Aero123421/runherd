package server

import "golang.org/x/sys/unix"

// adminPeerID returns the user ID of the process that opened a connection.
func adminPeerID(fd int) (uint32, error) {
	c, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return 0, err
	}
	return c.Uid, nil
}
