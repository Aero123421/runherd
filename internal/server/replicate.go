package server

import (
	"cmp"
	"context"
	"errors"
	"hash/fnv"
	"net/netip"
	"net/url"
	"reflect"
	"slices"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
)

const (
	// replicaPlanEvery is how often the leader reconciles opportunistic
	// shared-to-dedicated background cache replicas.
	replicaPlanEvery = 15 * time.Second
	// replicaQueryLimit bounds how many shared-only blobs each planning pass inspects.
	replicaQueryLimit = 32
	// replicaMaxLoadPct skips dedicated machines above this CPU load percentage.
	replicaMaxLoadPct = 25
	// maxReplicasPerAgent bounds concurrent desired replicas assigned to one machine.
	maxReplicasPerAgent = 2
	// replicaStickyFor keeps a replica assigned to the same eligible target so
	// plans do not flap between ticks.
	replicaStickyFor = 5 * time.Minute
)

type replicaAssignment struct {
	agentID string
	expires time.Time
}

// runReplicas periodically reconciles desired background cache replicas until ctx ends.
func (p *cachePart) runReplicas(ctx context.Context, s *Server, every time.Duration) {
	if every <= 0 {
		every = replicaPlanEvery
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			p.planReplicas(ctx, s, time.Now())
		}
	}
}

// replicasFor returns the desired background replicas for agentID without taking locks.
func (p *cachePart) replicasFor(agentID string) []api.ReplicaSpec {
	if v := p.replicas.Load(); v != nil {
		return (*v)[agentID]
	}
	return nil
}

func (p *cachePart) setReplicasView(s *Server, next map[string][]api.ReplicaSpec, sticky map[string]replicaAssignment) {
	p.mu.Lock()
	p.sticky = sticky
	p.mu.Unlock()
	if len(next) == 0 {
		next = nil
	}
	old := p.replicas.Load()
	var oldMap map[string][]api.ReplicaSpec
	if old != nil {
		oldMap = *old
	}
	if reflect.DeepEqual(oldMap, next) {
		return
	}
	if next == nil {
		p.replicas.Store(nil)
	} else {
		p.replicas.Store(&next)
	}
	if s.fleet != nil {
		s.fleet.Refresh()
	}
}

// planReplicas computes up to maxReplicasPerAgent opportunistic background
// replicas per idle dedicated machine for cache blobs held only on shared
// workstations. It exits in O(1) without querying SQL when cache is disabled,
// no online peer-capable shared machine exists, or no idle dedicated target exists.
func (p *cachePart) planReplicas(ctx context.Context, s *Server, now time.Time) {
	if ctx.Err() != nil {
		return
	}
	if s.cfg.Cache.Disabled {
		p.setReplicasView(s, nil, nil)
		return
	}
	machines := s.fleet.Machines()
	var onlineSharedIDs []string
	var enrolledDedicatedIDs []string
	var idleDedicated []api.Machine
	onlineSharedSet := map[string]bool{}
	for _, m := range machines {
		if m.State.Mode == "dedicated" {
			enrolledDedicatedIDs = append(enrolledDedicatedIDs, m.ID)
			if m.Online && !m.Drained && m.State.Accepting && !machineBuilding(m) &&
				machineLoadPct(m) <= replicaMaxLoadPct && machineTierCap(m) > 0 {
				idleDedicated = append(idleDedicated, m)
			}
			continue
		}
		if m.State.Mode == "shared" && m.Online && imagesHasPeerURL(m.Facts.PeerURL) {
			onlineSharedIDs = append(onlineSharedIDs, m.ID)
			onlineSharedSet[m.ID] = true
		}
	}
	if len(onlineSharedIDs) == 0 || len(idleDedicated) == 0 {
		p.setReplicasView(s, nil, nil)
		return
	}

	candidates, err := s.db.SharedOnlyBlobs(ctx, onlineSharedIDs, enrolledDedicatedIDs, replicaQueryLimit)
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, store.ErrNotLeader) {
			s.log.Warn("could not query shared-only cache blobs for replication", "error", err)
		}
		return
	}
	if len(candidates) == 0 {
		p.setReplicasView(s, nil, nil)
		return
	}

	p.mu.Lock()
	prevSticky := p.sticky
	p.mu.Unlock()

	idleByID := make(map[string]api.Machine, len(idleDedicated))
	for _, m := range idleDedicated {
		idleByID[m.ID] = m
	}

	assigned := map[string]int{}
	assignedBytes := map[string]int64{}
	next := map[string][]api.ReplicaSpec{}
	nextSticky := map[string]replicaAssignment{}

	for _, cand := range candidates {
		if ctx.Err() != nil {
			return
		}
		if cand.Size < 0 {
			continue
		}
		holders, err := s.db.BlobHolders(ctx, cand.Digest)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, store.ErrNotLeader) {
				s.log.Warn("could not look up blob holders for replication", "digest", cand.Digest, "error", err)
			}
			return
		}
		sources, _, err := cacheReachable(machines, holders, "", cand.Digest)
		if errors.Is(err, store.ErrNotFound) || len(sources) == 0 {
			continue
		}
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, store.ErrNotLeader) {
				s.log.Warn("could not resolve replica sources", "digest", cand.Digest, "error", err)
			}
			return
		}
		var sharedHolders []string
		for _, src := range sources {
			if onlineSharedSet[src.Agent] {
				sharedHolders = append(sharedHolders, src.Agent)
			}
		}
		if len(sharedHolders) == 0 {
			continue
		}
		sortReplicaSources(sources, onlineSharedSet)

		var targetID string
		var targetExpires time.Time
		if prev, ok := prevSticky[cand.Digest]; ok && prev.expires.After(now) {
			if m, eligible := idleByID[prev.agentID]; eligible &&
				assigned[m.ID] < maxReplicasPerAgent &&
				hasReplicaTargetHeadroom(m, cand.Size, assignedBytes[m.ID]) {
				targetID, targetExpires = m.ID, prev.expires
			}
		}
		if targetID == "" {
			hintPeers := s.fleet.CacheHintPeers(sharedHolders)
			targetID = pickReplicaTarget(idleDedicated, cand.Digest, cand.Size, sources, hintPeers, assigned, assignedBytes)
			if targetID == "" {
				continue
			}
			targetExpires = now.Add(replicaStickyFor)
		}

		next[targetID] = append(next[targetID], api.ReplicaSpec{
			Digest:  cand.Digest,
			Size:    cand.Size,
			Sources: sources,
		})
		assigned[targetID]++
		assignedBytes[targetID] += cand.Size
		nextSticky[cand.Digest] = replicaAssignment{agentID: targetID, expires: targetExpires}
	}

	if err := s.db.CheckLead(ctx); err != nil {
		return
	}
	p.setReplicasView(s, next, nextSticky)
}

func sortReplicaSources(sources []api.BlobSource, onlineShared map[string]bool) {
	slices.SortFunc(sources, func(a, b api.BlobSource) int {
		aTier := 1
		if a.Tier == "ssd" {
			aTier = 0
		}
		bTier := 1
		if b.Tier == "ssd" {
			bTier = 0
		}
		aShared := 1
		if onlineShared[a.Agent] {
			aShared = 0
		}
		bShared := 1
		if onlineShared[b.Agent] {
			bShared = 0
		}
		return cmp.Or(
			cmp.Compare(aTier, bTier),
			cmp.Compare(aShared, bShared),
			cmp.Compare(a.Agent, b.Agent),
		)
	})
}

func pickReplicaTarget(
	idle []api.Machine,
	digest string,
	size int64,
	sources []api.BlobSource,
	hintPeers map[string]bool,
	assigned map[string]int,
	assignedBytes map[string]int64,
) string {
	type ranked struct {
		id       string
		busy     int
		noAff    int
		load     int
		hash     uint64
		hasValue bool
	}
	var best ranked
	for _, m := range idle {
		if assigned[m.ID] >= maxReplicasPerAgent || !hasReplicaTargetHeadroom(m, size, assignedBytes[m.ID]) {
			continue
		}
		busy := 0
		if m.Instances > 0 {
			busy = 1
		}
		noAff := 1
		if hintPeers[m.ID] || anySameSubnet(m.Facts.PeerURL, sources) {
			noAff = 0
		}
		cand := ranked{
			id:       m.ID,
			busy:     busy,
			noAff:    noAff,
			load:     machineLoadPct(m),
			hash:     replicaRankHash(digest, m.ID),
			hasValue: true,
		}
		if !best.hasValue || cmp.Or(
			cmp.Compare(cand.busy, best.busy),
			cmp.Compare(cand.noAff, best.noAff),
			cmp.Compare(cand.load, best.load),
			cmp.Compare(cand.hash, best.hash),
			cmp.Compare(cand.id, best.id),
		) < 0 {
			best = cand
		}
	}
	return best.id
}

func machineBuilding(m api.Machine) bool {
	return m.State.Building.CPU > 0 || m.State.Building.MemoryMiB > 0 || m.State.Building.DiskGiB > 0
}

func machineLoadPct(m api.Machine) int {
	pct := 0
	if m.State.Room.CPU > 0 {
		pct = int(min(100, (m.Used.CPU*100)/m.State.Room.CPU))
	}
	if machineBuilding(m) {
		pct = min(100, pct+35)
	}
	return pct
}

func machineTierCap(m api.Machine) int64 {
	var total int64
	for _, t := range m.State.Tiers {
		if t.Capacity > 0 {
			total += t.Capacity
		}
	}
	return total
}

func hasReplicaTargetHeadroom(m api.Machine, size, alreadyAssigned int64) bool {
	if size < 0 || size > (1<<62)-1 {
		return false
	}
	var totalCap, totalFree int64
	for _, t := range m.State.Tiers {
		if t.Capacity <= 0 {
			continue
		}
		totalCap += t.Capacity
		if free := t.Capacity - t.Used; free > 0 {
			totalFree += free
		}
	}
	if totalCap <= 0 {
		return false
	}
	need := max(2*size, totalCap/5)
	return totalFree-alreadyAssigned >= need
}

func replicaRankHash(digest, agentID string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(digest + "\n" + agentID))
	return h.Sum64()
}

func anySameSubnet(targetPeerURL string, sources []api.BlobSource) bool {
	if targetPeerURL == "" {
		return false
	}
	for _, src := range sources {
		if sameSubnet(targetPeerURL, src.URL) {
			return true
		}
	}
	return false
}

func sameSubnet(urlA, urlB string) bool {
	ipA, okA := peerHostIP(urlA)
	ipB, okB := peerHostIP(urlB)
	if !okA || !okB || ipA.Is4() != ipB.Is4() {
		return false
	}
	if ipA.Is4() {
		return netip.PrefixFrom(ipA, 24).Contains(ipB)
	}
	return netip.PrefixFrom(ipA, 64).Contains(ipB)
}

func peerHostIP(raw string) (netip.Addr, bool) {
	if raw == "" {
		return netip.Addr{}, false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(u.Hostname())
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}
