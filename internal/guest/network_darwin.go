package guest

import (
	"context"
	"errors"
	"net/netip"
	"syscall"

	"golang.org/x/net/route"

	"github.com/Aero123421/runherd/internal/api"
)

// Macs always give their VMs addresses by DHCP.
var errNoStatic = errors.New("static addresses are not supported on macOS")

func setAddress(context.Context, api.GuestNetwork) error { return errNoStatic }

func finishNetwork(context.Context, api.GuestNetwork) error { return errNoStatic }

func defaultGateway() (string, error) {
	b, err := route.FetchRIB(syscall.AF_INET, route.RIBTypeRoute, 0)
	if err != nil {
		return "", err
	}
	messages, err := route.ParseRIB(route.RIBTypeRoute, b)
	if err != nil {
		return "", err
	}
	for _, m := range messages {
		r, ok := m.(*route.RouteMessage)
		if !ok || r.Flags&syscall.RTF_GATEWAY == 0 || len(r.Addrs) <= syscall.RTAX_GATEWAY {
			continue
		}
		to, ok := r.Addrs[syscall.RTAX_DST].(*route.Inet4Addr)
		via, ok2 := r.Addrs[syscall.RTAX_GATEWAY].(*route.Inet4Addr)
		if ok && ok2 && to.IP == [4]byte{} {
			return netip.AddrFrom4(via.IP).String(), nil
		}
	}
	return "", errors.New("there is no default route yet")
}
