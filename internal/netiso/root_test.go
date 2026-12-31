//go:build linux

package netiso

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/vishvananda/netlink"
	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/vm"
)

// listen starts the machine's side with an agent that echoes.
func (l *lab) listen(n *Network) {
	l.t.Helper()
	ctx, stop := context.WithCancel(l.t.Context())
	listener, err := n.Listen(ctx, 7470)
	must(l.t, err)
	echoTCP(l.t, listener)
	l.stop = func() {
		stop()
		listener.Close()
		allEnded(l.t)
	}
}

var broadcast = net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}

// frame is an IP packet for the machine from the guest's own MAC.
func (g *guest) frame(packet []byte) []byte {
	g.t.Helper()
	link, err := net.InterfaceByName(LinkName(g.number))
	must(g.t, err)
	mac, _ := net.ParseMAC(g.net.MAC)
	return ethernetFrame(link.HardwareAddr, mac, unix.ETH_P_IP, packet)
}

func (g *guest) sendIP(packet []byte) {
	g.t.Helper()
	g.send(g.frame(packet))
}

var markers atomic.Uint32

// settle waits until the machine has dealt with everything the guest has sent.
func (l *lab) settle(g *guest) {
	l.t.Helper()
	port := uint16(20000 + markers.Add(1))
	address, _, _ := strings.Cut(g.net.Address, "/")
	g.sendIP(udpPacket(address, website, 9, port, "marker"))
	l.cable.wait(l.t, func(p packet) bool { return p.port == port })
	time.Sleep(20 * time.Millisecond)
}

// guestIPv6 are the addresses that a guest sends IPv6 from. The second one has its
// IPv4 address at the place where an IPv4 packet has it.
var guestIPv6 = []string{"fe80::72:68ff:fed5:6", "2001:db8:ad5:6::1"}

// onlyPublic checks what has left the machine: nothing with the address of a
// guest, and nothing for anybody but the website. With IPv6, a machine talks to its
// neighbours without being asked.
func (l *lab) onlyPublic() {
	l.t.Helper()
	bad := l.cable.any(func(p packet) bool {
		if p.kind == unix.ETH_P_IPV6 && p.dst.IsMulticast() {
			return slices.Contains(guestIPv6, p.src.String())
		}
		return p.kind != unix.ETH_P_ARP && (p.kind != unix.ETH_P_IP || p.src.String() != machineIP || p.dst.String() != website)
	})
	if bad != nil {
		l.t.Errorf("a packet has got out from %s to %s, protocol %d, port %d", bad.src, bad.dst, bad.proto, bad.port)
	}
}

func TestGuestsReachOnlyTheInternet(t *testing.T) {
	l := newLab(t, config.AgentNetwork{})
	l.listen(l.net)
	// Services of the machine, on all its addresses.
	var visits atomic.Int32
	service, err := net.Listen("tcp4", ":22")
	must(t, err)
	defer service.Close()
	go func() {
		for {
			c, err := service.Accept()
			if err != nil {
				return
			}
			visits.Add(1)
			c.Close()
		}
	}()
	datagrams, err := net.ListenPacket("udp4", ":123")
	must(t, err)
	defer datagrams.Close()

	g, other := l.guest(5), l.guest(6)
	other.Do(t, func() error {
		service, err := net.Listen("tcp4", ":80")
		if err == nil {
			echoTCP(t, service)
		}
		return err
	})

	if seen, err := g.ask("tcp4", website+":80"); err != nil || seen != machineIP {
		t.Errorf("a website sees %q, %v", seen, err)
	}
	if _, err := g.ask("udp4", website+":5000"); err != nil {
		t.Error(err)
	}
	if seen, err := g.ask("tcp4", hostIP+":7470"); err != nil || seen != "10.213.0.6" {
		t.Errorf("the agent sees %q, %v", seen, err)
	}
	if g.net.MTU != 1400 {
		t.Errorf("the MTU is %d and not that of the cable", g.net.MTU)
	}

	// A connection fails at once, so that nobody has to wait for a timeout.
	for _, address := range []string{
		"10.1.2.3:80", "192.168.77.1:80", "172.20.0.5:80", "169.254.169.254:80", "100.64.0.1:80", "168.63.129.16:80", // LAN and clouds
		"10.213.0.7:80", "10.213.0.8:80", // a guest that is there, and one that is not
		hostIP + ":22", machineIP + ":22", publicIP + ":22", publicIP + ":7470", // the machine
	} {
		start := time.Now()
		_, err := g.ask("tcp4", address)
		if !errors.Is(err, unix.EHOSTUNREACH) || time.Since(start) > 500*time.Millisecond {
			t.Errorf("%s: %v after %s", address, err, time.Since(start))
		}
	}
	for _, p := range vm.Reserved {
		for _, to := range []string{p.Addr().String(), lastOf(p).String()} {
			g.sendIP(udpPacket("10.213.0.6", to, 1000, 123, "x"))
			g.sendIP(tcpPacket("10.213.0.6", to, 1000, 80, 0x02))
			g.sendIP(ipPacket("10.213.0.6", to, unix.IPPROTO_ICMP, []byte{8, 0, 0xf7, 0xff, 0, 0, 0, 0}))
			g.sendIP(ipPacket("10.213.0.6", to, unix.IPPROTO_GRE, make([]byte, 8)))
		}
	}
	for _, to := range []string{hostIP, machineIP, publicIP, "192.168.77.255", "10.213.255.255"} {
		g.sendIP(udpPacket("10.213.0.6", to, 1000, 123, "x"))
		g.sendIP(tcpPacket("10.213.0.6", to, 1000, 22, 0x02))
	}
	announcements := ipv4.NewPacketConn(datagrams)
	link, err := net.InterfaceByName(LinkName(5))
	must(t, err)
	must(t, announcements.SetMulticastInterface(link))
	_, err = announcements.WriteTo([]byte("printer"), nil, &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353})
	if err != nil && !errors.Is(err, unix.EPERM) {
		t.Error(err)
	}
	l.settle(g)
	l.onlyPublic()
	if p := g.got.any(func(p packet) bool { return p.dst.IsMulticast() }); p != nil {
		t.Errorf("a guest has heard what the machine tells its neighbours: %q", p.raw)
	}
	if visits.Load() > 0 {
		t.Error("a guest has reached a service of the machine")
	}
	_ = datagrams.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if _, from, err := datagrams.ReadFrom(make([]byte, 100)); err == nil {
		t.Errorf("the machine has received a datagram from %s", from)
	}
	if p := other.got.any(func(p packet) bool { return p.src.String() == "10.213.0.6" }); p != nil {
		t.Errorf("a guest has received a packet from another one: %+v", p)
	}
}

// TestPortForwardings has rules like those that Docker makes for published ports.
func TestPortForwardings(t *testing.T) {
	l := newLab(t, config.AgentNetwork{DNS: []string{"127.0.0.1"}})
	sh(t, `nft 'table ip other {
		chain prerouting {
			type nat hook prerouting priority dstnat - 1
			tcp dport 8081 dnat to `+website+`:80
			tcp dport 8082 dnat to 192.168.77.1:80
			tcp dport 8083 redirect to :22
			udp dport 53 redirect to :5353
		}
	}'`)
	service, err := net.Listen("tcp4", ":22")
	must(t, err)
	echoTCP(t, service)
	l.listen(l.net)
	g := l.guest(5)
	for address, want := range map[string]bool{
		"8.8.8.8:8081": true, publicIP + ":8081": false,
		"8.8.8.8:8082": false, publicIP + ":8082": false,
		"8.8.8.8:8083": false, publicIP + ":8083": false,
		"10.96.0.1:8081": false, // services of a cluster have such addresses, and may be anywhere
	} {
		if _, err := g.ask("tcp4", address); (err == nil) != want {
			t.Errorf("%s: %v", address, err)
		}
	}
	g.Do(t, func() error {
		a, _, err := new(dns.Client).Exchange(query("cache.runherd.internal.", dns.TypeA), hostIP+":53")
		if err == nil && answers(a) != "A "+hostIP {
			t.Error(a)
		}
		return err
	})
}

func TestLargePackets(t *testing.T) {
	l := newLab(t, config.AgentNetwork{})
	g := l.guest(5)
	// The way to the internet has got narrower since the guest was started.
	sh(t, "ip link set eth0 mtu 1300")
	if _, err := g.ask("tcp4", website+":80"); err != nil {
		t.Error(err)
	}
	syn := l.cable.any(func(p packet) bool { return p.port == 80 })
	if options := syn.raw[14+20+20:]; options[0] != 2 || binary.BigEndian.Uint16(options[2:]) != 1260 {
		t.Errorf("the website is told %v", options)
	}
}

func lastOf(p netip.Prefix) netip.Addr {
	b := p.Addr().As4()
	for i := p.Bits(); i < 32; i++ {
		b[i/8] |= 1 << (7 - i%8)
	}
	return netip.AddrFrom4(b)
}

func TestGuestsCannotPretend(t *testing.T) {
	l := newLab(t, config.AgentNetwork{})
	l.listen(l.net)
	g, other := l.guest(5), l.guest(6)
	link, err := net.InterfaceByName(LinkName(5))
	must(t, err)
	own, _ := net.ParseMAC(g.net.MAC)
	others, _ := net.ParseMAC(other.net.MAC)
	const me, them = "10.213.0.6", "10.213.0.7"

	agentSaw := make(chan string, 100)
	datagrams, err := net.ListenPacket("udp4", hostIP+":5353")
	must(t, err)
	defer datagrams.Close()
	go func() {
		for b := make([]byte, 100); ; {
			_, from, err := datagrams.ReadFrom(b)
			if err != nil {
				return
			}
			agentSaw <- from.String()
		}
	}()
	// Even if a rule for this port were there, it would be for real guests only.
	sh(t, "nft insert rule inet runherd input udp dport 5353 accept")

	for name, src := range map[string]struct {
		mac net.HardwareAddr
		ip  string
	}{
		"another guest": {others, them}, "the address of another guest": {own, them}, "the MAC of another guest": {others, me},
		"a public address": {own, "1.2.3.4"}, "the machine": {own, hostIP}, "the machine in the LAN": {own, machineIP},
		"the website": {own, website}, "loopback": {own, "127.0.0.1"}, "nobody": {own, "0.0.0.0"}, "everybody": {broadcast, me},
	} {
		for _, dst := range []string{website, hostIP, them} {
			g.send(ethernetFrame(link.HardwareAddr, src.mac, unix.ETH_P_IP, udpPacket(src.ip, dst, 6666, 5353, name)))
			g.send(ethernetFrame(link.HardwareAddr, src.mac, unix.ETH_P_IP, tcpPacket(src.ip, dst, 6666, 80, 0x02)))
		}
	}
	// A bit of an old connection, which is not in the machine's books.
	for _, flags := range []byte{0x01, 0x04, 0x10, 0x11, 0x12, 0x29, 0} {
		g.sendIP(tcpPacket(me, website, uint16(7000+int(flags)), 80, flags))
	}
	l.settle(g)
	if p := l.cable.any(func(p packet) bool { return p.kind == unix.ETH_P_IP && p.src.String() != machineIP }); p != nil {
		t.Errorf("a packet has left with the source %s", p.src)
	}
	if p := l.cable.any(func(p packet) bool {
		return strings.Contains(string(p.raw), "guest") || strings.Contains(string(p.raw), "address")
	}); p != nil {
		t.Errorf("a forged packet has left: %q", p.raw)
	}
	select {
	case from := <-agentSaw:
		t.Errorf("the machine has believed a packet from %s", from)
	default:
	}
	if p := other.got.any(func(p packet) bool { return p.kind == unix.ETH_P_IP }); p != nil {
		t.Errorf("another guest has received %+v", p)
	}

	// ARP: neither the gateway's address nor another guest's can be taken over,
	// and only the own address gets an answer.
	arp := func(op byte, mac net.HardwareAddr, src, dst string) []byte {
		b := []byte{0, 1, 8, 0, 6, 4, 0, op}
		b = append(append(b, mac...), net.ParseIP(src).To4()...)
		b = append(append(b, make([]byte, 6)...), net.ParseIP(dst).To4()...)
		return ethernetFrame(broadcast, own, unix.ETH_P_ARP, b)
	}
	replies := func() int {
		n := 0
		g.got.any(func(p packet) bool {
			if p.kind == unix.ETH_P_ARP && p.raw[21] == 2 {
				n++
			}
			return false
		})
		return n
	}
	l.settle(g)
	before := replies()
	g.send(arp(2, own, hostIP, hostIP))
	g.send(arp(2, own, them, hostIP))
	g.send(arp(1, own, them, hostIP))
	g.send(arp(1, others, me, hostIP))
	g.send(arp(1, own, me, machineIP))
	g.send(arp(1, own, me, them))
	g.send(arp(1, own, "0.0.0.0", hostIP))
	l.settle(g)
	if got := replies() - before; got != 0 {
		t.Errorf("%d answers to forged ARP requests", got)
	}
	g.send(arp(1, own, me, hostIP))
	l.settle(g)
	if got := replies() - before; got != 1 {
		t.Errorf("%d answers to an honest ARP request", got)
	}
	neighbours, err := netlink.NeighList(0, netlink.FAMILY_V4)
	must(t, err)
	for _, n := range neighbours {
		if want := map[string]string{me: g.net.MAC, them: other.net.MAC}[n.IP.String()]; want != "" && n.HardwareAddr.String() != want {
			t.Errorf("the machine believes that %s is at %s", n.IP, n.HardwareAddr)
		}
	}
	if _, err := other.ask("tcp4", hostIP+":7470"); err != nil {
		t.Errorf("the other guest has lost its connection: %v", err)
	}
}

func TestGuestsHaveNoIPv6(t *testing.T) {
	l := newLab(t, config.AgentNetwork{})
	l.listen(l.net)
	service, err := net.ListenPacket("udp6", "[::]:5353")
	if errors.Is(err, unix.EAFNOSUPPORT) {
		t.Skip("this machine has no IPv6 that guests could use")
	}
	must(t, err)
	defer service.Close()
	g := l.guest(5)
	link, err := net.InterfaceByName(LinkName(5))
	must(t, err)
	if addresses, err := link.Addrs(); err != nil || len(addresses) > 0 {
		t.Errorf("the machine has addresses on the link: %v, %v", addresses, err)
	}
	eth0, err := net.InterfaceByName("eth0")
	must(t, err)
	addresses, err := eth0.Addrs()
	must(t, err)
	own, _ := net.ParseMAC(g.net.MAC)
	targets := []string{"ff02::1", "ff02::2", "::1", "2606:4700::1111"}
	for _, a := range addresses {
		if ip := a.(*net.IPNet).IP; ip.To4() == nil {
			targets = append(targets, ip.String())
		}
	}
	send := func(from, to string, mac net.HardwareAddr) {
		h := make([]byte, 40)
		h[0], h[5], h[6], h[7] = 0x60, 9, unix.IPPROTO_UDP, 255
		copy(h[8:], net.ParseIP(from))
		copy(h[24:], net.ParseIP(to))
		datagram := []byte{0, 9, 0x14, 0xe9, 0, 9, 0, 0, 'x'}
		sum := append(append([]byte(nil), h[8:40]...), 0, 0, 0, 9, 0, 0, 0, unix.IPPROTO_UDP)
		sum = append(append(sum, datagram...), 0)
		c := checksum(sum)
		datagram[6], datagram[7] = byte(c>>8), byte(c)
		g.send(ethernetFrame(mac, own, unix.ETH_P_IPV6, append(h, datagram...)))
	}
	for _, to := range targets {
		for _, from := range guestIPv6 {
			send(from, to, link.HardwareAddr)
			send(from, to, net.HardwareAddr{0x33, 0x33, 0, 0, 0, 1})
		}
	}
	l.settle(g)
	l.onlyPublic()
	_ = service.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if _, from, err := service.ReadFrom(make([]byte, 100)); err == nil {
		t.Errorf("the machine has received IPv6 from %s", from)
	}
	if p := g.got.any(func(p packet) bool { return p.kind == unix.ETH_P_IPV6 }); p != nil {
		t.Errorf("the guest has received IPv6: %+v", p)
	}
}

func TestNobodyGetsIn(t *testing.T) {
	l := newLab(t, config.AgentNetwork{})
	l.listen(l.net)
	g := l.guest(5)
	g.Do(t, func() error {
		service, err := net.Listen("tcp4", ":80")
		if err != nil {
			return err
		}
		echoTCP(t, service)
		return echoUDP(t, ":5000")
	})
	// The guest talks to the website, which opens the way for its answers.
	g.sendIP(udpPacket("10.213.0.6", website, 4444, 5000, "question"))
	g.got.wait(t, func(p packet) bool { return p.src.String() == website && p.port == 4444 })

	eth0 := l.cable.any(func(p packet) bool { return p.kind == unix.ETH_P_IP }).raw[6:12]
	fromWorld := func(packets ...[]byte) {
		l.world.Do(t, func() error {
			w0, err := net.InterfaceByName("w0")
			if err != nil {
				return err
			}
			fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, 0)
			if err != nil {
				return err
			}
			defer unix.Close(fd)
			for _, p := range packets {
				p = ethernetFrame(eth0, w0.HardwareAddr, unix.ETH_P_IP, p)
				err = errors.Join(err, unix.Sendto(fd, p, 0, &unix.SockaddrLinklayer{Ifindex: w0.Index}))
			}
			return err
		})
	}
	var attacks [][]byte
	for _, src := range []string{website, routerIP, "8.8.8.8", hostIP, "10.213.0.6", "10.213.0.9", "127.0.0.1"} {
		for _, dst := range []string{"10.213.0.6", hostIP} {
			for _, port := range []uint16{80, 4444, 7470, 53} {
				attacks = append(attacks, tcpPacket(src, dst, 80, port, 0x02), tcpPacket(src, dst, 80, port, 0x10), udpPacket(src, dst, 5000, port, "attack"))
			}
		}
	}
	// Neither another address nor another port may use the way for answers.
	attacks = append(attacks, udpPacket("8.8.8.8", machineIP, 5000, 4444, "attack"),
		udpPacket(website, machineIP, 5001, 4444, "attack"), udpPacket(website, machineIP, 5000, 4445, "attack"))
	fromWorld(attacks...)
	l.world.Do(t, func() error {
		w0, err := netlink.LinkByName("w0")
		if err != nil {
			return err
		}
		_, guests, _ := net.ParseCIDR("10.213.0.0/16")
		return netlink.RouteAdd(&netlink.Route{LinkIndex: w0.Attrs().Index, Dst: guests, Gw: net.ParseIP(machineIP)})
	})
	for _, address := range []string{"10.213.0.6:80", hostIP + ":7470", hostIP + ":53"} {
		var seen string
		if err := l.world.Try(func() (err error) { seen, err = ask("tcp4", address); return err }); err == nil {
			t.Errorf("somebody in the LAN has reached %s as %s", address, seen)
		}
	}
	fromWorld(udpPacket(website, machineIP, 5000, 4444, "real answer"))
	g.got.wait(t, func(p packet) bool { return strings.Contains(string(p.raw), "real answer") })
	if p := g.got.any(func(p packet) bool {
		return strings.Contains(string(p.raw), "attack") || p.kind == unix.ETH_P_IP && p.src.String() != website
	}); p != nil {
		t.Errorf("a guest has received a packet from %s: %q", p.src, p.raw)
	}
	// The machine itself gets through.
	c, err := l.net.Dial(t.Context(), 5, 80)
	must(t, err)
	defer c.Close()
	b := make([]byte, 100)
	if n, err := c.Read(b); err != nil || strings.TrimSpace(string(b[:n])) != hostIP {
		t.Errorf("the guest sees %q, %v", b[:n], err)
	}
}

func TestAllowPrivate(t *testing.T) {
	l := newLab(t, config.AgentNetwork{})
	l.listen(l.net)
	service, err := net.Listen("tcp4", ":22")
	must(t, err)
	echoTCP(t, service)
	g, other := l.guest(5), l.guest(6)
	other.Do(t, func() error {
		service, err := net.Listen("tcp4", ":80")
		if err == nil {
			echoTCP(t, service)
		}
		return err
	})
	reach := func(address string, want bool) {
		t.Helper()
		if _, err := g.ask("tcp4", address); (err == nil) != want {
			t.Errorf("%s: %v", address, err)
		}
	}
	reach("10.1.2.3:80", false)
	must(t, l.net.Set(api.Reach{Allow: networks("10.0.0.0/8", "10.1.0.0/16", "192.168.77.0/24", "172.20.0.5/32")}))
	reach("10.1.2.3:80", true)
	reach("192.168.77.1:80", true)
	reach("172.20.0.5:80", true)
	reach("172.20.0.6:80", false)
	// The networks contain this machine and the guests. They stay out of reach.
	reach(machineIP+":22", false)
	reach(hostIP+":22", false)
	reach("10.213.0.7:80", false)

	// Another process of the agent knows them before the server has spoken.
	l.stop()
	again := l.start(config.AgentNetwork{})
	again.Restore(5)
	l.listen(again)
	reach("10.1.2.3:80", true)

	// Taking a network back also ends open connections.
	var c net.Conn
	g.Do(t, func() (err error) { c, err = net.Dial("tcp4", "10.1.2.3:80"); return err })
	defer c.Close()
	b := make([]byte, 100)
	_, err = c.Read(b)
	must(t, err)
	must(t, again.Set(api.Reach{Allow: networks("172.20.0.0/16")}))
	_, _ = c.Write([]byte("anybody there?"))
	_ = c.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
	if n, err := c.Read(b); err == nil {
		t.Errorf("an open connection still works: %q", b[:n])
	}
	reach("10.1.2.3:80", false)
	reach("172.20.0.6:80", true)

	// So does taking it back while the disk is full. The file is written later.
	must(t, os.Mkdir(l.file+".new", 0o700)) // in the way
	if err := again.Set(api.Reach{}); err == nil {
		t.Error("nobody is told that the file is not up to date")
	}
	reach("172.20.0.6:80", false)
	must(t, os.Remove(l.file+".new"))
	must(t, again.Set(api.Reach{}))
	if next := l.start(config.AgentNetwork{}); len(next.reach.Allow) != 0 {
		t.Errorf("the next process of the agent allows %v", next.reach.Allow)
	}
}

// TestNeighbours is a machine that comes into a network whose addresses are public.
func TestNeighbours(t *testing.T) {
	l := newLab(t, config.AgentNetwork{})
	l.listen(l.net)
	g := l.guest(5)
	reach := func(address string) bool {
		_, err := g.ask("tcp4", address)
		return err == nil
	}
	// Linux may drop the first packets of a cable that was just plugged in.
	for deadline := time.Now().Add(10 * time.Second); !reach("130.92.10.20:80"); {
		if time.Now().After(deadline) {
			t.Fatal("a guest cannot reach an address on the internet")
		}
	}
	eth0, err := netlink.LinkByName("eth0")
	must(t, err)
	addAddress(t, eth0, "130.92.10.5/24")
	l.world.Do(t, func() error {
		w0, err := netlink.LinkByName("w0")
		if err == nil {
			addAddress(t, w0, "130.92.10.1/24")
		}
		return err
	})
	for deadline := time.Now().Add(10 * time.Second); reach("130.92.10.20:80"); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a guest reaches the neighbours of its machine")
		}
	}
	if reach("130.92.10.1:80") || !reach("130.92.11.20:80") {
		t.Error("a guest reaches the router, or not what is behind it")
	}
	must(t, l.net.Set(api.Reach{Allow: networks("130.92.10.20/32"), Block: networks("130.92.0.0/16")}))
	if !reach("130.92.10.20:80") || reach("130.92.10.21:80") || reach("130.92.11.20:80") || !reach("130.93.0.1:80") {
		t.Error("a guest cannot reach the neighbour that it may reach, or others too")
	}
	must(t, l.net.Set(api.Reach{Allow: networks("130.92.10.20/32"), Block: networks("0.0.0.0/0")}))
	if !reach("130.92.10.20:80") || reach("130.93.0.1:80") {
		t.Error("a guest reaches more than what is allowed")
	}
}

func TestDamageIsRepaired(t *testing.T) {
	l := newLab(t, config.AgentNetwork{})
	l.listen(l.net)
	g := l.guest(5)
	works := func(when string) {
		t.Helper()
		for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
			_, err := g.ask("tcp4", website+":80")
			if _, inside := g.ask("tcp4", "10.1.2.3:80"); err == nil && errors.Is(inside, unix.EHOSTUNREACH) {
				return
			} else if time.Since(start) > 5*time.Second {
				t.Fatalf("%s: a website: %v, the LAN: %v\n%s", when, err, inside, l.log)
			}
		}
	}
	works("at first")
	// This is how Debian reloads its firewall.
	sh(t, "nft flush ruleset")
	works("after losing all rules")
	time.Sleep(1200 * time.Millisecond)
	sh(t, "nft flush chain inet runherd input")
	works("after losing some rules")
	if !strings.Contains(l.log.String(), "restoring") {
		t.Error("nobody was told")
	}
	sh(t, "sysctl -qw net.ipv4.ip_forward=0; ip addr del 10.213.0.1/32 dev lo") // the routes go with it
	l.net.repair()
	works("after losing addresses and routes")

	// Without nft there is no way to protect anybody, so nobody gets a network.
	path := os.Getenv("PATH")
	broken := t.TempDir()
	must(t, os.WriteFile(filepath.Join(broken, "nft"), []byte("#!/bin/sh\necho broken >&2\nexit 1\n"), 0o755))
	t.Setenv("PATH", broken)
	l.net.repair()
	if link, err := net.InterfaceByName(LinkName(5)); err != nil || link.Flags&net.FlagUp != 0 {
		t.Errorf("the guest still has a network: %+v, %v", link, err)
	}
	if _, err := l.net.Open(7, 2100000007, 1); err == nil || !strings.Contains(err.Error(), "broken") {
		t.Errorf("a guest got a network without rules: %v", err)
	}
	if l.net.InUse(7) {
		t.Error("an interface was left behind")
	}
	t.Setenv("PATH", path)
	l.net.repair()
	works("after nft works again")
}

func TestOtherFirewalls(t *testing.T) {
	l := newLab(t, config.AgentNetwork{})
	// What Docker, ufw and careful administrators do.
	sh(t, `iptables -P INPUT DROP; iptables -P FORWARD DROP; iptables -P OUTPUT DROP
		iptables -N DOCKER-USER; iptables -A DOCKER-USER -i eth0 -j DROP; iptables -A DOCKER-USER -j RETURN
		iptables -A FORWARD -j DOCKER-USER; iptables -A FORWARD -o docker0 -j DROP
		iptables -A INPUT -p icmp -j ACCEPT`)
	l.listen(l.net)
	g := l.guest(5)
	g.Do(t, func() error {
		service, err := net.Listen("tcp4", ":80")
		if err == nil {
			echoTCP(t, service)
		}
		return err
	})
	works := func() {
		t.Helper()
		if _, err := g.ask("tcp4", website+":80"); err != nil {
			t.Error(err)
		}
		if _, err := g.ask("tcp4", hostIP+":7470"); err != nil {
			t.Error(err)
		}
		c, err := l.net.Dial(t.Context(), 5, 80)
		if err != nil {
			t.Error(err)
			return
		}
		c.Close()
	}
	works()
	if _, err := g.ask("tcp4", machineIP+":22"); !errors.Is(err, unix.EHOSTUNREACH) {
		t.Error("the way through the other firewall is also one into the machine:", err)
	}
	// Docker starts again and puts its rules first.
	before := sh(t, "iptables -S")
	sh(t, "iptables -D FORWARD -j DOCKER-USER; iptables -I FORWARD -j DOCKER-USER")
	works()
	coexist(l.net.log)
	if after := sh(t, "iptables -S"); strings.Count(after, "runherd") != strings.Count(before, "runherd") || strings.Count(after, "runherd") != 6 {
		t.Errorf("before:\n%s\nafter:\n%s", before, after)
	}
	sh(t, "iptables -F INPUT")
	coexist(l.net.log)
	works()
	if err := l.net.Check(); err != nil {
		t.Error(err)
	}

	// Nobody but the administrator can do something about these.
	sh(t, `nft 'table inet filter {
		chain incoming { type filter hook input priority 0; policy drop; ct state established accept; }
		chain forward { type filter hook forward priority 0; policy accept; ct state established accept; counter reject with icmpx admin-prohibited; }
		chain harmless { type filter hook forward priority 5; policy accept; ip daddr 1.2.3.4 drop; ip saddr 1.2.3.5 accept; }
	}'`)
	err := l.net.Check()
	if err == nil || strings.Count(err.Error(), "\n") != 1 {
		t.Fatal(err)
	}
	for _, problem := range strings.Split(err.Error(), "\n") {
		var chain, family, table string
		_, after, _ := strings.Cut(problem, "chain ")
		if _, err := fmt.Sscanf(after, "%s in the nftables table %s %s", &chain, &family, &table); err != nil {
			t.Fatal(problem, err)
		}
		_, rules, _ := strings.Cut(problem, table+" ")
		for _, rule := range strings.Split(rules, "; ") {
			sh(t, "nft insert rule "+family+" "+strings.TrimSuffix(table, ":")+" "+chain+" '"+rule+"'")
		}
	}
	works()
	if err := l.net.Check(); err != nil {
		t.Error(err)
	}
}

func TestCheck(t *testing.T) {
	l := newLab(t, config.AgentNetwork{})
	must(t, l.net.Check())
	sh(t, "sysctl -qw net.ipv4.conf.all.arp_ignore=1; ip addr add 10.213.9.9/20 dev eth0")
	err := l.net.Check()
	if err == nil || !strings.Contains(err.Error(), "arp_ignore") || !strings.Contains(err.Error(), "10.213.9.9/20") {
		t.Error(err)
	}
	t.Setenv("PATH", "")
	if err := l.net.Check(); err == nil || !strings.Contains(err.Error(), "nftables") {
		t.Error(err)
	}
}

func TestClose(t *testing.T) {
	l := newLab(t, config.AgentNetwork{})
	l.listen(l.net)
	g, other := l.guest(5), l.guest(6)
	for _, g := range []*guest{g, other} {
		if _, err := g.ask("tcp4", website+":80"); err != nil {
			t.Fatal(err)
		}
	}
	must(t, l.net.Close(5))
	must(t, l.net.Close(5))
	must(t, l.net.Close(7))
	if l.net.InUse(5) || !l.net.InUse(6) {
		t.Error("the wrong link is gone")
	}
	connections := map[string]int{}
	flows, err := netlink.ConntrackTableList(netlink.ConntrackTable, unix.AF_INET)
	must(t, err)
	for _, f := range flows {
		connections[f.Forward.SrcIP.String()]++
	}
	if connections["10.213.0.6"] != 0 || connections["10.213.0.7"] == 0 {
		t.Errorf("open connections: %v", connections)
	}
	if rules := sh(t, "nft list ruleset"); strings.Contains(rules, "rh5") || strings.Count(rules, `"rh6"`) != 2 {
		t.Error(rules)
	}
	if _, err := other.ask("tcp4", website+":80"); err != nil {
		t.Error(err)
	}
	// A reply to a guest whose link has gone must never follow the default
	// route, even when the socket is still bound to the agent address.
	replies, err := net.ListenPacket("udp4", hostIP+":0")
	must(t, err)
	defer replies.Close()
	_, err = replies.WriteTo([]byte("late reply"), &net.UDPAddr{IP: net.ParseIP("10.213.0.6"), Port: 12345})
	if err != nil && !errors.Is(err, unix.EPERM) && !errors.Is(err, unix.EHOSTUNREACH) {
		t.Fatal(err)
	}
	l.settle(other)
	l.onlyPublic()
	// A link that another process of the agent has left behind.
	l.stop()
	again := l.start(config.AgentNetwork{})
	must(t, again.Close(6))
	if again.InUse(6) {
		t.Error("the link is still there")
	}
}

func TestLeave(t *testing.T) {
	l := newLab(t, config.AgentNetwork{})
	// Another test may have left the address behind.
	sh(t, `ip addr del 10.213.0.1/32 dev lo 2>/dev/null
		iptables -P FORWARD DROP; iptables -P INPUT DROP; iptables -A INPUT -p tcp --dport 7443 -m comment --comment "our runherd server" -j ACCEPT`)
	const look = "nft -s list ruleset; iptables -S; ip addr show dev lo"
	before := sh(t, look)
	l.listen(l.net)
	l.guest(5)
	if during := sh(t, look); strings.Count(during, ours) != 3 || !strings.Contains(during, "table arp runherd") || !strings.Contains(during, hostLabel) {
		t.Error(during)
	}
	must(t, l.net.Close(5))
	l.stop()
	for range 2 {
		must(t, l.start(config.AgentNetwork{}).Leave())
		if after := sh(t, look); after != before {
			t.Errorf("before:\n%s\nafter:\n%s", before, after)
		}
	}
}

func TestLimits(t *testing.T) {
	l := newLab(t, config.AgentNetwork{})
	l.listen(l.net)
	g, other := l.guest(5), l.guest(6)
	refused := 0
	g.Do(t, func() error {
		for range 520 {
			c, err := net.DialTimeout("tcp4", hostIP+":7470", time.Second)
			if err != nil {
				refused++
				continue
			}
			defer c.Close()
		}
		return nil
	})
	if refused != 8 {
		t.Errorf("%d of 520 connections were refused", refused)
	}
	if _, err := other.ask("tcp4", hostIP+":7470"); err != nil {
		t.Errorf("one guest has used up what is there for all: %v", err)
	}
}

func TestDNSForGuests(t *testing.T) {
	l := newLab(t, config.AgentNetwork{DNS: []string{"9.9.9.9"}})
	l.world.Do(t, func() error {
		packets, err := anywhere.ListenPacket(t.Context(), "udp4", "9.9.9.9:53")
		if err != nil {
			return err
		}
		zone(t, packets, nil)
		return nil
	})
	// The machine has a DNS server of its own that has taken every address.
	taken, err := net.Listen("tcp4", ":53")
	must(t, err)
	defer taken.Close()
	taken2, err := net.ListenPacket("udp4", ":53")
	must(t, err)
	defer taken2.Close()
	l.listen(l.net)
	g := l.guest(5)
	resolve := func(network, name string) string {
		t.Helper()
		var a *dns.Msg
		g.Do(t, func() (err error) {
			// The world may be slow, but the machine has to answer every time.
			for range 5 {
				a, _, err = (&dns.Client{Net: network}).Exchange(new(dns.Msg).SetQuestion(name, dns.TypeA), hostIP+":53")
				if err != nil || a.Rcode != dns.RcodeServerFailure {
					break
				}
			}
			return err
		})
		var out []string
		for _, rr := range a.Answer {
			out = append(out, rr.(*dns.A).A.String())
		}
		return strings.Join(out, " ")
	}
	for _, network := range []string{"udp", "tcp"} {
		for name, want := range map[string]string{"Cache.runherd.internal.": hostIP, "public.example.": website, "mixed.example.": website, "corp.example.": ""} {
			if got := resolve(network, name); got != want {
				t.Errorf("%s over %s: %q", name, network, got)
			}
		}
	}
	// A guest that asks and asks does not keep others from getting answers.
	greedy := l.guest(6)
	ask, err := query("corp.example.", dns.TypeA).Pack()
	must(t, err)
	frame := greedy.frame(udpPacket("10.213.0.7", hostIP, 1234, 53, string(ask)))
	flood, stop := context.WithCancel(t.Context())
	var done sync.WaitGroup
	for range 3 {
		done.Go(func() {
			for flood.Err() == nil {
				greedy.send(frame)
			}
		})
	}
	time.Sleep(200 * time.Millisecond)
	for range 20 {
		if got := resolve("udp", "public.example."); got != website {
			t.Errorf("another guest gets %q", got)
		}
	}
	stop()
	done.Wait()

	must(t, l.net.Set(api.Reach{Allow: networks("10.1.0.0/16")}))
	if got := resolve("udp", "corp.example."); got != "10.1.2.3" {
		t.Errorf("a name in a permitted network: %q", got)
	}
	if got := resolve("udp", "mixed.example."); got != website+" 10.1.2.3" {
		t.Errorf("a name with an address in a permitted network: %q", got)
	}
}

func TestDHCPOnALink(t *testing.T) {
	l := newLab(t, config.AgentNetwork{})
	g := l.guest(5)
	go func() { _ = l.net.ServeDHCP(t.Context(), 5) }()
	own, _ := net.ParseMAC(g.net.MAC)
	ask := dhcpFrame(own, discover)
	for start := time.Now(); g.got.any(func(p packet) bool { return p.port == 68 }) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Since(start) > 3*time.Second {
			t.Fatal("no answer")
		}
		g.send(ask)
	}
	p := g.got.any(func(p packet) bool { return p.port == 68 })
	if p.src.String() != hostIP || p.dst.String() != "255.255.255.255" {
		t.Errorf("from %s to %s", p.src, p.dst)
	}
	if checksum(p.raw[14:34]) != 0 {
		t.Error("the checksum is wrong")
	}
}
