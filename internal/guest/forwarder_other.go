//go:build !linux

package guest

import (
	"context"
	"net"
)

func listenForwarder(ctx context.Context, addr string) (net.Listener, error) {
	var lc net.ListenConfig
	return lc.Listen(ctx, "tcp", addr)
}
