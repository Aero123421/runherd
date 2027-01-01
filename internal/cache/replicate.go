package cache

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

const (
	// replicaPollEvery bounds how often the background executor re-checks
	// headroom, foreground activity, or cooled-down specs.
	replicaPollEvery = 2 * time.Second
	// replicaBackoffMin and replicaBackoffMax bound per-digest exponential retry
	// backoff after failed background pulls.
	replicaBackoffMin = 5 * time.Second
	replicaBackoffMax = 5 * time.Minute
	// replicaLocalCooldown avoids re-checking a digest that is already stored
	// locally while waiting for inventory and the next planner tick to clear it.
	replicaLocalCooldown = 15 * time.Second
)

type backgroundPriorityKey struct{}

func withBackgroundPriority(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundPriorityKey{}, true)
}

func isBackgroundPriority(ctx context.Context) bool {
	v, _ := ctx.Value(backgroundPriorityKey{}).(bool)
	return v
}

func isBackgroundRequest(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get(api.HeaderPeerPriority)), api.PeerPriorityBackground)
}

type replicaStopReason uint8

const (
	replicaStopNone replicaStopReason = iota
	replicaStopRemoved
	replicaStopSources
	replicaStopForeground
)

type replicaActive struct {
	spec   api.ReplicaSpec
	cancel context.CancelFunc
	reason replicaStopReason
}

type replicaBackoff struct {
	attempts int
	next     time.Time
}

func cloneReplicaSpecs(specs []api.ReplicaSpec) []api.ReplicaSpec {
	if len(specs) == 0 {
		return nil
	}
	out := make([]api.ReplicaSpec, 0, len(specs))
	for _, s := range specs {
		if !validReplicaDigest(s.Digest) || s.Size < 0 || len(s.Sources) == 0 {
			continue
		}
		cp := s
		cp.Sources = slices.Clone(s.Sources)
		out = append(out, cp)
	}
	return out
}

func validReplicaDigest(d string) bool {
	hex, ok := strings.CutPrefix(d, "sha256:")
	if !ok || len(hex) != 64 {
		return false
	}
	for i := range len(hex) {
		ch := hex[i]
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

func compareBlobSource(a, b api.BlobSource) int {
	boolInt := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	return cmp.Or(
		cmp.Compare(a.Agent, b.Agent),
		cmp.Compare(a.URL, b.URL),
		cmp.Compare(a.Tier, b.Tier),
		cmp.Compare(a.Mode, b.Mode),
		cmp.Compare(boolInt(a.SameSubnet), boolInt(b.SameSubnet)),
		cmp.Compare(boolInt(a.Partial), boolInt(b.Partial)),
	)
}

// sameReplicaSources reports whether a and b contain the same sources,
// ignoring volatile LoadPct hints and slice ordering.
func sameReplicaSources(a, b []api.BlobSource) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	norm := func(in []api.BlobSource) []api.BlobSource {
		out := slices.Clone(in)
		for i := range out {
			out[i].LoadPct = 0
		}
		slices.SortFunc(out, compareBlobSource)
		return out
	}
	return slices.Equal(norm(a), norm(b))
}

func replicaSpecByDigest(specs []api.ReplicaSpec, digest string) (api.ReplicaSpec, bool) {
	for _, s := range specs {
		if s.Digest == digest {
			return s, true
		}
	}
	return api.ReplicaSpec{}, false
}

// SetReplicas replaces the desired set of background cache replicas for this
// machine. It is safe to call concurrently and never blocks on transfers.
func (c *Cache) SetReplicas(specs []api.ReplicaSpec) {
	next := cloneReplicaSpecs(specs)
	var cancel context.CancelFunc
	c.repMu.Lock()
	c.repDesired = next
	if a := c.repActive; a != nil {
		cur, ok := replicaSpecByDigest(next, a.spec.Digest)
		switch {
		case !ok:
			a.reason = replicaStopRemoved
			cancel = a.cancel
		case !sameReplicaSources(a.spec.Sources, cur.Sources):
			a.reason = replicaStopSources
			cancel = a.cancel
		}
	}
	c.repMu.Unlock()
	if cancel != nil {
		cancel()
	}
	c.wakeReplicas()
}

func (c *Cache) wakeReplicas() {
	select {
	case c.repWake <- struct{}{}:
	default:
	}
}

func (c *Cache) foregroundActive() bool {
	return c.fgTransfers.Load() > 0 || c.fgInbound.Load() > 0
}

func (c *Cache) cancelReplicaIfRunning() {
	var cancel context.CancelFunc
	c.repMu.Lock()
	if a := c.repActive; a != nil {
		if a.reason == replicaStopNone {
			a.reason = replicaStopForeground
		}
		cancel = a.cancel
	}
	c.repMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// hasReplicaHeadroom checks that a background replica of size bytes fits
// without evicting existing entries and leaves at least 20% free capacity on
// the target tier. Because Bring/Fetch fills SSD tiers before HDD tiers, when
// any SSD tier exists it checks SSD headroom so hot SSD entries are never
// evicted to make room for an opportunistic replica.
func (c *Cache) hasReplicaHeadroom(size int64) bool {
	if size < 0 {
		return false
	}
	tiers := c.o.Blobs.Tiers()
	if len(tiers) == 0 {
		return false
	}
	hasSSD := false
	for _, t := range tiers {
		if t.Kind == "ssd" {
			hasSSD = true
			if tierHasReplicaRoom(t, size) {
				return true
			}
		}
	}
	if hasSSD {
		return false
	}
	for _, t := range tiers {
		if tierHasReplicaRoom(t, size) {
			return true
		}
	}
	return false
}

func tierHasReplicaRoom(t api.TierState, size int64) bool {
	if t.Capacity <= 0 || size < 0 {
		return false
	}
	free := t.Capacity - t.Used
	floor := t.Capacity / 5
	return free >= floor && free-size >= floor
}

// runReplicas executes at most one opportunistic background replica pull at a
// time until ctx ends.
func (c *Cache) runReplicas(ctx context.Context) {
	poll := c.replicaPoll
	if poll <= 0 {
		poll = replicaPollEvery
	}
	minBackoff := c.replicaBackoffMin
	if minBackoff <= 0 {
		minBackoff = replicaBackoffMin
	}
	maxBackoff := c.replicaBackoffMax
	if maxBackoff <= 0 {
		maxBackoff = replicaBackoffMax
	}
	localWait := c.replicaLocalWait
	if localWait <= 0 {
		localWait = replicaLocalCooldown
	}

	backoff := map[string]replicaBackoff{}
	localUntil := map[string]time.Time{}

	for ctx.Err() == nil {
		wait := poll
		spec, ok := c.pickReplica(backoff, localUntil, time.Now())
		if !ok {
			if nextWait := nextReplicaWait(backoff, localUntil, time.Now(), poll); nextWait < wait {
				wait = nextWait
			}
			select {
			case <-ctx.Done():
				return
			case <-c.repWake:
			case <-time.After(wait):
			}
			continue
		}

		// Re-check local presence without promoting an HDD copy to SSD.
		if release := c.o.Blobs.Hold(spec.Digest); release != nil {
			release()
			delete(backoff, spec.Digest)
			localUntil[spec.Digest] = time.Now().Add(localWait)
			continue
		}

		pullCtx, cancel := context.WithCancel(withBackgroundPriority(ctx))
		active := &replicaActive{spec: spec, cancel: cancel}
		c.repMu.Lock()
		// Re-verify desired state and foreground idleness before publishing active.
		cur, still := replicaSpecByDigest(c.repDesired, spec.Digest)
		if !still || !sameReplicaSources(cur.Sources, spec.Sources) || c.foregroundActive() {
			c.repMu.Unlock()
			cancel()
			continue
		}
		c.repActive = active
		c.repMu.Unlock()

		err := c.Bring(pullCtx, spec.Digest, spec.Size, spec.Sources)
		cancel()

		c.repMu.Lock()
		reason := active.reason
		if c.repActive == active {
			c.repActive = nil
		}
		c.repMu.Unlock()

		if ctx.Err() != nil {
			return
		}
		now := time.Now()
		switch {
		case err == nil:
			delete(backoff, spec.Digest)
			localUntil[spec.Digest] = now.Add(localWait)
		case reason == replicaStopRemoved:
			delete(backoff, spec.Digest)
		case reason == replicaStopSources:
			// New sources may succeed right away.
			delete(backoff, spec.Digest)
		case reason == replicaStopForeground:
			// Yielded to foreground work; do not penalize retry backoff.
		default:
			b := backoff[spec.Digest]
			b.attempts++
			delay := min(minBackoff<<min(b.attempts-1, 10), maxBackoff)
			b.next = now.Add(delay)
			backoff[spec.Digest] = b
			if c.o.Log != nil {
				c.o.Log.Debug("background cache replication deferred", "digest", spec.Digest, "retry_in", delay, "error", err)
			}
		}
	}
}

func (c *Cache) pickReplica(backoff map[string]replicaBackoff, localUntil map[string]time.Time, now time.Time) (api.ReplicaSpec, bool) {
	if c.peerTLS == nil || c.foregroundActive() {
		return api.ReplicaSpec{}, false
	}
	c.repMu.Lock()
	desired := slices.Clone(c.repDesired)
	c.repMu.Unlock()

	if len(desired) == 0 {
		clear(backoff)
		clear(localUntil)
		return api.ReplicaSpec{}, false
	}
	want := make(map[string]struct{}, len(desired))
	for _, s := range desired {
		want[s.Digest] = struct{}{}
	}
	for d := range backoff {
		if _, ok := want[d]; !ok {
			delete(backoff, d)
		}
	}
	for d := range localUntil {
		if _, ok := want[d]; !ok {
			delete(localUntil, d)
		}
	}

	for _, s := range desired {
		if b, ok := backoff[s.Digest]; ok && now.Before(b.next) {
			continue
		}
		if until, ok := localUntil[s.Digest]; ok && now.Before(until) {
			continue
		}
		if !c.hasReplicaHeadroom(s.Size) {
			continue
		}
		return s, true
	}
	return api.ReplicaSpec{}, false
}

func nextReplicaWait(backoff map[string]replicaBackoff, localUntil map[string]time.Time, now time.Time, maxWait time.Duration) time.Duration {
	wait := maxWait
	for _, b := range backoff {
		if d := b.next.Sub(now); d > 0 && d < wait {
			wait = d
		}
	}
	for _, until := range localUntil {
		if d := until.Sub(now); d > 0 && d < wait {
			wait = d
		}
	}
	return wait
}

// runReplicaLoop runs fn under wg so Cache.Run exits cleanly with no leaked goroutines.
func (c *Cache) runReplicaLoop(ctx context.Context, wg *sync.WaitGroup) {
	wg.Go(func() { c.runReplicas(ctx) })
}
