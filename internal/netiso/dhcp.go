//go:build linux

package netiso

import (
	"bytes"
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"os"
	"time"

	"golang.org/x/net/bpf"
	"golang.org/x/sys/unix"
)

// lease is what DHCP tells a guest.
type lease struct {
	mac       net.HardwareAddr
	guest     netip.Prefix // address and size of the network
	host      netip.Addr   // gateway, DNS server and DHCP server
	mtu       int
	serverMAC net.HardwareAddr
}

// ServeDHCP tells a guest its network configuration until ctx ends. It is for
// systems that nobody has told in another way. It listens on the guest's link
// itself, so it reaches nobody else and no firewall gets in the way.
func (n *Network) ServeDHCP(ctx context.Context, number int) error {
	link, err := net.InterfaceByName(LinkName(number))
	if err != nil {
		return err
	}
	l := lease{
		mac: n.mac(number), guest: netip.PrefixFrom(n.address(number), n.subnet.Bits()), host: n.host,
		mtu: link.MTU, serverMAC: link.HardwareAddr,
	}
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return err
	}
	socket := os.NewFile(uintptr(fd), "DHCP")
	defer socket.Close()
	if err := onlyDHCP(fd); err != nil {
		return err
	}
	ip := binary.NativeEndian.Uint16([]byte{unix.ETH_P_IP >> 8, unix.ETH_P_IP & 0xff}) // in network order
	if err := unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: ip, Ifindex: link.Index}); err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { _ = socket.SetReadDeadline(time.Now()) })()
	for frame := make([]byte, 2048); ctx.Err() == nil; {
		size, err := socket.Read(frame)
		if err != nil { // the link is down
			pause(ctx, time.Second)
			continue
		}
		if a := l.answer(frame[:size]); a != nil {
			_, _ = socket.Write(a) // the guest asks again when it gets lost
		}
	}
	return nil
}

// onlyDHCP makes the kernel pass on nothing but UDP packets to port 67, so that a
// guest's downloads cost nothing here.
func onlyDHCP(fd int) error {
	program, err := bpf.Assemble([]bpf.Instruction{
		bpf.LoadAbsolute{Off: 23, Size: 1}, // protocol
		bpf.JumpIf{Cond: bpf.JumpNotEqual, Val: unix.IPPROTO_UDP, SkipTrue: 6},
		bpf.LoadAbsolute{Off: 20, Size: 2}, // fragment
		bpf.JumpIf{Cond: bpf.JumpBitsSet, Val: 0x1fff, SkipTrue: 4},
		bpf.LoadMemShift{Off: 14}, // length of the IP header
		bpf.LoadIndirect{Off: 16, Size: 2},
		bpf.JumpIf{Cond: bpf.JumpNotEqual, Val: 67, SkipTrue: 1},
		bpf.RetConstant{Val: 2048},
		bpf.RetConstant{Val: 0},
	})
	if err != nil {
		return err
	}
	filter := make([]unix.SockFilter, len(program))
	for i, p := range program {
		filter[i] = unix.SockFilter{Code: p.Op, Jt: p.Jt, Jf: p.Jf, K: p.K}
	}
	return unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]})
}

// Sizes and positions in a DHCP message; the numbers are those of RFC 2131.
const (
	ethernet = 14
	header   = ethernet + 20 + 8 // with IP without options, and UDP
	fixed    = 236               // before the options
)

// Kinds of messages.
const (
	discover = 1 + iota
	offer
	request
	_
	ack
	nak
)

var cookie = []byte{99, 130, 83, 99}

// answer returns the frame to send for one that was received, or nil. There is
// only one address, and no need to remember anything.
func (l lease) answer(frame []byte) []byte {
	if len(frame) < header {
		return nil
	}
	ihl := int(frame[ethernet]&0xf) * 4
	if ihl < 20 || len(frame) < ethernet+ihl+8+fixed+len(cookie) {
		return nil
	}
	in := frame[ethernet+ihl+8:]
	if in[0] != 1 || in[1] != 1 || in[2] != 6 || !bytes.Equal(in[28:34], l.mac) || !bytes.Equal(in[fixed:fixed+4], cookie) {
		return nil
	}
	options := map[byte][]byte{}
	for o := in[fixed+4:]; len(o) > 0 && o[0] != 255; {
		if o[0] == 0 {
			o = o[1:]
			continue
		}
		if len(o) < 2 || len(o) < 2+int(o[1]) {
			return nil
		}
		options[o[0]] = o[2 : 2+int(o[1])]
		o = o[2+int(o[1]):]
	}
	address, host := l.guest.Addr().As4(), l.host.As4()
	kind := byte(0)
	switch k := options[53]; {
	case len(k) != 1:
		return nil
	case k[0] == discover:
		kind = offer
	case k[0] == request:
		if sid, ok := options[54]; ok && !bytes.Equal(sid, host[:]) {
			return nil
		}
		kind = ack
		want := options[50]
		if want == nil {
			want = in[12:16] // it renews the address it has
		}
		if !bytes.Equal(want, address[:]) {
			kind = nak // it remembers another network
		}
	default:
		return nil
	}

	out := make([]byte, header+fixed, 600)
	copy(out, bytes.Repeat([]byte{0xff}, 6))
	copy(out[6:], l.serverMAC)
	binary.BigEndian.PutUint16(out[12:], unix.ETH_P_IP)
	b := out[header:]
	b[0], b[1], b[2] = 2, 1, 6 // an answer, for Ethernet
	copy(b[4:8], in[4:8])      // which question
	copy(b[10:12], in[10:12])  // flags
	copy(b[28:44], in[28:44])  // MAC
	out = append(out, cookie...)
	out = append(out, 53, 1, kind, 54, 4)
	out = append(out, host[:]...)
	if kind != nak {
		copy(out[header+16:], address[:])
		out = append(out, 51, 4, 0xff, 0xff, 0xff, 0xff) // for ever
		out = append(out, 1, 4)
		out = append(out, net.CIDRMask(l.guest.Bits(), 32)...)
		for _, option := range []byte{3, 6} { // gateway and DNS
			out = append(append(out, option, 4), host[:]...)
		}
		out = append(out, 26, 2, byte(l.mtu>>8), byte(l.mtu))
	}
	out = append(out, 255)
	out = append(out, make([]byte, max(0, header+300-len(out)))...) // some clients want this much

	udp := out[ethernet+20:]
	binary.BigEndian.PutUint16(udp[0:], 67)
	binary.BigEndian.PutUint16(udp[2:], 68)
	binary.BigEndian.PutUint16(udp[4:], uint16(len(udp))) // and no checksum
	ip := out[ethernet : ethernet+20]
	ip[0], ip[8], ip[9] = 0x45, 64, unix.IPPROTO_UDP
	binary.BigEndian.PutUint16(ip[2:], uint16(len(out)-ethernet))
	copy(ip[12:], host[:])
	copy(ip[16:], []byte{255, 255, 255, 255})
	var sum uint32
	for i := 0; i < len(ip); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(ip[i:]))
	}
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	binary.BigEndian.PutUint16(ip[10:], ^uint16(sum))
	return out
}
