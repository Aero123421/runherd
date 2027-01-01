package server

import (
	"cmp"
	"net/netip"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

const (
	minSwarmBlobSize = 1 << 20 // 1 MiB
	maxSwarmDigests  = 1024
	maxSwarmPeers    = 16
	maxSwarmLeechers = 4
	swarmTTL         = 2 * time.Minute
)

// peerOriginAddr extracts a literal IP address from a peer URL or origin string
// without performing DNS lookups.
func peerOriginAddr(rawURL string) (netip.Addr, bool) {
	if rawURL == "" {
		return netip.Addr{}, false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return netip.Addr{}, false
	}
	host := u.Hostname()
	if host == "" {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

// sameSubnet reports whether two literal IP addresses share a /24 (IPv4) or
// /64 (IPv6) prefix.
func sameSubnet(a, b netip.Addr) bool {
	if !a.IsValid() || !b.IsValid() || a.Is4() != b.Is4() {
		return false
	}
	bits := 64
	if a.Is4() {
		bits = 24
	}
	p, err := a.Prefix(bits)
	if err != nil {
		return false
	}
	return p.Contains(b)
}

func samePeerSubnet(askingPeerURL, sourceURL string) bool {
	a, okA := peerOriginAddr(askingPeerURL)
	b, okB := peerOriginAddr(sourceURL)
	if !okA || !okB {
		return false
	}
	return sameSubnet(a, b)
}

func machineLoadPct(m api.Machine) int {
	pct := 0
	if m.State.Room.CPU > 0 {
		pct = min(100, m.Used.CPU*100/m.State.Room.CPU)
	}
	if m.State.Building.CPU > 0 || m.State.Building.MemoryMiB > 0 {
		pct = min(100, pct+35)
	}
	return pct
}

func sourceModeRank(mode string) int {
	switch mode {
	case "dedicated":
		return 0
	case "shared":
		return 2
	default:
		return 1
	}
}

func sortBlobSources(sources []api.BlobSource) {
	slices.SortStableFunc(sources, func(a, b api.BlobSource) int {
		if a.Partial != b.Partial {
			if !a.Partial {
				return -1
			}
			return 1
		}
		aSSD, bSSD := a.Tier == "ssd", b.Tier == "ssd"
		if aSSD != bSSD {
			if aSSD {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(sourceModeRank(a.Mode), sourceModeRank(b.Mode)); c != 0 {
			return c
		}
		if a.SameSubnet != b.SameSubnet {
			if a.SameSubnet {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.LoadPct, b.LoadPct)
	})
}

// enrichBlobSource fills structural routing hints on s from askingPeerURL and m.
func enrichBlobSource(s *api.BlobSource, askingPeerURL string, m api.Machine) {
	s.Mode = m.State.Mode
	s.LoadPct = machineLoadPct(m)
	s.SameSubnet = samePeerSubnet(askingPeerURL, s.URL)
}

type swarmEntry struct {
	peers map[string]time.Time
	last  time.Time
}

// swarmTracker remembers peer-capable agents recently directed to fetch a
// cache blob so concurrent leechers can relay verified chunks to one another
// without touching the database.
type swarmTracker struct {
	mu      sync.Mutex
	digests map[string]*swarmEntry
}

func (st *swarmTracker) record(digest, agentID string, now time.Time) {
	if digest == "" || agentID == "" {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.digests == nil {
		st.digests = map[string]*swarmEntry{}
	}
	e := st.digests[digest]
	if e == nil {
		if len(st.digests) >= maxSwarmDigests {
			st.pruneLocked(now)
		}
		if len(st.digests) >= maxSwarmDigests {
			var oldestKey string
			var oldest time.Time
			for k, cand := range st.digests {
				if oldestKey == "" || cand.last.Before(oldest) {
					oldestKey, oldest = k, cand.last
				}
			}
			if oldestKey != "" {
				delete(st.digests, oldestKey)
			}
		}
		e = &swarmEntry{peers: map[string]time.Time{}}
		st.digests[digest] = e
	}
	cutoff := now.Add(-swarmTTL)
	for id, seen := range e.peers {
		if seen.Before(cutoff) {
			delete(e.peers, id)
		}
	}
	if _, exists := e.peers[agentID]; !exists && len(e.peers) >= maxSwarmPeers {
		var oldestID string
		var oldest time.Time
		for id, seen := range e.peers {
			if oldestID == "" || seen.Before(oldest) {
				oldestID, oldest = id, seen
			}
		}
		if oldestID != "" {
			delete(e.peers, oldestID)
		}
	}
	e.peers[agentID] = now
	e.last = now
}

func (st *swarmTracker) pruneLocked(now time.Time) {
	cutoff := now.Add(-swarmTTL)
	for digest, e := range st.digests {
		for id, seen := range e.peers {
			if seen.Before(cutoff) {
				delete(e.peers, id)
			}
		}
		if len(e.peers) == 0 || e.last.Before(cutoff) {
			delete(st.digests, digest)
		}
	}
}

func (st *swarmTracker) leechers(digest, asking, askingPeerURL string, machines []api.Machine, exclude map[string]bool, limit int, now time.Time) []api.BlobSource {
	if limit <= 0 {
		return nil
	}
	st.mu.Lock()
	e := st.digests[digest]
	if e == nil {
		st.mu.Unlock()
		return nil
	}
	cutoff := now.Add(-swarmTTL)
	var ids []string
	for id, seen := range e.peers {
		if seen.Before(cutoff) {
			delete(e.peers, id)
			continue
		}
		if id != asking && !exclude[id] {
			ids = append(ids, id)
		}
	}
	if len(e.peers) == 0 {
		delete(st.digests, digest)
	}
	st.mu.Unlock()
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	byID := make(map[string]api.Machine, len(machines))
	for _, m := range machines {
		if m.Online {
			byID[m.ID] = m
		}
	}
	var out []api.BlobSource
	for _, id := range ids {
		m, ok := byID[id]
		if !ok {
			continue
		}
		u := peerBlobURL(m.Facts.PeerURL, digest)
		if u == "" {
			continue
		}
		src := api.BlobSource{Agent: id, URL: u, Partial: true}
		enrichBlobSource(&src, askingPeerURL, m)
		out = append(out, src)
	}
	sortBlobSources(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// imagesRingNeighbors returns up to max deterministic overlay-ring neighbors
// among peer-capable machines lacking digest so fleet rollouts form an immediate
// P2P mesh at T=0 without flapping SyncResponse.Revision.
func imagesRingNeighbors(lacking []api.BlobSource, asking, askingPeerURL string, max int) []api.BlobSource {
	if max <= 0 || len(lacking) == 0 {
		return nil
	}
	// Find asking's deterministic position in the sorted lacking slice.
	idx := slices.IndexFunc(lacking, func(s api.BlobSource) bool { return s.Agent == asking })
	var start int
	if idx >= 0 {
		start = idx
	} else {
		// Deterministic insertion point if asking itself has no PeerURL.
		start = 0
		for start < len(lacking) && lacking[start].Agent < asking {
			start++
		}
		start = (start + len(lacking) - 1) % len(lacking)
	}
	n := len(lacking)
	seen := map[string]bool{asking: true}
	var out []api.BlobSource
	for _, offset := range []int{1, 2, 4, 8} {
		if len(out) >= max {
			break
		}
		cand := lacking[(start+offset)%n]
		if seen[cand.Agent] {
			continue
		}
		seen[cand.Agent] = true
		cand.Partial = true
		cand.SameSubnet = samePeerSubnet(askingPeerURL, cand.URL)
		out = append(out, cand)
	}
	return out
}
