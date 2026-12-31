//go:build linux

package netiso

import (
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/netiso/netisotest"
)

func TestMain(m *testing.M) { netisotest.Main(m) }

// lab is a machine with guests in a LAN. The tests run in the machine's own
// namespace. Behind its only cable is a world that answers for every address
// there is, so what does not get an answer was stopped by the machine.
type lab struct {
	t     *testing.T
	net   *Network
	file  string
	stop  func() // the agent, see listen
	world *netisotest.Space
	cable *sniffer
	log   *logs
}

const (
	machineIP = "192.168.77.2" // in the LAN
	routerIP  = "192.168.77.1"
	publicIP  = "23.5.6.7" // of the machine, too
	hostIP    = "10.213.0.1"
	website   = "93.184.215.14"
)

func newLab(t *testing.T, c config.AgentNetwork) *lab {
	if why := netisotest.Root(); why != "" {
		t.Skip(why)
	}
	l := &lab{t: t, world: netisotest.New(t), file: filepath.Join(t.TempDir(), "allowed"), log: &logs{}}
	// Linux answers the same address with only one ICMP error per second.
	sh(t, "sysctl -qw net.ipv4.ip_forward=0 net.ipv4.icmp_ratelimit=0 net.ipv4.conf.all.arp_ignore=0")
	must(t, netlink.LinkAdd(&netlink.Veth{
		LinkAttrs: netlink.LinkAttrs{Name: "eth0", MTU: 1400}, PeerName: "w0", PeerNamespace: netlink.NsFd(l.world.FD),
	}))
	eth0, err := netlink.LinkByName("eth0")
	must(t, err)
	t.Cleanup(func() {
		allEnded(t)
		_ = netlink.LinkDel(eth0)
		sh(t, "iptables -F; iptables -X; for c in INPUT OUTPUT FORWARD; do iptables -P $c ACCEPT; done; nft flush ruleset")
		if t.Failed() {
			t.Log(l.log)
		}
	})
	addAddress(t, eth0, machineIP+"/24")
	addAddress(t, eth0, publicIP+"/32")
	must(t, netisotest.Up("eth0"))
	must(t, netlink.RouteAdd(&netlink.Route{LinkIndex: eth0.Attrs().Index, Gw: net.ParseIP(routerIP)}))
	l.world.Do(t, func() error {
		w0, err := netlink.LinkByName("w0")
		if err != nil {
			return err
		}
		addAddress(t, w0, routerIP+"/24")
		if err := netlink.LinkSetUp(w0); err != nil {
			return err
		}
		// Everything that arrives is for the world itself.
		lo, _ := netlink.LinkByName("lo")
		_, everything, _ := net.ParseCIDR("0.0.0.0/0")
		if err := netlink.RouteAdd(&netlink.Route{LinkIndex: lo.Attrs().Index, Dst: everything, Table: 100, Type: unix.RTN_LOCAL, Scope: netlink.SCOPE_HOST}); err != nil {
			return err
		}
		rule := netlink.NewRule()
		rule.IifName, rule.Table, rule.Priority = "w0", 100, 1
		if err := netlink.RuleAdd(rule); err != nil {
			return err
		}
		l.cable = sniff(t, "w0")
		listener, err := anywhere.Listen(t.Context(), "tcp4", ":80")
		if err != nil {
			return err
		}
		echoTCP(t, listener)
		return echoUDP(t, ":5000")
	})
	l.net = l.start(c)
	return l
}

// allEnded waits for the goroutines of the package, which end with the context of
// the test.
func allEnded(t *testing.T) {
	for start := time.Now(); ; time.Sleep(time.Millisecond) {
		stacks := make([]byte, 1<<20)
		stacks = stacks[:runtime.Stack(stacks, true)]
		if s := string(stacks); !strings.Contains(s, "netiso.(*Network)") && !strings.Contains(s, "netiso.(*resolver)") {
			return
		}
		if time.Since(start) > 10*time.Second {
			t.Fatalf("goroutines have outlived their context:\n%s", stacks)
		}
	}
}

// start is a new process of the agent.
func (l *lab) start(c config.AgentNetwork) *Network {
	if c.Subnet == "" {
		c.Subnet = "10.213.0.0/16"
	}
	n, err := New(c, l.file, slog.New(slog.NewTextHandler(l.log, nil)))
	must(l.t, err)
	return n
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// sh runs commands of the system in the machine.
func sh(t *testing.T, script string) string {
	t.Helper()
	out, err := exec.Command("sh", "-ec", script).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v: %s", script, err, out)
	}
	return string(out)
}

func addAddress(t *testing.T, link netlink.Link, address string) {
	a, err := netlink.ParseAddr(address)
	must(t, err)
	must(t, netlink.AddrAdd(link, a))
}

type logs struct {
	mu sync.Mutex
	b  []byte
}

func (l *logs) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b = append(l.b, b...)
	return len(b), nil
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return string(l.b)
}

func echoTCP(t *testing.T, l net.Listener) {
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				host, _, _ := net.SplitHostPort(c.RemoteAddr().String())
				fmt.Fprintln(c, host) // whom it sees
				_, _ = io.Copy(c, c)
			}()
		}
	}()
}

// anywhere opens sockets that may use every address as their own.
var anywhere = net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) (err error) {
	if e := c.Control(func(fd uintptr) { err = unix.SetsockoptInt(int(fd), unix.SOL_IP, unix.IP_TRANSPARENT, 1) }); e != nil {
		return e
	}
	return err
}}

// echoUDP answers from the address that was asked.
func echoUDP(t *testing.T, at string) error {
	c, err := anywhere.ListenPacket(t.Context(), "udp4", at)
	if err != nil {
		return err
	}
	t.Cleanup(func() { c.Close() })
	p := ipv4.NewPacketConn(c)
	if err := p.SetControlMessage(ipv4.FlagDst, true); err != nil {
		return err
	}
	go func() {
		for b := make([]byte, 2000); ; {
			n, cm, from, err := p.ReadFrom(b)
			if err != nil {
				return
			}
			_, _ = p.WriteTo(b[:n], &ipv4.ControlMessage{Src: cm.Dst}, from)
		}
	}()
	return nil
}

// guest is a VM: a namespace whose interface is connected to the link that QEMU
// would get.
type guest struct {
	*netisotest.Space
	t      *testing.T
	number int
	net    api.GuestNetwork
	link   *os.File
	got    *sniffer
}

func (l *lab) guest(number int) *guest {
	t := l.t
	t.Helper()
	queues, err := l.net.Open(number, 2100000000+number, 1)
	must(t, err)
	g := &guest{Space: netisotest.New(t), t: t, number: number, net: l.net.Guest(number), link: queues[0]}
	var tap *os.File
	g.Do(t, func() error {
		mac, _ := net.ParseMAC(g.net.MAC)
		eth0 := &netlink.Tuntap{LinkAttrs: netlink.LinkAttrs{Name: "eth0"}, Mode: netlink.TUNTAP_MODE_TAP,
			Flags: netlink.TUNTAP_MULTI_QUEUE_DEFAULTS | netlink.TUNTAP_VNET_HDR, Queues: 1, NonPersist: true}
		if err := netlink.LinkAdd(eth0); err != nil {
			return err
		}
		tap = eth0.Fds[0]
		must(t, netlink.LinkSetHardwareAddr(eth0, mac))
		must(t, netlink.LinkSetMTU(eth0, g.net.MTU))
		addAddress(t, eth0, g.net.Address)
		must(t, netlink.LinkSetUp(eth0))
		must(t, netlink.RouteAdd(&netlink.Route{LinkIndex: eth0.Index, Gw: net.ParseIP(g.net.Gateway), Flags: int(netlink.FLAG_ONLINK)}))
		g.got = sniff(t, "eth0")
		return nil
	})
	wire := func(to, from *os.File) {
		for b := make([]byte, 1<<16); ; {
			n, err := from.Read(b)
			if err != nil {
				return
			}
			_, _ = to.Write(b[:n])
		}
	}
	go wire(tap, g.link)
	go wire(g.link, tap)
	t.Cleanup(func() { tap.Close(); g.link.Close() })
	return g
}

// ask sends something to a TCP or UDP port and waits for the echo. It returns
// what the other side takes for the sender's address (TCP only).
func ask(network, address string) (string, error) {
	c, err := net.DialTimeout(network, address, 700*time.Millisecond)
	if err != nil {
		return "", err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(700 * time.Millisecond))
	if _, err := c.Write([]byte("hello\n")); err != nil {
		return "", err
	}
	b := make([]byte, 100)
	n, err := c.Read(b)
	if err != nil {
		return "", err
	}
	// Finish the echo exchange before tearing down its guest link. Otherwise
	// the host can still be retransmitting when the next lab starts.
	if tcp, ok := c.(*net.TCPConn); ok {
		if err := tcp.CloseWrite(); err != nil {
			return "", err
		}
		if _, err := io.Copy(io.Discard, tcp); err != nil {
			return "", err
		}
	}
	line, _, _ := strings.Cut(string(b[:n]), "\n")
	return line, nil
}

func (g *guest) ask(network, address string) (seen string, err error) {
	err = g.Try(func() error { seen, err = ask(network, address); return err })
	return seen, err
}

// send puts a frame on the link just as the guest's network card would.
func (g *guest) send(frame []byte) {
	g.t.Helper()
	if _, err := g.link.Write(append(make([]byte, 10), frame...)); err != nil {
		g.t.Fatal(err)
	}
}

// sniffer collects the IP addresses in all packets that arrive at an interface.
type sniffer struct {
	mu   sync.Mutex
	seen []packet
}

type packet struct {
	kind     uint16 // Ethernet
	src, dst netip.Addr
	proto    byte
	port     uint16 // destination
	raw      []byte
}

func sniff(t *testing.T, name string) *sniffer {
	t.Helper()
	link, err := net.InterfaceByName(name)
	must(t, err)
	all := int(binary.NativeEndian.Uint16([]byte{0, unix.ETH_P_ALL}))
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, all)
	must(t, err)
	must(t, unix.Bind(fd, &unix.SockaddrLinklayer{Protocol: uint16(all), Ifindex: link.Index}))
	must(t, unix.SetsockoptInt(fd, unix.SOL_PACKET, unix.PACKET_IGNORE_OUTGOING, 1))
	f := os.NewFile(uintptr(fd), "sniffer")
	t.Cleanup(func() { f.Close() })
	s := &sniffer{}
	go func() {
		for b := make([]byte, 1<<16); ; {
			n, err := f.Read(b)
			if err != nil {
				return
			}
			p := parse(b[:n])
			s.mu.Lock()
			s.seen = append(s.seen, p)
			s.mu.Unlock()
		}
	}()
	return s
}

func parse(b []byte) packet {
	p := packet{kind: binary.BigEndian.Uint16(b[12:]), raw: append([]byte(nil), b...)}
	switch p.kind {
	case unix.ETH_P_IP:
		ip := b[14:]
		p.src, _ = netip.AddrFromSlice(ip[12:16])
		p.dst, _ = netip.AddrFromSlice(ip[16:20])
		p.proto = ip[9]
		if l4 := ip[int(ip[0]&0xf)*4:]; len(l4) >= 4 && (p.proto == unix.IPPROTO_TCP || p.proto == unix.IPPROTO_UDP) {
			p.port = binary.BigEndian.Uint16(l4[2:])
		}
	case unix.ETH_P_IPV6:
		p.src, _ = netip.AddrFromSlice(b[22:38])
		p.dst, _ = netip.AddrFromSlice(b[38:54])
	}
	return p
}

// any returns the first packet for which f holds.
func (s *sniffer) any(f func(packet) bool) *packet {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.seen {
		if f(p) {
			return &p
		}
	}
	return nil
}

func (s *sniffer) wait(t *testing.T, f func(packet) bool) {
	t.Helper()
	for range 200 {
		if s.any(f) != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("a packet that should have arrived did not")
}

// Frames of our own making.

func ethernetFrame(dst, src net.HardwareAddr, kind uint16, payload []byte) []byte {
	b := append(append([]byte(nil), dst...), src...)
	return append(binary.BigEndian.AppendUint16(b, kind), payload...)
}

func ipPacket(src, dst string, proto byte, payload []byte) []byte {
	h := make([]byte, 20)
	h[0], h[8], h[9] = 0x45, 64, proto
	binary.BigEndian.PutUint16(h[2:], uint16(20+len(payload)))
	copy(h[12:], net.ParseIP(src).To4())
	copy(h[16:], net.ParseIP(dst).To4())
	binary.BigEndian.PutUint16(h[10:], checksum(h))
	return append(h, payload...)
}

func udpPacket(src, dst string, from, to uint16, data string) []byte {
	b := binary.BigEndian.AppendUint16(nil, from)
	b = binary.BigEndian.AppendUint16(b, to)
	b = binary.BigEndian.AppendUint16(b, uint16(8+len(data)))
	return ipPacket(src, dst, unix.IPPROTO_UDP, append(append(b, 0, 0), data...))
}

func tcpPacket(src, dst string, from, to uint16, flags byte) []byte {
	b := make([]byte, 20)
	binary.BigEndian.PutUint16(b, from)
	binary.BigEndian.PutUint16(b[2:], to)
	binary.BigEndian.PutUint32(b[4:], 1000)
	b[12], b[13], b[14] = 5<<4, flags, 0xff
	pseudo := append(append([]byte(nil), net.ParseIP(src).To4()...), net.ParseIP(dst).To4()...)
	pseudo = append(pseudo, 0, unix.IPPROTO_TCP, 0, 20)
	binary.BigEndian.PutUint16(b[16:], checksum(append(pseudo, b...)))
	return ipPacket(src, dst, unix.IPPROTO_TCP, b)
}

func checksum(b []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(b); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i:]))
	}
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	return ^uint16(sum)
}
