package auth

import (
	"maps"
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
	// maxAddresses bounds the memory that strangers can make us use.
	maxAddresses = 10000
)

// limiter allows every address some attempts to sign in per minute.
type limiter struct {
	mu        sync.Mutex
	addresses map[netip.Prefix]*rate.Limiter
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
	if len(l.addresses) >= maxAddresses {
		maps.DeleteFunc(l.addresses, func(_ netip.Prefix, r *rate.Limiter) bool { return r.Tokens() >= triesAtOnce })
	}
	if len(l.addresses) >= maxAddresses {
		clear(l.addresses)
	}
	r := l.addresses[key]
	if r == nil {
		if l.addresses == nil {
			l.addresses = map[netip.Prefix]*rate.Limiter{}
		}
		r = rate.NewLimiter(rate.Every(triesEvery), triesAtOnce)
		l.addresses[key] = r
	}
	return r.Allow()
}

// address is where a request comes from. A proxy on this machine says for whom
// it asks.
func address(r *http.Request) netip.Addr {
	from, _ := netip.ParseAddrPort(r.RemoteAddr)
	a := from.Addr().Unmap()
	if a.IsLoopback() {
		all := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
		last := strings.TrimSpace(all[strings.LastIndex(all, ",")+1:])
		if other, err := netip.ParseAddr(last); err == nil {
			return other.Unmap()
		}
	}
	return a
}
