//go:build linux

package guest

import (
	"context"
	"net"
	"net/netip"
	"syscall"

	"golang.org/x/sys/unix"
)

func listenForwarder(ctx context.Context, addr string) (net.Listener, error) {
	lc := net.ListenConfig{}
	if host, _, err := net.SplitHostPort(addr); err == nil && host != "" && !isLoopback(host) {
		ip, ipErr := netip.ParseAddr(host)
		// systemd-networkd may momentarily remove vmIP before claimCard finishes.
		lc.Control = func(_, _ string, c syscall.RawConn) error {
			var sockErr error
			if err := c.Control(func(fd uintptr) {
				if ipErr == nil && ip.Unmap().Is6() {
					sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_FREEBIND, 1)
				} else {
					sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_FREEBIND, 1)
				}
			}); err != nil {
				return err
			}
			return sockErr
		}
	}
	return lc.Listen(ctx, "tcp", addr)
}
