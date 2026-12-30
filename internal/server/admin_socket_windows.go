package server

import "net"

// adminPeer has no answer here: Windows does not say who opened a socket.
func adminPeer(net.Conn) string { return "unknown" }
