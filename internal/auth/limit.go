package auth

import (
	"container/list"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	// A whole company may share the address of a proxy, so this is generous.
	// Nothing that can be tried here is short enough to be guessed anyway.
	triesAtOnce = 30
	triesEvery  = 2 * time.Second
	// Entry GET routes allow a higher burst while still capping per-IP floods.
	entryAtOnce = 60
	entryEvery  = time.Second
	// Per-address cap for signin.refused audit events so one noisy address cannot
	// exhaust the global audit budget (100) and hide other addresses, while still
	// leaving headroom for shared office NAT addresses.
	refusalAuditAtOnce = 20
	refusalAuditEvery  = time.Minute
	// maxAddresses bounds the memory that strangers can make us use.
	maxAddresses = 10000
)

type limitEntry struct {
	key      netip.Prefix
	limiter  *rate.Limiter
	lastSeen time.Time
}

// limiter allows every address some attempts within a window, using O(1)
// LRU/TTL eviction so flooding new addresses never resets active buckets.
type limiter struct {
	mu        sync.Mutex
	burst     int
	every     time.Duration
	ttl       time.Duration
	max       int
	now       func() time.Time
	addresses map[netip.Prefix]*list.Element
	order     list.List // front = most recently used, back = least recently used
	overflow  *rate.Limiter
}

func (l *limiter) allow(a netip.Addr) bool {
	bits := a.BitLen()
	if a.Is6() {
		bits = 64 // what a single customer gets
	}
	key, err := a.Prefix(bits)
	if err != nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	burst, every, maxEntries := l.burst, l.every, l.max
	if burst <= 0 {
		burst = triesAtOnce
	}
	if every <= 0 {
		every = triesEvery
	}
	if maxEntries <= 0 {
		maxEntries = maxAddresses
	}
	ttl := l.ttl
	if ttl <= 0 {
		ttl = time.Duration(burst) * every
	}
	nowFn := l.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()

	if l.addresses == nil {
		l.addresses = map[netip.Prefix]*list.Element{}
		l.order.Init()
	}
	if elem, ok := l.addresses[key]; ok {
		entry := elem.Value.(*limitEntry)
		entry.lastSeen = now
		l.order.MoveToFront(elem)
		return entry.limiter.AllowN(now, 1)
	}
	if len(l.addresses) >= maxEntries {
		// Evict only the single least-recently-used entry if it is past TTL.
		// Never clear all active buckets or evict active attacker buckets.
		back := l.order.Back()
		if back == nil || now.Sub(back.Value.(*limitEntry).lastSeen) < ttl {
			if l.overflow == nil {
				l.overflow = rate.NewLimiter(rate.Every(every), burst)
			}
			return l.overflow.AllowN(now, 1)
		}
		evicted := back.Value.(*limitEntry)
		delete(l.addresses, evicted.key)
		l.order.Remove(back)
	}
	r := rate.NewLimiter(rate.Every(every), burst)
	entry := &limitEntry{key: key, limiter: r, lastSeen: now}
	l.addresses[key] = l.order.PushFront(entry)
	return r.AllowN(now, 1)
}

func isTrustedProxy(addr netip.Addr, trusted []netip.Prefix) bool {
	if !addr.IsValid() {
		return false
	}
	for _, p := range trusted {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// address is where a request comes from. X-Forwarded-For is only trusted when
// the connecting peer matches an explicitly configured trusted_proxies CIDR,
// peeling trusted hops right-to-left.
func address(r *http.Request, trusted ...netip.Prefix) netip.Addr {
	from, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	peer := from.Addr().Unmap()
	if len(trusted) == 0 || !isTrustedProxy(peer, trusted) {
		return peer
	}
	values := r.Header.Values("X-Forwarded-For")
	if len(values) == 0 {
		return peer
	}
	all := strings.Join(values, ",")
	parts := strings.Split(all, ",")
	lastValid := peer
	for i := len(parts) - 1; i >= 0; i-- {
		raw := strings.TrimSpace(parts[i])
		if raw == "" {
			continue
		}
		hop, err := parseForwardedAddr(raw)
		if err != nil {
			return lastValid
		}
		hop = hop.Unmap()
		lastValid = hop
		if !isTrustedProxy(hop, trusted) {
			return hop
		}
	}
	return lastValid
}

// parseForwardedAddr parses an X-Forwarded-For element accepting bare IPv4/IPv6,
// IPv4:port, [IPv6]:port, and [IPv6], while rejecting zone IDs and bracketed IPv4.
func parseForwardedAddr(raw string) (netip.Addr, error) {
	if addr, err := netip.ParseAddr(raw); err == nil {
		if addr.Zone() != "" {
			return netip.Addr{}, errInvalidForwardedAddr
		}
		return addr, nil
	}
	if ap, err := netip.ParseAddrPort(raw); err == nil {
		if ap.Addr().Zone() != "" {
			return netip.Addr{}, errInvalidForwardedAddr
		}
		return ap.Addr(), nil
	}
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		if addr, err := netip.ParseAddr(raw[1 : len(raw)-1]); err == nil && addr.Is6() && addr.Zone() == "" {
			return addr, nil
		}
	}
	return netip.Addr{}, errInvalidForwardedAddr
}

var errInvalidForwardedAddr = &forwardedAddrError{}

type forwardedAddrError struct{}

func (*forwardedAddrError) Error() string { return "invalid forwarded address" }
