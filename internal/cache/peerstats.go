package cache

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

const (
	statsEWMAAlpha   = 0.25
	defaultLocalRTT  = 500 * time.Microsecond
	defaultRemoteRTT = 2 * time.Millisecond
	defaultPeerBW    = 100 << 20 // 100 MiB/s cold prior
	minMeasuredBW    = 1 << 20   // 1 MiB/s floor
	maxMeasuredBW    = 100 << 30 // 100 GiB/s ceiling
	minBWSampleBytes = 256 << 10 // ignore tiny reads for BW EWMA
	remoteLoadDecay  = 15 * time.Second
	maxPeerCooldown  = 30 * time.Second
	basePeerCooldown = 2 * time.Second
)

type peerStat struct {
	lastUsed       time.Time
	hasRTT         bool
	ewmaRTT        time.Duration
	hasBW          bool
	ewmaBW         float64 // bytes/sec
	remoteActive   int
	remoteMax      int
	remoteAt       time.Time
	fails          int
	cooldownUntil  time.Time
	badRecipe      string
	badRecipeUntil time.Time
}

// peerStats tracks passive RTT, throughput, X-Runherd-Peer-Load, and error
// cooldowns for at most maxPeerTransports peers.
type peerStats struct {
	mu    sync.Mutex
	peers map[string]*peerStat
}

func (ps *peerStats) entryLocked(agentID string, now time.Time) *peerStat {
	if ps.peers == nil {
		ps.peers = map[string]*peerStat{}
	}
	for id, st := range ps.peers {
		if id != agentID && now.Sub(st.lastUsed) >= peerTransportTTL {
			delete(ps.peers, id)
		}
	}
	st := ps.peers[agentID]
	if st == nil {
		if len(ps.peers) >= maxPeerTransports {
			var oldestID string
			var oldest time.Time
			for id, cand := range ps.peers {
				if oldestID == "" || cand.lastUsed.Before(oldest) {
					oldestID, oldest = id, cand.lastUsed
				}
			}
			if oldestID != "" {
				delete(ps.peers, oldestID)
			}
		}
		st = &peerStat{}
		ps.peers[agentID] = st
	}
	st.lastUsed = now
	return st
}

// parsePeerLoad parses "<active>/<max>" from X-Runherd-Peer-Load.
func parsePeerLoad(h string) (active, max int, ok bool) {
	a, b, found := strings.Cut(strings.TrimSpace(h), "/")
	if !found {
		return 0, 0, false
	}
	ai, err := strconv.Atoi(a)
	if err != nil || ai < 0 {
		return 0, 0, false
	}
	mi, err := strconv.Atoi(b)
	if err != nil || mi <= 0 {
		return 0, 0, false
	}
	return ai, mi, true
}

func (ps *peerStats) recordHeader(agentID string, rtt time.Duration, loadHeader string, now time.Time) {
	if agentID == "" {
		return
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	st := ps.entryLocked(agentID, now)
	if rtt > 0 {
		if !st.hasRTT {
			st.ewmaRTT = rtt
			st.hasRTT = true
		} else {
			st.ewmaRTT = time.Duration((1-statsEWMAAlpha)*float64(st.ewmaRTT) + statsEWMAAlpha*float64(rtt))
		}
	}
	if active, max, ok := parsePeerLoad(loadHeader); ok {
		st.remoteActive = active
		st.remoteMax = max
		st.remoteAt = now
	}
}

func (ps *peerStats) recordThroughput(agentID string, bytes int64, dur time.Duration, now time.Time) {
	if agentID == "" || bytes < minBWSampleBytes || dur <= 0 {
		return
	}
	bw := float64(bytes) / dur.Seconds()
	bw = max(minMeasuredBW, min(bw, maxMeasuredBW))
	ps.mu.Lock()
	defer ps.mu.Unlock()
	st := ps.entryLocked(agentID, now)
	if !st.hasBW {
		st.ewmaBW = bw
		st.hasBW = true
	} else {
		st.ewmaBW = (1-statsEWMAAlpha)*st.ewmaBW + statsEWMAAlpha*bw
	}
}

func (ps *peerStats) recordSuccess(agentID string, now time.Time) {
	if agentID == "" {
		return
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	st := ps.entryLocked(agentID, now)
	st.fails = 0
	st.cooldownUntil = time.Time{}
}

func (ps *peerStats) recordFailure(agentID string, now time.Time) {
	if agentID == "" {
		return
	}
	ps.mu.Lock()
	defer ps.mu.Unlock()
	st := ps.entryLocked(agentID, now)
	st.fails++
	delay := min(basePeerCooldown<<min(st.fails-1, 4), maxPeerCooldown)
	st.cooldownUntil = now.Add(delay)
}

// A verified chunk can still belong to the wrong whole blob. Keep the
// last bad recipe per peer separate from ordinary network backoff, so an
// unrelated successful request does not restore it on the next job retry.
func (ps *peerStats) rejectRecipe(agentID, digest string, now time.Time) {
	if agentID == "" {
		return
	}
	ps.recordFailure(agentID, now)
	ps.mu.Lock()
	defer ps.mu.Unlock()
	st := ps.entryLocked(agentID, now)
	st.badRecipe = digest
	st.badRecipeUntil = now.Add(peerTransportTTL)
}

func (ps *peerStats) rejectedRecipes(digest string, sources []api.BlobSource, exclude map[string]bool) bool {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	added := false
	now := time.Now()
	for _, src := range sources {
		st := ps.peers[src.Agent]
		if st != nil && st.badRecipe == digest && now.Before(st.badRecipeUntil) && !exclude[src.Agent] {
			exclude[src.Agent] = true
			added = true
		}
	}
	return added
}

func (ps *peerStats) inCooldown(agentID string, now time.Time) bool {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	st := ps.peers[agentID]
	return st != nil && now.Before(st.cooldownUntil)
}

func (ps *peerStats) cost(src api.BlobSource, batchBytes int64, localInFlight int, now time.Time) float64 {
	if batchBytes <= 0 {
		batchBytes = 16 << 20
	}
	rtt := defaultRemoteRTT
	if src.SameSubnet {
		rtt = defaultLocalRTT
	}
	bw := float64(defaultPeerBW)
	var remoteRatio float64

	ps.mu.Lock()
	if st := ps.peers[src.Agent]; st != nil {
		if st.hasRTT {
			rtt = st.ewmaRTT
		}
		if st.hasBW {
			bw = st.ewmaBW
		}
		if st.remoteMax > 0 && !st.remoteAt.IsZero() {
			age := now.Sub(st.remoteAt)
			if age >= 0 && age < remoteLoadDecay {
				decay := 1.0 - age.Seconds()/remoteLoadDecay.Seconds()
				remoteRatio = (float64(st.remoteActive) / float64(st.remoteMax)) * decay
			}
		}
	}
	ps.mu.Unlock()

	loadFactor := 1.0 + 2.0*remoteRatio + 0.5*float64(localInFlight) + float64(src.LoadPct)/200.0
	var tierPenalty float64
	if src.Tier == "hdd" {
		tierPenalty = 0.025
	}
	var modePenalty float64
	switch src.Mode {
	case "schedule":
		modePenalty = 0.005
	case "shared":
		modePenalty = 0.040
	}
	return rtt.Seconds() + (float64(batchBytes)/max(bw, minMeasuredBW))*loadFactor + tierPenalty + modePenalty
}

// rank returns a copy of sources ordered by lowest estimated service cost,
// keeping cooled-down peers after healthy peers and full peers ahead of partial
// ones when preferFull is true.
func (ps *peerStats) rank(sources []api.BlobSource, batchBytes int64, localInFlight map[string]int, preferFull bool, now time.Time) []api.BlobSource {
	out := slices.Clone(sources)
	type scored struct {
		src      api.BlobSource
		cooldown bool
		cost     float64
	}
	items := make([]scored, len(out))
	for i, s := range out {
		items[i] = scored{
			src:      s,
			cooldown: ps.inCooldown(s.Agent, now),
			cost:     ps.cost(s, batchBytes, localInFlight[s.Agent], now),
		}
	}
	slices.SortStableFunc(items, func(a, b scored) int {
		if a.cooldown != b.cooldown {
			if !a.cooldown {
				return -1
			}
			return 1
		}
		if preferFull && a.src.Partial != b.src.Partial {
			if !a.src.Partial {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.cost, b.cost); c != 0 {
			return c
		}
		return cmp.Compare(a.src.Agent, b.src.Agent)
	})
	for i, it := range items {
		out[i] = it.src
	}
	return out
}
