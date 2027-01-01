package fleet

import (
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/store"
)

const (
	cacheHintTTL       = 2 * time.Hour
	maxCacheHintSets   = 1024
	maxCacheHintAgents = 4
)

type cacheHints struct {
	bySet map[string][]cacheAgentHint
}

type cacheAgentHint struct {
	agentID string
	until   time.Time
}

// NoteCache records an expiring hint that agentID holds a GitHub cache for
// instanceID's scale set (on save or confirmed local lookup). It stores no
// cache keys or contents.
func (f *Fleet) NoteCache(instanceID, agentID string) {
	if instanceID == "" || agentID == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	i, ok := f.live[instanceID]
	if !ok || i.AgentID != agentID || i.Purpose != api.PurposeGitHub || i.ScaleSetID == "" || f.agents[agentID] == nil {
		return
	}
	f.cacheHints.record(f.now(), i.ScaleSetID, agentID)
}

func (f *Fleet) preferFor(now time.Time, i, requested *store.Instance, prefer []string) []string {
	if i == requested && len(prefer) > 0 {
		return prefer
	}
	if i.Purpose != api.PurposeGitHub || i.ScaleSetID == "" {
		return nil
	}
	return f.cacheHints.lookup(now, i.ScaleSetID)
}

func (h *cacheHints) record(now time.Time, scaleSetID, agentID string) {
	if scaleSetID == "" || agentID == "" {
		return
	}
	if h.bySet == nil {
		h.bySet = map[string][]cacheAgentHint{}
	}
	entries, exists := h.bySet[scaleSetID]
	if !exists && len(h.bySet) >= maxCacheHintSets {
		h.evict(now)
	}
	next := make([]cacheAgentHint, 1, min(len(entries)+1, maxCacheHintAgents))
	next[0] = cacheAgentHint{agentID: agentID, until: now.Add(cacheHintTTL)}
	for _, e := range entries {
		if len(next) == maxCacheHintAgents {
			break
		}
		if e.agentID != agentID && now.Before(e.until) {
			next = append(next, e)
		}
	}
	h.bySet[scaleSetID] = next
}

func (h *cacheHints) prune(now time.Time, scaleSetID string) []cacheAgentHint {
	entries := h.bySet[scaleSetID]
	kept := entries[:0]
	for _, e := range entries {
		if now.Before(e.until) {
			kept = append(kept, e)
		}
	}
	if len(kept) == 0 {
		delete(h.bySet, scaleSetID)
		return nil
	}
	clear(entries[len(kept):])
	h.bySet[scaleSetID] = kept
	return kept
}

func (h *cacheHints) evict(now time.Time) {
	var oldestSet string
	var oldestTime time.Time
	for set := range h.bySet {
		kept := h.prune(now, set)
		if len(kept) == 0 {
			continue
		}
		// Entries are newest-first, so kept[0] expires last for this set.
		if oldestSet == "" || kept[0].until.Before(oldestTime) || (kept[0].until.Equal(oldestTime) && set < oldestSet) {
			oldestSet, oldestTime = set, kept[0].until
		}
	}
	if len(h.bySet) >= maxCacheHintSets && oldestSet != "" {
		delete(h.bySet, oldestSet)
	}
}

func (h *cacheHints) lookup(now time.Time, scaleSetID string) []string {
	if len(h.bySet) == 0 || scaleSetID == "" {
		return nil
	}
	if _, ok := h.bySet[scaleSetID]; !ok {
		return nil
	}
	kept := h.prune(now, scaleSetID)
	if len(kept) == 0 {
		return nil
	}
	out := make([]string, len(kept))
	for i, e := range kept {
		out[i] = e.agentID
	}
	return out
}

// CacheHintPeers returns the agents that share an active scale-set cache hint
// with any of the given holder agent IDs. It does not mutate hint state.
func (f *Fleet) CacheHintPeers(holders []string) map[string]bool {
	if len(holders) == 0 {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.cacheHints.bySet) == 0 {
		return nil
	}
	now := f.now()
	want := make(map[string]bool, len(holders))
	for _, id := range holders {
		if id != "" {
			want[id] = true
		}
	}
	if len(want) == 0 {
		return nil
	}
	var peers map[string]bool
	for _, entries := range f.cacheHints.bySet {
		matched := false
		for _, e := range entries {
			if now.Before(e.until) && want[e.agentID] {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		for _, e := range entries {
			if now.Before(e.until) && !want[e.agentID] {
				if peers == nil {
					peers = map[string]bool{}
				}
				peers[e.agentID] = true
			}
		}
	}
	return peers
}
