package hyperv

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"
)

// lease is what a guest without our helper learns by DHCP.
type lease struct {
	mac     net.HardwareAddr
	address netip.Prefix
	server  netip.Addr // also the gateway
	dns     []netip.Addr
	mtu     int
}

// Messages and options of DHCP, see RFC 2131 and 2132.
const (
	dhcpDiscover, dhcpOffer, dhcpRequest, dhcpAck, dhcpNak = 1, 2, 3, 5, 6

	optionMask, optionRouter, optionDNS, optionMTU = 1, 3, 6, 26
	optionRequested, optionLease, optionType       = 50, 51, 53
	optionServer, optionEnd                        = 54, 255
)

var dhcpCookie = []byte{99, 130, 83, 99}

// serveDHCP answers one guest until ctx ends.
func serveDHCP(ctx context.Context, conn net.PacketConn, l lease) {
	closeConn := sync.OnceFunc(func() { _ = conn.Close() })
	stop := context.AfterFunc(ctx, closeConn)
	defer func() {
		stop()
		closeConn()
	}()
	buf := make([]byte, 1500)
	for {
		n, _, err := conn.ReadFrom(buf)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			time.Sleep(100 * time.Millisecond) // Windows reports here what became of an earlier answer
			continue
		}
		answer, to := l.answer(buf[:n])
		if answer != nil {
			_, _ = conn.WriteTo(answer, net.UDPAddrFromAddrPort(netip.AddrPortFrom(to, 68)))
		}
	}
}

// answer returns the answer to a message and where it goes, or nil when there is
// none.
func (l lease) answer(q []byte) ([]byte, netip.Addr) {
	const fixed = 236 // bytes before the cookie
	selfAddr, serverAddr := l.address.Addr().Unmap(), l.server.Unmap()
	if !selfAddr.Is4() || !serverAddr.Is4() || len(l.mac) != 6 {
		return nil, netip.Addr{}
	}
	if len(q) < fixed+len(dhcpCookie) || q[0] != 1 || q[1] != 1 || q[2] != 6 ||
		!bytes.Equal(q[28:34], l.mac) || !bytes.Equal(q[fixed:fixed+4], dhcpCookie) {
		return nil, netip.Addr{}
	}
	options := map[byte][]byte{}
	for o := q[fixed+4:]; len(o) > 0 && o[0] != optionEnd; {
		if o[0] == 0 { // padding
			o = o[1:]
			continue
		}
		if len(o) < 2 || len(o) < 2+int(o[1]) {
			return nil, netip.Addr{}
		}
		options[o[0]] = o[2 : 2+int(o[1])]
		o = o[2+int(o[1]):]
	}
	self, server := selfAddr.AsSlice(), serverAddr.AsSlice()
	if s := options[optionServer]; s != nil && !bytes.Equal(s, server) {
		return nil, netip.Addr{} // it chose another server
	}
	var kind byte
	switch t := options[optionType]; {
	case len(t) != 1:
		return nil, netip.Addr{}
	case t[0] == dhcpDiscover:
		kind = dhcpOffer
	case t[0] == dhcpRequest:
		kind = dhcpAck
		// What it asks for is an option for a new address and a field for its own.
		asked := options[optionRequested]
		if asked != nil {
			if len(asked) != 4 {
				return nil, netip.Addr{}
			}
		} else {
			asked = q[12:16]
		}
		if !bytes.Equal(asked, self) {
			kind = dhcpNak
		}
	default:
		return nil, netip.Addr{}
	}

	a := make([]byte, fixed, 300)
	a[0], a[1], a[2] = 2, 1, 6
	copy(a[4:8], q[4:8])     // transaction
	copy(a[10:12], q[10:12]) // flags
	copy(a[28:44], q[28:44]) // MAC
	a = append(a, dhcpCookie...)
	add := func(option byte, value ...byte) { a = append(append(a, option, byte(len(value))), value...) }
	add(optionType, kind)
	add(optionServer, server...)
	if kind != dhcpNak {
		copy(a[12:16], q[12:16]) // the address that it uses already
		copy(a[16:20], self)
		add(optionLease, binary.BigEndian.AppendUint32(nil, 24*3600)...)
		add(optionMask, net.CIDRMask(l.address.Bits(), 32)...)
		add(optionRouter, server...)
		var dns []byte
		for _, d := range l.dns {
			d = d.Unmap()
			if d.Is4() && len(dns) <= 248 {
				dns = append(dns, d.AsSlice()...)
			}
		}
		if len(dns) > 0 {
			add(optionDNS, dns...)
		}
		if l.mtu >= 68 && l.mtu <= 65535 {
			add(optionMTU, binary.BigEndian.AppendUint16(nil, uint16(l.mtu))...)
		}
	}
	a = append(a, optionEnd)
	a = slices.Concat(a, make([]byte, max(0, 300-len(a)))) // BOOTP has a minimum

	// The guest has no address yet, but this machine knows its MAC address, so the
	// answer needs no broadcast unless the guest asks for one.
	to := selfAddr
	if q[10]&0x80 != 0 || kind == dhcpNak {
		to = netip.AddrFrom4([4]byte{255, 255, 255, 255})
	}
	return a, to
}
