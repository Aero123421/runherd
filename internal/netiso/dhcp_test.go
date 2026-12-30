//go:build linux

package netiso

import (
	"bytes"
	"encoding/binary"
	"net"
	"net/netip"
	"testing"
)

// dhcpFrame is what a client sends. The options come before the kind of message.
func dhcpFrame(mac net.HardwareAddr, kind byte, options ...byte) []byte {
	b := make([]byte, 236)
	b[0], b[1], b[2] = 1, 1, 6
	copy(b[4:], "xid!")
	copy(b[28:], mac)
	b = append(append(append(b, cookie...), options...), 53, 1, kind, 255)
	udp := []byte{0, 68, 0, 67, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(udp[4:], uint16(8+len(b)))
	return ethernetFrame(broadcast, mac, 0x800, ipPacket("0.0.0.0", "255.255.255.255", 17, append(udp, b...)))
}

func TestDHCP(t *testing.T) {
	mac := net.HardwareAddr{2, 'r', 'h', 213, 0, 6}
	l := lease{
		mac: mac, guest: netip.MustParsePrefix("10.213.0.6/16"), host: netip.MustParseAddr("10.213.0.1"),
		mtu: 1400, serverMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1},
	}
	address, other := []byte{50, 4, 10, 213, 0, 6}, []byte{50, 4, 192, 168, 1, 5}
	renewal := dhcpFrame(mac, request)
	copy(renewal[header+12:], []byte{10, 213, 0, 6})
	for name, c := range map[string]struct {
		frame  []byte
		kind   byte
		offers string
	}{
		"first question":               {dhcpFrame(mac, discover, 0, 0, 55, 2, 1, 3), offer, "10.213.0.6"},
		"request":                      {dhcpFrame(mac, request, address...), ack, "10.213.0.6"},
		"renewal":                      {renewal, ack, "10.213.0.6"},
		"address from another network": {dhcpFrame(mac, request, other...), nak, "0.0.0.0"},
	} {
		got := l.answer(c.frame)
		if len(got) < header+300 {
			t.Errorf("%s: %d bytes", name, len(got))
			continue
		}
		if !bytes.Equal(got[:6], broadcast) || !bytes.Equal(got[6:12], l.serverMAC) || checksum(got[14:34]) != 0 {
			t.Errorf("%s: headers %x", name, got[:header])
		}
		if int(binary.BigEndian.Uint16(got[16:])) != len(got)-14 || int(binary.BigEndian.Uint16(got[38:])) != len(got)-34 {
			t.Errorf("%s: lengths %x", name, got[:header])
		}
		b := got[header:]
		if b[0] != 2 || string(b[4:8]) != "xid!" || !bytes.Equal(b[28:34], mac) || net.IP(b[16:20]).String() != c.offers {
			t.Errorf("%s: %x", name, b[:44])
		}
		want := []byte{99, 130, 83, 99, 53, 1, c.kind, 54, 4, 10, 213, 0, 1}
		if c.kind != nak {
			want = append(want, 51, 4, 255, 255, 255, 255, 1, 4, 255, 255, 0, 0, 3, 4, 10, 213, 0, 1, 6, 4, 10, 213, 0, 1, 26, 2, 5, 120)
		}
		if got := b[236:]; !bytes.HasPrefix(got, append(want, 255)) {
			t.Errorf("%s: options %v", name, got)
		}
	}
	for name, frame := range map[string][]byte{
		"another guest":      dhcpFrame(net.HardwareAddr{2, 'r', 'h', 213, 0, 7}, discover),
		"unknown kind":       dhcpFrame(mac, 8),
		"option too long":    dhcpFrame(mac, discover, 12, 200),
		"kind twice as long": dhcpFrame(mac, 53, 2, 1, 1),
	} {
		if got := l.answer(frame); got != nil {
			t.Errorf("%s: %x", name, got)
		}
	}
}

func FuzzDHCP(f *testing.F) {
	mac := net.HardwareAddr{2, 'r', 'h', 213, 0, 6}
	l := lease{mac: mac, guest: netip.MustParsePrefix("10.213.0.6/16"), host: netip.MustParseAddr("10.213.0.1"), serverMAC: mac}
	f.Add(dhcpFrame(mac, discover, 0, 0, 55, 2, 1, 3))
	f.Add(dhcpFrame(mac, request, 50, 4, 10, 213, 0, 6))
	f.Fuzz(func(t *testing.T, frame []byte) {
		if a := l.answer(frame); a != nil && len(a) > 600 {
			t.Errorf("%d bytes", len(a))
		}
	})
}
