package hyperv

import (
	"bytes"
	"encoding/binary"
	"net"
	"net/netip"
	"slices"
	"testing"
)

var testLease = lease{
	mac:     net.HardwareAddr{2, 0x52, 10, 213, 3, 4},
	address: netip.MustParsePrefix("10.213.3.4/16"),
	server:  netip.MustParseAddr("10.213.0.1"),
	dns:     []netip.Addr{netip.MustParseAddr("192.168.1.1"), netip.MustParseAddr("9.9.9.9")},
	mtu:     1400,
}

// question is a message as a guest sends it.
func question(mac net.HardwareAddr, kind byte, options ...byte) []byte {
	q := make([]byte, 236, 300)
	q[0], q[1], q[2] = 1, 1, 6
	copy(q[4:], "abcd") // transaction
	copy(q[28:], mac)
	q = append(q, dhcpCookie...)
	q = append(q, optionType, 1, kind)
	return append(append(q, options...), optionEnd)
}

// optionsOf takes an answer apart.
func optionsOf(t *testing.T, a []byte) map[byte][]byte {
	t.Helper()
	if len(a) < 300 || a[0] != 2 || string(a[4:8]) != "abcd" || !bytes.Equal(a[236:240], dhcpCookie) {
		t.Fatalf("%x", a)
	}
	out := map[byte][]byte{}
	for o := a[240:]; o[0] != optionEnd; o = o[2+o[1]:] {
		out[o[0]] = o[2 : 2+o[1]]
	}
	return out
}

func TestDHCP(t *testing.T) {
	l := testLease
	own := l.address.Addr()
	broadcast := netip.MustParseAddr("255.255.255.255")

	a, to := l.answer(question(l.mac, dhcpDiscover, 0, 0, 55, 3, 1, 3, 6))
	o := optionsOf(t, a)
	if to != own || !bytes.Equal(a[16:20], own.AsSlice()) || !bytes.Equal(a[28:34], l.mac) {
		t.Errorf("offers %v to %v", a[16:20], to)
	}
	for option, want := range map[byte][]byte{
		optionType: {dhcpOffer}, optionServer: {10, 213, 0, 1}, optionRouter: {10, 213, 0, 1}, optionMask: {255, 255, 0, 0},
		optionDNS: {192, 168, 1, 1, 9, 9, 9, 9}, optionMTU: binary.BigEndian.AppendUint16(nil, 1400), optionLease: {0, 1, 0x51, 0x80},
	} {
		if !bytes.Equal(o[option], want) {
			t.Errorf("option %d is %v", option, o[option])
		}
	}

	asked := append([]byte{optionRequested, 4}, own.AsSlice()...)
	a, to = l.answer(question(l.mac, dhcpRequest, append(asked, optionServer, 4, 10, 213, 0, 1)...))
	if o := optionsOf(t, a); to != own || o[optionType][0] != dhcpAck {
		t.Errorf("answers a request with %v to %v", o, to)
	}
	renewal := question(l.mac, dhcpRequest)
	copy(renewal[12:], own.AsSlice())
	if a, _ = l.answer(renewal); optionsOf(t, a)[optionType][0] != dhcpAck || !bytes.Equal(a[12:16], own.AsSlice()) {
		t.Error("does not renew")
	}

	// It may still have the address of the machine on which its image was made.
	a, to = l.answer(question(l.mac, dhcpRequest, optionRequested, 4, 192, 168, 1, 50))
	if o := optionsOf(t, a); o[optionType][0] != dhcpNak || to != broadcast || !bytes.Equal(a[16:20], make([]byte, 4)) {
		t.Errorf("confirms the address of another network: %v to %v", o, to)
	}
	wants := question(l.mac, dhcpDiscover)
	wants[10] = 0x80
	if _, to = l.answer(wants); to != broadcast {
		t.Errorf("no broadcast although the guest needs one: %v", to)
	}

	whole := question(l.mac, dhcpDiscover)
	foreign := slices.Clone(l.mac)
	foreign[5]++
	for name, q := range map[string][]byte{
		"another machine":     question(foreign, dhcpDiscover),
		"another server":      question(l.mac, dhcpRequest, optionServer, 4, 10, 213, 0, 2),
		"an answer":           append([]byte{2}, whole[1:]...),
		"a release":           question(l.mac, 7),
		"no type":             append(slices.Clone(whole[:240]), optionEnd),
		"an option cut short": question(l.mac, dhcpDiscover, 55, 200, 1),
		"nothing":             nil,
	} {
		if a, _ := l.answer(q); a != nil {
			t.Errorf("answers %s", name)
		}
	}
	for n := range whole {
		l.answer(whole[:n]) // must not panic
	}
}
