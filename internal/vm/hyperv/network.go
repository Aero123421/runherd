package hyperv

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/vm"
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
	uplink   *adapter       // the way to the internet, nil while there is none
	link     *adapter       // our side of the guests' network, nil while it does not exist
	own      []netip.Prefix // addresses of this machine that are not for guests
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
			} else {
				s.own = append(s.own, p)
			}
		}
	}
	slices.SortFunc(s.own, netip.Prefix.Compare)
	return s, nil
}

func cloneReach(r api.Reach) api.Reach {
	r.Allow = slices.Clone(r.Allow)
	r.Block = slices.Clone(r.Block)
	if r.AllowProxy != nil {
		ap := *r.AllowProxy
		r.AllowProxy = &ap
	}
	return r
}

func hasAddr(prefixes []netip.Prefix, addr netip.Addr) bool {
	addr = addr.Unmap()
	for _, p := range prefixes {
		if p.Addr().Unmap() == addr {
			return true
		}
	}
	return false
}

// policyFor builds the guest network policy for the current DNS mode.
var errTooManyNetworks = errors.New("network.allow_private and network.block: Hyper-V machines can handle up to 200 networks")

func hostLinkMAC(s surroundings) string {
	if s.link == nil || len(s.link.MAC) != 6 {
		return ""
	}
	allZero, allFF := true, true
	for _, b := range s.link.MAC {
		if b != 0 {
			allZero = false
		}
		if b != 0xff {
			allFF = false
		}
	}
	if allZero || allFF {
		return ""
	}
	return windowsMAC(s.link.MAC)
}

func (b *Backend) failClosedPolicy(localDNS bool) policy {
	return policy{subnet: b.subnet, host: b.host, port: b.port, localDNS: localDNS, failClosed: true}
}

func (b *Backend) policyFor(s surroundings, localDNS bool) (policy, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.reach.Allow)+len(b.reach.Block) > 200 && !b.Network.Unprotected {
		return policy{}, errTooManyNetworks
	}
	reach := cloneReach(b.reach)
	if reach.AllowProxy != nil {
		addr := reach.AllowProxy.Addr().Unmap()
		if b.subnet.Contains(addr) || hasAddr(s.own, addr) {
			reach.AllowProxy = nil
		}
	}
	p := policy{subnet: b.subnet, host: b.host, port: b.port, localDNS: localDNS, hostMAC: hostLinkMAC(s), reach: reach}
	if localDNS {
		p.dns = []netip.Addr{b.host}
	} else {
		p.dns = resolvers(b.Network.DNS, s.uplink, b.subnet)
	}
	for _, a := range s.own {
		// The others are out of reach anyway, and may come and go without new rules.
		if alone := netip.PrefixFrom(a.Addr(), a.Addr().BitLen()); !vm.Within(alone, vm.Reserved) || vm.Within(alone, reach.Allow) {
			p.own = append(p.own, a)
		}
	}
	return p, nil
}

// withoutNATError removes any natError from err while keeping other errors
// joined alongside it (such as listener or DNS reopen failures).
func withoutNATError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[natError](err); !ok {
		return err
	}
	if u, ok := err.(interface{ Unwrap() []error }); ok {
		var rest []error
		for _, e := range u.Unwrap() {
			if e = withoutNATError(e); e != nil {
				rest = append(rest, e)
			}
		}
		return errors.Join(rest...)
	}
	return nil
}

// Configure sets which networks guests may reach.
func (b *Backend) Configure(ctx context.Context, r api.Reach) error {
	b.mu.Lock()
	b.reach = cloneReach(r)
	b.mu.Unlock()
	err := withoutNATError(b.connect(ctx))
	return errors.Join(err, b.enforce(ctx))
}

type protectRequest struct {
	vmTarget
	HostMAC string `json:"hostMac,omitempty"`
	Rules   []rule `json:"rules"`
}

// enforceRefreshInterval bounds how long cached VM protection state is trusted
// before re-applying Set-VMNetworkProtection to repair external ACL, guard, or
// extended port rule drift.
const enforceRefreshInterval = 10 * time.Minute

func policyRefreshDue(before *policy, beforeAt time.Time, want policy, now time.Time) bool {
	return before == nil || !reflect.DeepEqual(*before, want) || beforeAt.IsZero() || now.Sub(beforeAt) >= enforceRefreshInterval
}

func staleRefreshDue(done map[string]string, doneAt map[string]time.Time, id, hostMAC string, now time.Time) bool {
	if hostMAC == "" || done[id] != hostMAC {
		return true
	}
	at := doneAt[id]
	return at.IsZero() || now.Sub(at) >= enforceRefreshInterval
}

// enforce brings the rules of all VMs up to date and refreshes upstream DNS servers.
func (b *Backend) enforce(ctx context.Context) error {
	b.reloadBroken()
	b.mu.Lock()
	dnsSrv := b.dns
	b.mu.Unlock()
	if dnsSrv != nil {
		dnsSrv.refresh()
	}
	if b.Network.Unprotected {
		return nil
	}
	s, err := b.look()
	if err != nil {
		return err
	}
	now := time.Now()
	hostMAC := hostLinkMAC(s)
	var policyErr error
	wantLocal, err := b.policyFor(s, true)
	if err != nil {
		if !errors.Is(err, errTooManyNetworks) {
			return err
		}
		policyErr = err
		wantLocal = b.failClosedPolicy(true)
		wantLocal.hostMAC = hostMAC
	}
	wantDirect, err := b.policyFor(s, false)
	if err != nil {
		if !errors.Is(err, errTooManyNetworks) {
			return err
		}
		policyErr = err
		wantDirect = b.failClosedPolicy(false)
		wantDirect.hostMAC = hostMAC
	}
	b.mu.Lock()
	brokenIDs := slices.Sorted(maps.Keys(b.broken))
	var brokenErr error
	if len(brokenIDs) > 0 {
		brokenErr = fmt.Errorf("cannot enforce network policy on VM(s) with invalid vm.json: %s", strings.Join(brokenIDs, ", "))
		b.enforcedLocal = nil
		b.enforcedDirect = nil
	}
	beforeLocal, beforeDirect := b.protectedLocal, b.protectedDirect
	beforeLocalAt, beforeDirectAt := b.protectedLocalAt, b.protectedDirectAt
	hasActualLocal, hasActualDirect, hasStale := false, false, false
	for id, r := range b.vms {
		if _, broken := b.broken[id]; broken {
			continue
		}
		if !b.subnetContainsGuest(r.Address) {
			if staleRefreshDue(b.staleClosed, b.staleClosedAt, id, hostMAC, now) {
				hasStale = true
			}
			continue
		}
		if r.LocalDNS {
			hasActualLocal = true
		} else {
			hasActualDirect = true
		}
	}
	hasLocal, hasDirect := hasActualLocal, hasActualDirect
	if !hasLocal && !hasDirect {
		if dnsSrv != nil {
			hasLocal = true
		} else {
			hasDirect = true
		}
	}
	b.mu.Unlock()

	if !wantDirect.failClosed && beforeDirect != nil && !beforeDirect.failClosed && s.uplink == nil {
		// Without a connection there are no DNS servers. Legacy direct-DNS guests
		// still have the previous ones and need them again when it is back.
		wantDirect.dns = beforeDirect.dns
	}
	needLocal := hasLocal && policyRefreshDue(beforeLocal, beforeLocalAt, wantLocal, now)
	needDirect := hasDirect && policyRefreshDue(beforeDirect, beforeDirectAt, wantDirect, now)
	if !needLocal && !needDirect && !hasStale {
		if brokenErr == nil {
			b.mu.Lock()
			if len(b.broken) == 0 {
				if hasLocal && b.enforcedLocal == nil && b.protectedLocal != nil && reflect.DeepEqual(*b.protectedLocal, wantLocal) {
					b.enforcedLocal = b.protectedLocal
				}
				if hasDirect && b.enforcedDirect == nil && b.protectedDirect != nil && reflect.DeepEqual(*b.protectedDirect, wantDirect) {
					b.enforcedDirect = b.protectedDirect
				}
			}
			b.mu.Unlock()
		}
		return errors.Join(policyErr, brokenErr)
	}

	b.starting.Lock()
	defer b.starting.Unlock()
	b.mu.Lock()
	brokenIDs = slices.Sorted(maps.Keys(b.broken))
	if len(brokenIDs) > 0 {
		brokenErr = fmt.Errorf("cannot enforce network policy on VM(s) with invalid vm.json: %s", strings.Join(brokenIDs, ", "))
	} else {
		brokenErr = nil
	}
	vms := make(map[string]record, len(b.vms))
	staleDone := maps.Clone(b.staleClosed)
	staleDoneAt := maps.Clone(b.staleClosedAt)
	hasActualLocal, hasActualDirect = false, false
	for id, r := range b.vms {
		if _, broken := b.broken[id]; broken {
			continue
		}
		vms[id] = r
		if b.subnetContainsGuest(r.Address) {
			if r.LocalDNS {
				hasActualLocal = true
			} else {
				hasActualDirect = true
			}
		}
	}
	if needLocal || brokenErr != nil {
		b.enforcedLocal = nil
	}
	if needDirect || brokenErr != nil {
		b.enforcedDirect = nil
	}
	if needLocal {
		b.protectedLocal = nil
		b.protectedLocalAt = time.Time{}
	}
	if needDirect {
		b.protectedDirect = nil
		b.protectedDirectAt = time.Time{}
	}
	b.mu.Unlock()

	needAnyProtect := false
	for id, r := range vms {
		if !b.subnetContainsGuest(r.Address) {
			if staleRefreshDue(staleDone, staleDoneAt, id, hostMAC, now) {
				needAnyProtect = true
				break
			}
			continue
		}
		if (r.LocalDNS && needLocal) || (!r.LocalDNS && needDirect) {
			needAnyProtect = true
			break
		}
	}
	if needAnyProtect && hostMAC == "" {
		return errors.Join(policyErr, brokenErr, errors.New("cannot enforce network policy: the network of the guests has no valid host MAC address"))
	}

	var localErr, directErr, staleErr error
	var newlyClosed []string
	for id, r := range vms {
		if !b.subnetContainsGuest(r.Address) {
			if !staleRefreshDue(staleDone, staleDoneAt, id, hostMAC, now) {
				continue
			}
			p := b.failClosedPolicy(r.LocalDNS)
			in := protectRequest{vmTarget: b.targetFor(id, r, true), HostMAC: hostMAC, Rules: p.rules(r.Address, false)}
			if e := b.shell.call(ctx, time.Minute, "protect", in, nil); e != nil {
				staleErr = errors.Join(staleErr, fmt.Errorf("cannot isolate stale-subnet VM %s: %w", id, e))
			} else {
				newlyClosed = append(newlyClosed, id)
			}
			continue
		}
		if r.LocalDNS && !needLocal {
			continue
		}
		if !r.LocalDNS && !needDirect {
			continue
		}
		p := wantDirect
		if r.LocalDNS {
			p = wantLocal
		}
		in := protectRequest{vmTarget: b.targetFor(id, r, true), HostMAC: hostMAC, Rules: p.rules(r.Address, r.Build)}
		if e := b.shell.call(ctx, time.Minute, "protect", in, nil); e != nil {
			wrapped := fmt.Errorf("cannot change what VM %s may reach: %w", id, e)
			if r.LocalDNS {
				localErr = errors.Join(localErr, wrapped)
			} else {
				directErr = errors.Join(directErr, wrapped)
			}
		}
	}
	b.mu.Lock()
	brokenNow := len(b.broken) > 0
	if needLocal && localErr == nil && (hasActualLocal || (brokenErr == nil && !brokenNow)) {
		b.protectedLocal = &wantLocal
		b.protectedLocalAt = now
	}
	if needDirect && directErr == nil && (hasActualDirect || (brokenErr == nil && !brokenNow)) {
		b.protectedDirect = &wantDirect
		b.protectedDirectAt = now
	}
	if brokenErr == nil && !brokenNow {
		if needLocal && localErr == nil {
			b.enforcedLocal = &wantLocal
		}
		if needDirect && directErr == nil {
			b.enforcedDirect = &wantDirect
		}
	} else {
		b.enforcedLocal = nil
		b.enforcedDirect = nil
	}
	for _, id := range newlyClosed {
		if _, ok := b.vms[id]; ok {
			if _, isBroken := b.broken[id]; !isBroken {
				if b.staleClosedAt == nil {
					b.staleClosedAt = map[string]time.Time{}
				}
				b.staleClosed[id] = hostMAC
				b.staleClosedAt[id] = now
			}
		}
	}
	b.mu.Unlock()
	return errors.Join(policyErr, brokenErr, localErr, directErr, staleErr)
}

func (b *Backend) reopenPending() error {
	b.mu.Lock()
	listener, dnsSrv := b.listener, b.dns
	if listener == nil {
		b.reopenListener = false
	}
	if dnsSrv == nil {
		b.reopenDNS = false
	}
	needListener := b.reopenListener
	needDNS := b.reopenDNS || (dnsSrv != nil && dnsSrv.needsReopen())
	b.mu.Unlock()

	var reopenErr error
	if needListener {
		if err := listener.reopen(); err != nil {
			reopenErr = errors.Join(reopenErr, err)
		} else {
			b.mu.Lock()
			if b.listener == listener {
				b.reopenListener = false
			}
			b.mu.Unlock()
		}
	}
	if needDNS {
		if err := dnsSrv.reopen(); err != nil {
			reopenErr = errors.Join(reopenErr, err)
		} else {
			b.mu.Lock()
			if b.dns == dnsSrv {
				b.reopenDNS = dnsSrv.needsReopen()
			}
			b.mu.Unlock()
		}
	}
	return reopenErr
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
	port, noNAT := b.port, b.noNAT
	if b.listener == nil {
		b.reopenListener = false
	}
	if b.dns == nil {
		b.reopenDNS = false
	}
	needReopen := b.reopenListener || b.reopenDNS || (b.dns != nil && b.dns.needsReopen())
	b.mu.Unlock()
	if s.link != nil && time.Since(b.connected) < time.Minute {
		if needReopen {
			return errors.Join(noNAT, b.reopenPending())
		}
		return noNAT
	}
	lost := s.link == nil && !b.connected.IsZero()
	if lost {
		b.Log.Warn("the network of the guests is gone, creating it again")
		b.mu.Lock()
		if b.listener != nil {
			b.reopenListener = true
		}
		if b.dns != nil {
			b.reopenDNS = true
		}
		b.mu.Unlock()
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
	return errors.Join(err, b.reopenPending())
}

// Listen opens the port on our address in the guests' network and starts the local
// DNS forwarder on host:53 (UDP and TCP).
func (b *Backend) Listen(ctx context.Context, port int) (net.Listener, string, error) {
	if err := b.prepare(); err != nil {
		return nil, "", err
	}
	b.mu.Lock()
	b.port = port
	dnsPort := b.dnsPort
	b.mu.Unlock()
	if err := withoutNATError(b.connect(ctx)); err != nil {
		explained := b.explain(ctx, err)
		if _, isNAT := errors.AsType[natError](explained); isNAT {
			explained = err
		}
		return nil, "", explained
	}
	d := newDNSForwarder(ctx, b, dnsPort)
	if err := d.reopen(); err != nil {
		_ = d.close()
		return nil, "", err
	}
	if err := ctx.Err(); err != nil {
		_ = d.close()
		return nil, "", err
	}
	address := netip.AddrPortFrom(b.host, uint16(port)).String()
	l := &listener{
		open: func() (l net.Listener, err error) {
			// The previous process of the agent may still be closing its own.
			err = retry(ctx, func() (err error) {
				l, err = (&net.ListenConfig{}).Listen(ctx, "tcp4", address)
				return err
			})
			return l, err
		},
		onClose: func() {
			_ = d.close()
			b.mu.Lock()
			if b.dns == d {
				b.dns = nil
			}
			b.mu.Unlock()
		},
	}
	if err := l.reopen(); err != nil {
		_ = d.close()
		return nil, "", fmt.Errorf("cannot open the port for guests: %w", err)
	}
	b.mu.Lock()
	b.listener = l
	b.dns = d
	b.reopenListener = false
	b.reopenDNS = d.needsReopen()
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
	open     func() (net.Listener, error)
	onClose  func()
	reopenMu sync.Mutex

	mu       sync.Mutex
	inner    net.Listener
	lastAddr net.Addr
	ready    chan struct{} // closed when inner is set or the listener is closed
	closed   bool
}

func (l *listener) reopen() error {
	l.reopenMu.Lock()
	defer l.reopenMu.Unlock()
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	old := l.inner
	l.inner = nil
	if l.ready == nil {
		l.ready = make(chan struct{})
	}
	l.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	n, err := l.open()
	if err != nil {
		return err
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		_ = n.Close()
		return nil
	}
	l.inner = n
	l.lastAddr = n.Addr()
	if l.ready != nil {
		close(l.ready)
		l.ready = nil
	}
	l.mu.Unlock()
	return nil
}

func (l *listener) current() net.Listener {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inner
}

func (l *listener) Accept() (net.Conn, error) {
	for {
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			return nil, net.ErrClosed
		}
		inner := l.inner
		ready := l.ready
		l.mu.Unlock()
		if inner == nil {
			<-ready
			continue
		}
		c, err := inner.Accept()
		if err == nil {
			return c, nil
		}
		l.mu.Lock()
		same := !l.closed && l.inner == inner
		closed := l.closed
		l.mu.Unlock()
		if closed || same {
			return c, err
		}
	}
}

func (l *listener) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	inner := l.inner
	l.inner = nil
	if l.ready != nil {
		close(l.ready)
		l.ready = nil
	}
	onClose := l.onClose
	l.mu.Unlock()
	if onClose != nil {
		onClose()
	}
	if inner != nil {
		return inner.Close()
	}
	return nil
}

func (l *listener) Addr() net.Addr {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inner != nil {
		return l.inner.Addr()
	}
	return l.lastAddr
}
