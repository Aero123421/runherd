package hyperv

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
)

// network is the name of the switch of the guests and of their NAT.
const network = "runherd"

// adapter is a network adapter of this machine that is up.
type adapter struct {
	Index     int
	Name      string
	MAC       net.HardwareAddr
	Addresses []netip.Prefix // IPv4, and only once they can be used
	DNS       []netip.Addr
	MTU       int
}

// nat is a NAT network of Windows.
type nat struct {
	Name   string `json:"name"`
	Prefix string `json:"prefix"`
}

// natError means that guests cannot reach the internet.
type natError struct{ error }

func (e natError) Unwrap() error { return e.error }

// planNAT says whether ours has to be created. Windows supports a single one, and
// Microsoft warns that a second leaves the system in an unknown state. Any that
// covers the guests is as good as ours.
func planNAT(guests netip.Prefix, nats []nat) (create bool, err error) {
	var other *nat
	for _, n := range nats {
		p, err := netip.ParsePrefix(n.Prefix)
		if err == nil && p.Masked().Contains(guests.Addr()) && p.Bits() <= guests.Bits() {
			return false, nil
		}
		if n.Name != network {
			other = &n
		}
	}
	if other == nil {
		return true, nil
	}
	return false, natError{fmt.Errorf("Windows supports one NAT network and %q (%s) exists already: "+
		"remove it with `Remove-NetNat -Name %q`, or set network.subnet to an unused part of it", other.Name, other.Prefix, other.Name)}
}

// overlap finds an address of this machine in the network of the guests.
func overlap(guests netip.Prefix, adapters []adapter) error {
	for _, a := range adapters {
		if strings.HasPrefix(a.Name, "vEthernet ("+network+")") {
			continue
		}
		for _, p := range a.Addresses {
			if p.Overlaps(guests) {
				return fmt.Errorf("the network of the guests, %s, overlaps with %s of the adapter %q: "+
					"set network.subnet to a private network that this machine does not use", guests, p, a.Name)
			}
		}
	}
	return nil
}

// resolvers returns the DNS servers for guests: the configured ones or those that
// this machine asks. Guests ask them directly, so it leaves out what only answers
// here, and IPv6.
func resolvers(configured []string, uplink *adapter, guests netip.Prefix) []netip.Addr {
	var list, out []netip.Addr
	for _, s := range configured {
		if a, err := netip.ParseAddr(s); err == nil {
			list = append(list, a)
		}
	}
	if len(configured) == 0 && uplink != nil {
		list = uplink.DNS
	}
	for _, a := range list {
		a = a.Unmap()
		if a.Is4() && !a.IsUnspecified() && !a.IsLoopback() && !a.IsLinkLocalUnicast() && !guests.Contains(a) &&
			!slices.Contains(out, a) && len(out) < 4 {
			out = append(out, a)
		}
	}
	return out
}

// surroundings are what the guests' network depends on and nobody configures.
type surroundings struct {
	adapters []adapter
	uplink   *adapter     // the way to the internet, nil while there is none
	link     *adapter     // our side of the guests' network, nil while it does not exist
	own      []netip.Addr // public addresses of this machine
}

func (b *Backend) look() (surroundings, error) {
	list, uplink, err := b.sys.adapters()
	if err != nil {
		return surroundings{}, fmt.Errorf("cannot list the network adapters: %w", err)
	}
	s := surroundings{adapters: list}
	for _, a := range list {
		if a.Index == uplink {
			s.uplink = &a
		}
		for _, p := range a.Addresses {
			if p.Addr() == b.host {
				s.link = &a
			}
			if !slices.ContainsFunc(reserved, func(r netip.Prefix) bool { return r.Contains(p.Addr()) }) {
				s.own = append(s.own, p.Addr())
			}
		}
	}
	slices.SortFunc(s.own, netip.Addr.Compare)
	return s, nil
}

// policy is what guests may reach at the moment.
func (b *Backend) policy(s surroundings) policy {
	b.mu.Lock()
	defer b.mu.Unlock()
	return policy{subnet: b.subnet, host: b.host, port: b.port, private: b.private, own: s.own, dns: resolvers(b.Network.DNS, s.uplink, b.subnet)}
}

// Configure sets which private networks guests may reach.
func (b *Backend) Configure(ctx context.Context, allowPrivate []string) error {
	private := make([]netip.Prefix, 0, len(allowPrivate))
	for _, s := range allowPrivate {
		p, err := netip.ParsePrefix(s)
		if a, e := netip.ParseAddr(s); e == nil {
			p, err = a.Prefix(a.BitLen())
		}
		if err != nil {
			return fmt.Errorf("network.allow_private: %q is not an address or network", s)
		}
		if p.Addr().Is4() { // guests have no IPv6
			private = append(private, p.Masked())
		}
	}
	if len(private) > 200 {
		return errors.New("network.allow_private: Hyper-V machines can handle up to 200 networks")
	}
	b.mu.Lock()
	b.private = private
	b.mu.Unlock()
	err := b.connect(ctx)
	if _, ok := errors.AsType[natError](err); ok {
		err = nil // Probe and Start say so
	}
	return errors.Join(err, b.enforce(ctx))
}

// enforce brings the rules of all VMs up to date.
func (b *Backend) enforce(ctx context.Context) error {
	if b.Network.Unprotected {
		return nil
	}
	s, err := b.look()
	if err != nil {
		return err
	}
	want := b.policy(s)
	b.mu.Lock()
	before := b.enforced
	b.mu.Unlock()
	if before != nil {
		// Without a connection there are no DNS servers. The guests still have the
		// previous ones and need them again when it is back.
		if s.uplink == nil {
			want.dns = before.dns
		}
		if reflect.DeepEqual(*before, want) {
			return nil
		}
	}
	b.starting.Lock()
	defer b.starting.Unlock()
	b.mu.Lock()
	vms := make(map[string]record, len(b.vms))
	for id, r := range b.vms {
		vms[id] = r
	}
	b.enforced = nil
	b.mu.Unlock()
	for id, r := range vms {
		in := map[string]any{"name": prefix + id, "rules": want.rules(r.Address, r.Build)}
		if e := b.shell.call(ctx, time.Minute, "protect", in, nil); e != nil {
			err = errors.Join(err, fmt.Errorf("cannot change what VM %s may reach: %w", id, e))
		}
	}
	if err == nil {
		b.mu.Lock()
		b.enforced = &want
		b.mu.Unlock()
	}
	return err
}

// connect makes sure that the network of the guests exists: the switch, our address
// on it, the openings in this machine's firewall and the NAT. Others can remove any
// of them, so it looks again every minute, and at once when our address is gone.
func (b *Backend) connect(ctx context.Context) error {
	b.setup.Lock()
	defer b.setup.Unlock()
	s, err := b.look()
	if err == nil {
		err = overlap(b.subnet, s.adapters)
	}
	if err != nil {
		return err
	}
	b.mu.Lock()
	port, listener, noNAT := b.port, b.listener, b.noNAT
	b.mu.Unlock()
	if s.link != nil && time.Since(b.connected) < time.Minute {
		return noNAT
	}
	lost := s.link == nil && !b.connected.IsZero()
	if lost {
		b.Log.Warn("the network of the guests is gone, creating it again")
	}
	var out struct {
		NATs []nat `json:"nats"`
	}
	in := map[string]any{"name": network, "address": b.host, "bits": b.subnet.Bits(), "subnet": b.subnet, "port": port}
	if err := b.shell.call(ctx, 2*time.Minute, "network", in, &out); err != nil {
		return fmt.Errorf("cannot set up the network of the guests: %w", err)
	}
	// Windows first makes sure that nobody else has a new address.
	if err := retry(ctx, func() (err error) {
		if s, err = b.look(); err == nil && s.link == nil {
			err = fmt.Errorf("Windows does not let the address %s of the switch %q be used", b.host, network)
		}
		return err
	}); err != nil {
		return err
	}
	create, err := planNAT(b.subnet, out.NATs)
	if create {
		if err = b.shell.call(ctx, time.Minute, "nat", map[string]any{"name": network, "subnet": b.subnet}, nil); err != nil {
			err = natError{fmt.Errorf("cannot create the NAT network of the guests: %w", err)}
		}
	}
	if err != nil && noNAT == nil {
		b.Log.Error("guests have no way to the internet", "error", err)
	}
	b.mu.Lock()
	b.noNAT = err
	b.mu.Unlock()
	b.connected = time.Now()
	if lost && listener != nil {
		if err := listener.reopen(); err != nil {
			return err
		}
	}
	return err
}

// Listen opens the port on our address in the guests' network.
func (b *Backend) Listen(ctx context.Context, port int) (net.Listener, string, error) {
	if err := b.prepare(); err != nil {
		return nil, "", err
	}
	b.mu.Lock()
	b.port = port
	b.mu.Unlock()
	if err := b.connect(ctx); err != nil {
		if _, ok := errors.AsType[natError](err); !ok {
			return nil, "", b.explain(ctx, err)
		}
	}
	address := netip.AddrPortFrom(b.host, uint16(port)).String()
	l := &listener{open: func() (l net.Listener, err error) {
		// The previous process of the agent may still be closing its own.
		err = retry(ctx, func() (err error) {
			l, err = (&net.ListenConfig{}).Listen(ctx, "tcp4", address)
			return err
		})
		return l, err
	}}
	if err := l.reopen(); err != nil {
		return nil, "", fmt.Errorf("cannot open the port for guests: %w", err)
	}
	b.mu.Lock()
	b.listener = l
	b.mu.Unlock()
	go b.images.run(ctx)
	return l, "http://" + address, nil
}

// Leave takes back what guests needed on this machine, once there are none.
func (b *Backend) Leave(ctx context.Context) error {
	return b.shell.call(ctx, time.Minute, "leave", map[string]any{"name": network}, nil)
}

// listener goes on when its address was gone for a while.
type listener struct {
	open func() (net.Listener, error)

	mu     sync.Mutex
	inner  net.Listener
	closed bool
}

func (l *listener) reopen() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	if l.inner != nil {
		l.inner.Close()
	}
	n, err := l.open()
	if err != nil {
		return err
	}
	l.inner = n
	return nil
}

func (l *listener) current() net.Listener {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inner
}

func (l *listener) Accept() (net.Conn, error) {
	for {
		inner := l.current()
		c, err := inner.Accept()
		if err == nil || l.current() == inner {
			return c, err
		}
	}
}

func (l *listener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	return l.inner.Close()
}

func (l *listener) Addr() net.Addr { return l.current().Addr() }
