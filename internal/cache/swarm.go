package cache

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
)

const (
	// maxTransferWorkers bounds concurrent peer streams per blob transfer.
	maxTransferWorkers = 4
	// maxWorkersPerPeer bounds concurrent streams hitting one peer per transfer
	// whenever at least two peers hold needed data.
	maxWorkersPerPeer = 2
	// maxOutboundPeerStreams bounds total outbound peer streams per agent.
	maxOutboundPeerStreams = 16
	// streamWindowChunks bounds the sliding window for streaming Fetch.
	streamWindowChunks = 32
	// parallelMinSize is the threshold above which we attempt delta chunk
	// assembly and bounded parallel HTTP Range striping.
	parallelMinSize = blob.MinChunkedBlob // 1 MiB
	// rangeBlockSmall / rangeBlockLarge choose Range stripe granularity.
	rangeBlockSmall = 1 << 20 // 1 MiB for blobs < 16 MiB
	rangeBlockLarge = 4 << 20 // 4 MiB for blobs >= 16 MiB
	// hedgeAfterMin is the minimum elapsed time before hedging a straggler chunk.
	hedgeAfterMin = 1500 * time.Millisecond
	// haveRefreshInterval throttles GET .../have polling on partial peers.
	haveRefreshInterval = 500 * time.Millisecond
	// chunkWireBufSize bounds pooled buffers for chunk streaming.
	chunkWireBufSize = 256 << 10
)

var (
	errNoRecipe      = errors.New("no peer has a chunk recipe")
	errNoRange       = errors.New("peer does not support HTTP Range")
	chunkWireBuffers = sync.Pool{New: func() any { b := make([]byte, chunkWireBufSize); return &b }}
)

func (c *Cache) acquireOutbound(ctx context.Context) (func(), error) {
	if c.outbound == nil {
		return func() {}, nil
	}
	select {
	case c.outbound <- struct{}{}:
		c.fgTransfers.Add(1)
		c.cancelReplicaIfRunning()
		return func() {
			<-c.outbound
			if c.fgTransfers.Add(-1) == 0 {
				c.wakeReplicas()
			}
		}, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// peerOrigin validates rawURL as HTTPS without credentials/fragments and
// returns "https://host[:port]".
func peerOrigin(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Opaque != "" {
		return "", errors.New("peer URL must use https")
	}
	return u.Scheme + "://" + u.Host, nil
}

// peerDo executes req against src using the pinned per-agent transport pool,
// records RTT and X-Runherd-Peer-Load hints, and performs at most one pool
// reset + retry if a reused keep-alive connection receives 403.
func (c *Cache) peerDo(ctx context.Context, src api.BlobSource, method, targetURL string, body []byte, headers http.Header) (*http.Response, time.Time, error) {
	u, err := url.Parse(targetURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, time.Time{}, errors.New("peer URL must use https")
	}
	base, err := c.peerFor(src.Agent)
	if err != nil {
		return nil, time.Time{}, err
	}
	var pt *peerTransport
	var used *http.Transport
	client := base
	if p, ok := base.Transport.(*peerTransport); ok {
		pt = p
		used = p.current()
		client = &http.Client{
			Transport:     used,
			CheckRedirect: base.CheckRedirect,
		}
	}
	doOnce := func(cl *http.Client) (*http.Response, bool, time.Time, error) {
		var reused bool
		var start time.Time
		var gotFirst time.Duration
		start = time.Now()
		tctx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
			GotFirstResponseByte: func() {
				gotFirst = time.Since(start)
			},
		})
		var rdr io.Reader
		if body != nil {
			rdr = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(tctx, method, targetURL, rdr)
		if err != nil {
			return nil, false, start, err
		}
		for k, vs := range headers {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		if body != nil {
			req.ContentLength = int64(len(body))
		}
		resp, err := cl.Do(req)
		if err != nil {
			return nil, reused, start, err
		}
		if gotFirst == 0 {
			gotFirst = time.Since(start)
		}
		c.stats.recordHeader(src.Agent, gotFirst, resp.Header.Get(api.HeaderPeerLoad), time.Now())
		return resp, reused, start, nil
	}
	resp, reused, start, err := doOnce(client)
	if err == nil && reused && resp.StatusCode == http.StatusForbidden && ctx.Err() == nil {
		_ = resp.Body.Close()
		if pt != nil {
			used = pt.reset(used)
			client = &http.Client{
				Transport:     used,
				CheckRedirect: base.CheckRedirect,
			}
		} else {
			client.CloseIdleConnections()
		}
		resp, _, start, err = doOnce(client)
	}
	// Retire a denied connection even when its handshake was fresh. Closing
	// the body alone can put a short denial response back into the pool.
	if err == nil && resp.StatusCode == http.StatusForbidden {
		if pt != nil {
			pt.reset(used)
		} else {
			client.CloseIdleConnections()
		}
	}
	return resp, start, err
}

func sourceKey(src api.BlobSource) string {
	return src.Agent + "\n" + src.URL
}

func (c *Cache) openWithBlacklist(ctx context.Context, digest string, size int64, sources []api.BlobSource, streaming bool, recipeBad map[string]bool) (f *blob.File, from string, err error) {
	if err := context.Cause(ctx); err != nil {
		return nil, "", err
	}
	background := isBackgroundPriority(ctx)
	if background {
		f, err = c.o.Blobs.OpenDirect(digest)
	} else {
		f, err = c.o.Blobs.OpenContext(ctx, digest)
	}
	if err == nil {
		switch f.Kind() {
		case "ssd":
			from = "this machine's SSD"
		case "hdd":
			from = "this machine's hard disk"
		default:
			from = "another machine"
		}
		return f, from, nil
	}
	if err := context.Cause(ctx); err != nil {
		return nil, "", err
	}
	if c.peerTLS == nil || len(sources) == 0 {
		return nil, "", errors.New("no other machine has it")
	}

	// Small blobs bypass recipe/range overhead and use the
	// existing sequential path (exact retry/error semantics, zero extra RTT).
	// A background copy uses one low-priority stream even for a large
	// object. Blob transfers run on a separate context from the caller.
	if size < parallelMinSize || background {
		sources = slices.DeleteFunc(slices.Clone(sources), func(s api.BlobSource) bool { return s.Partial })
		if len(sources) == 0 {
			return nil, "", errors.New("no full source has it")
		}
		fctx, cancel := context.WithTimeout(ctx, startTimeout)
		defer cancel()
		fetchFn := c.o.Blobs.Fetch
		if background {
			fetchFn = c.o.Blobs.FetchReplica
		}
		f, err = fetchFn(fctx, digest, size, func(ctx context.Context) (io.ReadCloser, error) {
			if background {
				ctx = withBackgroundPriority(ctx)
			}
			return c.fetch(ctx, size, sources)
		})
		return f, "another machine", err
	}

	// Prefer full sources for range fallback; partial sources only participate
	// in chunk swarm assembly.
	hasFull := slices.ContainsFunc(sources, func(s api.BlobSource) bool { return !s.Partial })
	if !hasFull {
		return nil, "", errors.New("no full source has it")
	}

	if recipeBad == nil {
		recipeBad = map[string]bool{}
	}
	c.stats.rejectedRecipes(digest, sources, recipeBad)
	var lastErr error
	// Step 1: Try delta chunk assembly using a peer recipe and local donor reuse.
	for range 2 {
		other := slices.ContainsFunc(sources, func(s api.BlobSource) bool {
			return !s.Partial && !recipeBad[s.Agent]
		})
		if !other {
			break
		}
		f, asmErr := c.tryAssemble(ctx, digest, size, sources, streaming, recipeBad)
		if asmErr == nil {
			return f, "another machine", nil
		}
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		if errors.Is(asmErr, errNoRecipe) {
			break
		}
		if errors.Is(asmErr, blob.ErrBadRecipe) && c.stats.rejectedRecipes(digest, sources, recipeBad) {
			lastErr = asmErr
			continue
		}
		return nil, "", asmErr
	}

	// Step 2: Bounded parallel HTTP Range striping across full seeds.
	filtered := make([]api.BlobSource, 0, len(sources))
	for _, s := range sources {
		if !s.Partial && !recipeBad[s.Agent] {
			filtered = append(filtered, s)
		}
	}
	if len(filtered) == 0 {
		if lastErr != nil {
			return nil, "", lastErr
		}
		return nil, "", blob.ErrBadRecipe
	}
	err = errNoRange
	if size > rangeBlockSmall {
		f, err = c.fetchParallel(ctx, digest, size, filtered)
	}
	if errors.Is(err, errNoRange) {
		fctx, cancel := context.WithTimeout(ctx, startTimeout)
		defer cancel()
		f, err = c.o.Blobs.Fetch(fctx, digest, size, func(ctx context.Context) (io.ReadCloser, error) {
			return c.fetch(ctx, size, filtered)
		})
	}
	return f, "another machine", err
}

func (c *Cache) tryAssemble(ctx context.Context, digest string, size int64, sources []api.BlobSource, streaming bool, recipeBad map[string]bool) (*blob.File, error) {
	// Store invokes these callbacks sequentially on the transfer goroutine.
	var recipeFrom string
	var skip map[string]bool
	return c.o.Blobs.Assemble(ctx, blob.AssembleOptions{
		Digest: digest,
		Size:   size,
		FetchRecipe: func(rctx context.Context) ([]byte, error) {
			var raw []byte
			var err error
			raw, recipeFrom, skip, err = c.fetchRecipe(rctx, digest, size, sources, recipeBad)
			return raw, err
		},
		OnBadRecipe: func() {
			c.stats.rejectRecipe(recipeFrom, digest, time.Now())
		},
		FetchChunks: func(fctx context.Context, missing []blob.ChunkRange, put func(idx int, r io.Reader) error) error {
			for _, src := range sources {
				if recipeBad[src.Agent] {
					skip[sourceKey(src)] = true
				}
			}
			return c.fetchChunksSwarm(fctx, digest, size, sources, missing, streaming, skip, put)
		},
	})
}

func (c *Cache) fetchRecipe(ctx context.Context, digest string, size int64, sources []api.BlobSource, recipeBad map[string]bool) ([]byte, string, map[string]bool, error) {
	ranked := c.stats.rank(sources, 16<<20, nil, true, time.Now())
	var sawNoRecipe bool
	var hardErrs []error
	skip := map[string]bool{}
	for _, src := range ranked {
		if src.Partial || recipeBad[src.Agent] {
			continue
		}
		sk := sourceKey(src)
		origin, err := peerOrigin(src.URL)
		if err != nil {
			skip[sk] = true
			hardErrs = append(hardErrs, fmt.Errorf("%s: %w", src.Agent, err))
			continue
		}
		recipeURL := origin + api.PeerBlobPath + digest + api.PeerRecipeSuffix
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		resp, _, err := c.peerDo(rctx, src, http.MethodGet, recipeURL, nil, nil)
		if err != nil {
			cancel()
			if ctx.Err() != nil {
				return nil, "", skip, ctx.Err()
			}
			if errors.Is(err, context.DeadlineExceeded) {
				// A pre-upgrade blob may still be building its index.
				sawNoRecipe = true
			}
			skip[sk] = true
			c.stats.recordFailure(src.Agent, time.Now())
			hardErrs = append(hardErrs, fmt.Errorf("%s: %w", src.Agent, err))
			continue
		}
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, smallDrain))
			_ = resp.Body.Close()
			cancel()
			sawNoRecipe = true
			continue
		}
		if resp.StatusCode == http.StatusServiceUnavailable {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, smallDrain))
			_ = resp.Body.Close()
			cancel()
			c.stats.recordFailure(src.Agent, time.Now())
			sawNoRecipe = true // let the bounded whole-blob path retry a busy peer
			continue
		}
		if resp.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, smallDrain))
			_ = resp.Body.Close()
			cancel()
			skip[sk] = true
			c.stats.recordFailure(src.Agent, time.Now())
			hardErrs = append(hardErrs, fmt.Errorf("%s: recipe answered %s", src.Agent, resp.Status))
			continue
		}
		if ct := resp.Header.Get("Content-Type"); ct != api.PeerRecipeContentType {
			// Legacy or non-recipe peer answered without the RHM1 MIME type;
			// close immediately without draining and skip this URL for chunking.
			_ = resp.Body.Close()
			cancel()
			skip[sk] = true
			sawNoRecipe = true
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, api.MaxRecipeSize+1))
		_ = resp.Body.Close()
		cancel()
		if err != nil || len(raw) > api.MaxRecipeSize {
			if errors.Is(err, context.DeadlineExceeded) {
				sawNoRecipe = true
			}
			skip[sk] = true
			c.stats.recordFailure(src.Agent, time.Now())
			hardErrs = append(hardErrs, fmt.Errorf("%s: invalid recipe body", src.Agent))
			continue
		}
		if _, _, err := blob.DecodeRecipe(raw, size); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				// A pre-upgrade blob may still be building its index.
				sawNoRecipe = true
			}
			skip[sk] = true
			c.stats.recordFailure(src.Agent, time.Now())
			hardErrs = append(hardErrs, fmt.Errorf("%s: %w", src.Agent, err))
			continue
		}
		c.stats.recordSuccess(src.Agent, time.Now())
		return raw, src.Agent, skip, nil
	}
	if sawNoRecipe {
		return nil, "", skip, errNoRecipe
	}
	if len(hardErrs) == 0 {
		return nil, "", skip, errNoRecipe
	}
	return nil, "", skip, errors.Join(hardErrs...)
}

type inflightChunk struct {
	agent   string
	started time.Time
	cancel  context.CancelFunc
	hedged  bool
}

type chunkCoord struct {
	mu           sync.Mutex
	cond         *sync.Cond
	digest       string
	blobSize     int64
	streaming    bool
	sources      []api.BlobSource
	srcByID      map[string]api.BlobSource
	numFull      int
	byIndex      map[int]blob.ChunkRange
	totalChunks  int
	order        []int
	done         map[int]bool
	inFlight     map[int]*inflightChunk
	firstPos     int // cursor into order for streaming window
	peerBusy     map[string]int
	peerHave     map[string][]byte // MSB-first bitfield for partial peers
	peerNoChunks map[string]bool   // v0.1.x peers returning 404/405 on POST /chunks
	lastHave     map[string]time.Time
	peerDead     map[string]bool // permanent errors (403, invalid cert, 404 whole blob)
	chunkBadPeer map[int]map[string]time.Time
	chunkFails   map[int]int
	deadline     time.Time
	durations    []time.Duration
	remaining    int
	lastErr      error
	err          error
	doneCh       chan struct{}
}

func (co *chunkCoord) hasChunk(src api.BlobSource, idx int) bool {
	sk := sourceKey(src)
	if co.peerDead[sk] || co.chunkFails[idx] >= maxTries {
		return false
	}
	if badAt, bad := co.chunkBadPeer[idx][sk]; bad && time.Now().Before(badAt) {
		return false
	}
	if !src.Partial {
		return true
	}
	bits := co.peerHave[sk]
	byteIdx := idx / 8
	if byteIdx >= len(bits) {
		return false
	}
	return bits[byteIdx]&(1<<uint(7-(idx%8))) != 0
}

func (co *chunkCoord) advanceFirst() {
	for co.firstPos < len(co.order) && co.done[co.order[co.firstPos]] {
		co.firstPos++
	}
}

func (co *chunkCoord) medianDuration() time.Duration {
	if len(co.durations) == 0 {
		return 0
	}
	cp := slices.Clone(co.durations)
	slices.Sort(cp)
	return cp[len(cp)/2]
}

func (co *chunkCoord) recordDuration(d time.Duration) {
	if len(co.durations) >= 16 {
		co.durations = co.durations[1:]
	}
	co.durations = append(co.durations, d)
}

func (co *chunkCoord) pickLocked(c *Cache, now time.Time) (api.BlobSource, []blob.ChunkRange, bool, bool) {
	if co.err != nil || co.remaining == 0 {
		return api.BlobSource{}, nil, false, false
	}
	co.advanceFirst()

	// Build eligible candidate chunks.
	var cands []int
	if co.streaming {
		end := min(len(co.order), co.firstPos+streamWindowChunks)
		// Until the first verified bytes reach the reader, reserve the
		// receive window for the head. Concurrent later chunks can otherwise
		// exhaust a slow link before the reader sees any data.
		if co.firstPos == 0 {
			end = 1
		}
		for pos := co.firstPos; pos < end; pos++ {
			idx := co.order[pos]
			if co.done[idx] || co.inFlight[idx] != nil {
				continue
			}
			cands = append(cands, idx)
		}
	} else {
		for pos := co.firstPos; pos < len(co.order); pos++ {
			idx := co.order[pos]
			if !co.done[idx] && co.inFlight[idx] == nil {
				cands = append(cands, idx)
			}
		}
	}
	if len(cands) == 0 {
		return api.BlobSource{}, nil, co.streaming && len(co.inFlight) > 0, false
	}

	for _, idx := range cands {
		if co.chunkFails[idx] >= maxTries || co.chunkFails[idx] > 0 && !now.Before(co.deadline) {
			co.err = fmt.Errorf("chunk %d of %s: gave up after %d attempts: %w", idx, co.digest, co.chunkFails[idx], co.lastErr)
			return api.BlobSource{}, nil, false, false
		}
	}
	// Count peers holding at least one candidate chunk (for per-peer cap).
	var eligiblePeers []api.BlobSource
	for _, s := range co.sources {
		if co.peerDead[sourceKey(s)] {
			continue
		}
		for _, idx := range cands {
			if co.hasChunk(s, idx) {
				eligiblePeers = append(eligiblePeers, s)
				break
			}
		}
	}
	if len(eligiblePeers) == 0 {
		// Check if any candidate still has a cooled-down full peer we can wait for.
		if now.Before(co.deadline) {
			for _, idx := range cands {
				if co.chunkFails[idx] >= maxTries {
					continue
				}
				for _, s := range co.sources {
					sk := sourceKey(s)
					if !co.peerDead[sk] && !s.Partial {
						if badAt, bad := co.chunkBadPeer[idx][sk]; bad && now.Before(badAt) {
							return api.BlobSource{}, nil, true, false
						}
					}
				}
			}
		}
		// No peer can deliver one of the remaining chunks.
		co.err = fmt.Errorf("no peer has chunk %d of %s", cands[0], co.digest)
		return api.BlobSource{}, nil, false, false
	}

	// Enforce maxWorkersPerPeer whenever >= 2 eligible peers exist.
	ranked := c.stats.rank(eligiblePeers, 16<<20, co.peerBusy, false, now)
	var chosen api.BlobSource
	foundPeer := false
	for _, s := range ranked {
		if len(ranked) >= 2 && co.peerBusy[s.Agent] >= maxWorkersPerPeer {
			continue
		}
		chosen = s
		foundPeer = true
		break
	}
	if !foundPeer {
		return api.BlobSource{}, nil, true, false
	}

	// Size batch so parallel workers across multiple seeds stay busy on small
	// blobs while amortizing allowPeer checks on large blobs.
	maxBatch := api.MaxPeerChunkBatch
	if co.streaming {
		maxBatch = min(4, max(1, len(cands)/max(len(ranked), 1)))
	} else {
		maxBatch = min(api.MaxPeerChunkBatch, max(1, len(cands)/max(len(ranked)*2, 1)))
	}
	if co.peerNoChunks[sourceKey(chosen)] {
		maxBatch = 1
	}

	var batch []blob.ChunkRange
	for _, idx := range cands {
		if len(batch) >= maxBatch {
			break
		}
		if co.hasChunk(chosen, idx) {
			batch = append(batch, co.byIndex[idx])
		}
	}
	if len(batch) == 0 {
		return api.BlobSource{}, nil, true, false
	}
	return chosen, batch, false, true
}

func (c *Cache) fetchChunksSwarm(ctx context.Context, digest string, size int64, sources []api.BlobSource, missing []blob.ChunkRange, streaming bool, initialDead map[string]bool, put func(idx int, r io.Reader) error) error {
	if len(missing) == 0 {
		return nil
	}
	tctx, cancelAll := context.WithCancel(ctx)
	defer cancelAll()

	byIndex := make(map[int]blob.ChunkRange, len(missing))
	order := make([]int, len(missing))
	maxIdx := 0
	for i, m := range missing {
		byIndex[m.Index] = m
		order[i] = m.Index
		if m.Index > maxIdx {
			maxIdx = m.Index
		}
	}
	if !streaming {
		// Deterministic per-agent x digest permutation so concurrent leechers
		// pull disjoint chunks from the seed at T=0.
		h1, h2 := fnv.New64a(), fnv.New64a()
		h1.Write([]byte(digest))
		for _, s := range sources {
			h2.Write([]byte(s.Agent))
		}
		// Mix local address/pointer randomness slightly with time so multiple
		// test machines on the same host with identical sources differ too.
		rng := rand.New(rand.NewPCG(h1.Sum64(), h2.Sum64()^uint64(time.Now().UnixNano())))
		rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
	}

	srcByID := make(map[string]api.BlobSource, len(sources))
	numFull := 0
	for _, s := range sources {
		srcByID[s.Agent] = s
		if !s.Partial {
			numFull++
		}
	}
	dead := make(map[string]bool, len(initialDead))
	for k, v := range initialDead {
		dead[k] = v
	}
	co := &chunkCoord{
		digest:       digest,
		blobSize:     size,
		streaming:    streaming,
		sources:      slices.Clone(sources),
		srcByID:      srcByID,
		numFull:      numFull,
		byIndex:      byIndex,
		totalChunks:  maxIdx + 1,
		order:        order,
		done:         make(map[int]bool, len(missing)),
		inFlight:     make(map[int]*inflightChunk, maxTransferWorkers),
		peerBusy:     make(map[string]int, len(sources)),
		peerHave:     make(map[string][]byte, len(sources)),
		peerNoChunks: make(map[string]bool),
		lastHave:     make(map[string]time.Time),
		peerDead:     dead,
		chunkBadPeer: make(map[int]map[string]time.Time),
		chunkFails:   make(map[int]int),
		deadline:     time.Now().Add(startTimeout),
		remaining:    len(missing),
		doneCh:       make(chan struct{}),
	}
	co.cond = sync.NewCond(&co.mu)

	// Wake waiting workers on context cancellation.
	stopWake := context.AfterFunc(tctx, func() {
		co.mu.Lock()
		co.cond.Broadcast()
		co.mu.Unlock()
	})
	defer stopWake()

	workers := min(maxTransferWorkers, len(missing))
	var wg sync.WaitGroup

	// Initial non-blocking /have refresh for any partial peers.
	for _, s := range sources {
		if s.Partial {
			wg.Go(func() {
				c.refreshHave(tctx, co, s)
			})
		}
	}

	// Straggler hedger goroutine: when <= 2 chunks remain in flight and one
	// stalls past max(3*median, hedgeAfterMin), launch 1 hedged request to an
	// idle alternate peer.
	// Only the hedger adds speculative requests. Stop it before waiting
	// for these requests, independently of the ordinary worker group.
	var hedges sync.WaitGroup
	hedgeDone := make(chan struct{})
	go func() {
		defer close(hedgeDone)
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-tctx.Done():
				return
			case <-co.doneCh:
				return
			case <-tick.C:
				co.mu.Lock()
				if co.err != nil || co.remaining == 0 || len(co.inFlight) == 0 || len(co.inFlight) > 2 {
					co.mu.Unlock()
					continue
				}
				med := co.medianDuration()
				threshold := max(3*med, hedgeAfterMin)
				now := time.Now()
				var targetIdx int
				var targetPeer api.BlobSource
				found := false
				for idx, inf := range co.inFlight {
					if inf.hedged || co.done[idx] || now.Sub(inf.started) < threshold {
						continue
					}
					var alts []api.BlobSource
					for _, s := range co.sources {
						sk := sourceKey(s)
						if s.Agent == inf.agent || co.peerDead[sk] || co.peerBusy[s.Agent] > 0 {
							continue
						}
						if co.hasChunk(s, idx) {
							alts = append(alts, s)
						}
					}
					if len(alts) == 0 {
						continue
					}
					ranked := c.stats.rank(alts, 16<<20, co.peerBusy, false, now)
					targetIdx = idx
					targetPeer = ranked[0]
					inf.hedged = true
					found = true
					break
				}
				if found {
					tsk := targetPeer.Agent
					co.peerBusy[tsk]++
					cr := co.byIndex[targetIdx]
					original := co.inFlight[targetIdx]
					co.mu.Unlock()
					hedges.Go(func() {
						defer func() {
							co.mu.Lock()
							co.peerBusy[tsk]--
							co.cond.Broadcast()
							co.mu.Unlock()
						}()
						rel, err := c.acquireOutbound(tctx)
						if err != nil {
							return
						}
						defer rel()
						hctx, hcancel := context.WithCancel(tctx)
						defer hcancel()
						if err := c.fetchChunkBatch(hctx, co, targetPeer, []blob.ChunkRange{cr}, put); err == nil {
							co.mu.Lock()
							if old := co.inFlight[cr.Index]; co.done[cr.Index] && old == original {
								old.cancel()
							}
							co.mu.Unlock()
						}
					})
				} else {
					co.mu.Unlock()
				}
			}
		}
	}()

	for range workers {
		wg.Go(func() {
			for {
				if tctx.Err() != nil {
					return
				}
				co.mu.Lock()
				for {
					if tctx.Err() != nil || co.err != nil || co.remaining == 0 {
						co.mu.Unlock()
						return
					}
					src, batch, wait, ok := co.pickLocked(c, time.Now())
					if ok {
						bctx, bcancel := context.WithCancel(tctx)
						now := time.Now()
						co.peerBusy[src.Agent]++
						for _, cr := range batch {
							co.inFlight[cr.Index] = &inflightChunk{
								agent:   src.Agent,
								started: now,
								cancel:  bcancel,
							}
						}
						co.mu.Unlock()

						rel, err := c.acquireOutbound(bctx)
						if err == nil {
							err = c.fetchChunkBatch(bctx, co, src, batch, put)
							rel()
						}
						bcancel()

						co.mu.Lock()
						if err != nil && !errors.Is(err, context.Canceled) {
							co.lastErr = err
						}
						co.peerBusy[src.Agent]--
						for _, cr := range batch {
							if inf := co.inFlight[cr.Index]; inf != nil && inf.agent == src.Agent {
								delete(co.inFlight, cr.Index)
							}
						}
						co.cond.Broadcast()
						co.mu.Unlock()
						break
					}
					if !wait {
						co.mu.Unlock()
						return
					}
					// Refresh partial peer /have bitfields when waiting for work.
					var toRefresh []api.BlobSource
					now := time.Now()
					for _, s := range co.sources {
						sk := sourceKey(s)
						if s.Partial && !co.peerDead[sk] && now.Sub(co.lastHave[sk]) >= haveRefreshInterval {
							co.lastHave[sk] = now
							toRefresh = append(toRefresh, s)
						}
					}
					if len(toRefresh) > 0 {
						co.mu.Unlock()
						for _, s := range toRefresh {
							c.refreshHave(tctx, co, s)
						}
						co.mu.Lock()
						co.cond.Broadcast()
						co.mu.Unlock()
						break
					}
					// Wait briefly for in-flight workers or cooldown expiry.
					timer := time.AfterFunc(150*time.Millisecond, func() {
						co.mu.Lock()
						co.cond.Broadcast()
						co.mu.Unlock()
					})
					co.cond.Wait()
					timer.Stop()
				}
			}
		})
	}

	wg.Wait()
	close(co.doneCh)
	<-hedgeDone
	cancelAll()
	hedges.Wait()

	co.mu.Lock()
	err := co.err
	rem := co.remaining
	co.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	if rem > 0 {
		return fmt.Errorf("incomplete chunked transfer (%d chunks missing): %w", rem, io.ErrUnexpectedEOF)
	}
	return nil
}

func (c *Cache) refreshHave(ctx context.Context, co *chunkCoord, src api.BlobSource) {
	sk := sourceKey(src)
	origin, err := peerOrigin(src.URL)
	if err != nil {
		co.mu.Lock()
		co.peerDead[sk] = true
		co.mu.Unlock()
		return
	}
	haveURL := origin + api.PeerBlobPath + co.digest + api.PeerHaveSuffix
	hctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	resp, _, err := c.peerDo(hctx, src, http.MethodGet, haveURL, nil, nil)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		if resp.Header.Get(api.HeaderPeerHave) == "all" {
			co.mu.Lock()
			for i := range co.sources {
				if sourceKey(co.sources[i]) == sk {
					co.sources[i].Partial = false
				}
			}
			co.cond.Broadcast()
			co.mu.Unlock()
		}
	case http.StatusOK:
		bits, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
		if err == nil && len(bits) > 0 {
			co.mu.Lock()
			co.peerHave[sk] = bits
			co.cond.Broadcast()
			co.mu.Unlock()
		}
	case http.StatusForbidden:
		co.mu.Lock()
		co.peerDead[sk] = true
		co.mu.Unlock()
	}
}

func (c *Cache) fetchChunkBatch(ctx context.Context, co *chunkCoord, src api.BlobSource, batch []blob.ChunkRange, put func(idx int, r io.Reader) error) error {
	sk := sourceKey(src)
	co.mu.Lock()
	useRange := co.peerNoChunks[sk]
	co.mu.Unlock()
	if useRange {
		return c.fetchChunkViaRange(ctx, co, src, batch[0], put)
	}

	origin, err := peerOrigin(src.URL)
	if err != nil {
		co.mu.Lock()
		co.peerDead[sk] = true
		co.mu.Unlock()
		return err
	}
	reqBody := api.PeerChunksRequest{
		Blob:   co.digest,
		Chunks: make([]string, len(batch)),
	}
	for i, cr := range batch {
		reqBody.Chunks[i] = blob.ChunkDigestString(cr.Digest)
	}
	payload, _ := json.Marshal(reqBody)
	hdrs := http.Header{"Content-Type": []string{"application/json"}}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()

	resp, started, err := c.peerDo(rctx, src, http.MethodPost, origin+api.PeerChunksPath, payload, hdrs)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.stats.recordFailure(src.Agent, time.Now())
		co.penalizeBatch(sk, batch)
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, smallDrain))
		if src.Partial {
			co.mu.Lock()
			co.peerDead[sk] = true
			co.mu.Unlock()
			return errors.New("partial peer lacks chunk endpoint")
		}
		// Mixed-version v0.1.x peer: switch this peer to Range GET for single chunks!
		co.mu.Lock()
		co.peerNoChunks[sk] = true
		co.mu.Unlock()
		return c.fetchChunkViaRange(ctx, co, src, batch[0], put)
	}
	if resp.StatusCode == http.StatusForbidden {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, smallDrain))
		co.mu.Lock()
		co.peerDead[sk] = true
		co.mu.Unlock()
		return fmt.Errorf("%s: answered 403", src.Agent)
	}
	if resp.StatusCode == http.StatusServiceUnavailable {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, smallDrain))
		c.stats.recordFailure(src.Agent, time.Now())
		co.penalizeBatch(sk, batch)
		return errBusy
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, smallDrain))
		c.stats.recordFailure(src.Agent, time.Now())
		co.penalizeBatch(sk, batch)
		return fmt.Errorf("%s: chunks answered %s", src.Agent, resp.Status)
	}
	if ct := resp.Header.Get("Content-Type"); ct != api.PeerChunksContentType {
		// Non-chunk endpoint responded 200 (e.g. a legacy catch-all handler).
		// Drop it for this transfer without reading raw payload bytes.
		co.mu.Lock()
		co.peerDead[sk] = true
		co.mu.Unlock()
		c.stats.recordFailure(src.Agent, time.Now())
		return fmt.Errorf("%s: unexpected chunks content-type %q", src.Agent, ct)
	}

	var frameHdr [1 + 32 + 4]byte
	for i := range batch {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		stalled := time.AfterFunc(stallTimeout, cancel)
		_, err := io.ReadFull(resp.Body, frameHdr[:])
		if !stalled.Stop() {
			err = fmt.Errorf("nothing came for %v", stallTimeout)
		}
		if err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			c.stats.recordFailure(src.Agent, time.Now())
			co.penalizeBatch(sk, batch[i:])
			return err
		}
		status := frameHdr[0]
		var cd [32]byte
		copy(cd[:], frameHdr[1:33])
		sz := binary.BigEndian.Uint32(frameHdr[33:37])
		// Responses follow request order. Equal hashes can occur at
		// different offsets, particularly in sparse VM images.
		cr := batch[i]
		if cd != cr.Digest || (status == api.PeerChunkOK && sz != cr.Size) || (status == api.PeerChunkMissing && sz != 0) {
			c.stats.recordFailure(src.Agent, time.Now())
			co.penalizeBatch(sk, batch[i:])
			return fmt.Errorf("%s: invalid chunk frame", src.Agent)
		}
		if status == api.PeerChunkMissing {
			co.mu.Lock()
			if src.Partial {
				if bits := co.peerHave[sk]; cr.Index/8 < len(bits) {
					bits[cr.Index/8] &^= 1 << uint(7-(cr.Index%8))
				}
			} else {
				if co.chunkBadPeer[cr.Index] == nil {
					co.chunkBadPeer[cr.Index] = map[string]time.Time{}
				}
				co.chunkBadPeer[cr.Index][sk] = time.Now().Add(maxPeerCooldown)
			}
			co.mu.Unlock()
			continue
		}
		if status != api.PeerChunkOK {
			c.stats.recordFailure(src.Agent, time.Now())
			co.penalizeBatch(sk, batch[i:])
			return fmt.Errorf("%s: unknown chunk frame status %d", src.Agent, status)
		}
		chunkStart := time.Now()
		frame := &stallReader{r: io.LimitReader(resp.Body, int64(sz)), cancel: cancel}
		putErr := put(cr.Index, frame)
		if putErr == nil {
			// A competing request may have already written this chunk.
			// Consume the rest of this frame before parsing another header.
			_, putErr = io.Copy(io.Discard, frame)
		}
		if putErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			c.stats.recordFailure(src.Agent, time.Now())
			co.penalizeBatch(sk, batch[i:])
			return putErr
		}
		dur := time.Since(chunkStart)
		c.stats.recordThroughput(src.Agent, int64(sz), dur, time.Now())
		c.stats.recordSuccess(src.Agent, time.Now())
		co.markDone(cr.Index, time.Since(started)/time.Duration(i+1))
	}
	return nil
}

// fetchChunkViaRange fetches a single chunk from a legacy v0.1.x peer using
// HTTP Range against GET /peer/v1/blobs/{digest}.
func (c *Cache) fetchChunkViaRange(ctx context.Context, co *chunkCoord, src api.BlobSource, cr blob.ChunkRange, put func(idx int, r io.Reader) error) error {
	sk := sourceKey(src)
	endByte := cr.Offset + int64(cr.Size) - 1
	hdrs := http.Header{"Range": []string{fmt.Sprintf("bytes=%d-%d", cr.Offset, endByte)}}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()

	resp, started, err := c.peerDo(rctx, src, http.MethodGet, src.URL, nil, hdrs)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.stats.recordFailure(src.Agent, time.Now())
		co.penalizeBatch(sk, []blob.ChunkRange{cr})
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, smallDrain))
		co.mu.Lock()
		co.peerDead[sk] = true
		co.mu.Unlock()
		return fmt.Errorf("%s: answered %s", src.Agent, resp.Status)
	}
	if resp.StatusCode == http.StatusServiceUnavailable {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, smallDrain))
		c.stats.recordFailure(src.Agent, time.Now())
		co.penalizeBatch(sk, []blob.ChunkRange{cr})
		return errBusy
	}
	wantOK := resp.StatusCode == http.StatusPartialContent && resp.ContentLength == int64(cr.Size) &&
		rangeMatches(resp.Header.Get("Content-Range"), cr.Offset, endByte, co.blobSize)
	if !wantOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, smallDrain))
		c.stats.recordFailure(src.Agent, time.Now())
		co.penalizeBatch(sk, []blob.ChunkRange{cr})
		return fmt.Errorf("%s: range answered %s with %d bytes", src.Agent, resp.Status, resp.ContentLength)
	}
	putErr := put(cr.Index, &stallReader{r: io.LimitReader(resp.Body, int64(cr.Size)), cancel: cancel})
	if putErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.stats.recordFailure(src.Agent, time.Now())
		co.penalizeBatch(sk, []blob.ChunkRange{cr})
		return putErr
	}
	c.stats.recordThroughput(src.Agent, int64(cr.Size), time.Since(started), time.Now())
	c.stats.recordSuccess(src.Agent, time.Now())
	co.markDone(cr.Index, time.Since(started))
	return nil
}

func (co *chunkCoord) markDone(idx int, dur time.Duration) {
	co.mu.Lock()
	if !co.done[idx] {
		co.done[idx] = true
		co.remaining--
		co.deadline = time.Now().Add(startTimeout)
		co.recordDuration(dur)
		co.advanceFirst()
	}
	co.cond.Broadcast()
	co.mu.Unlock()
}

func (co *chunkCoord) penalizeBatch(sk string, batch []blob.ChunkRange) {
	co.mu.Lock()
	// Peer ranking prefers healthy alternatives. When all seeds are
	// temporarily busy, allow another attempt within the idle budget.
	delay := basePeerCooldown
	if co.numFull <= 1 {
		delay = 500 * time.Millisecond
	}
	until := time.Now().Add(delay)
	for _, cr := range batch {
		if co.done[cr.Index] {
			continue
		}
		if co.chunkBadPeer[cr.Index] == nil {
			co.chunkBadPeer[cr.Index] = map[string]time.Time{}
		}
		co.chunkBadPeer[cr.Index][sk] = until
		co.chunkFails[cr.Index]++
	}
	co.cond.Broadcast()
	co.mu.Unlock()
}

type stallReader struct {
	r       io.Reader
	cancel  context.CancelFunc
	slow    slowGuard
	slowErr error
}

func (sr *stallReader) Read(p []byte) (int, error) {
	if sr.slowErr != nil {
		return 0, sr.slowErr
	}
	start := time.Now()
	t := time.AfterFunc(stallTimeout, sr.cancel)
	n, err := sr.r.Read(p)
	elapsed := time.Since(start)
	if !t.Stop() && err == nil {
		err = fmt.Errorf("nothing came for %v", stallTimeout)
	}
	if err == nil {
		if _, slowErr := sr.slow.record(elapsed, n, false); slowErr != nil {
			sr.cancel()
			if n == 0 {
				err = slowErr
			} else {
				sr.slowErr = slowErr
			}
		}
	}
	return n, err
}

func rangeMatches(hdr string, wantStart, wantEnd, wantTotal int64) bool {
	s, ok := strings.CutPrefix(hdr, "bytes ")
	if !ok {
		return false
	}
	rng, tot, ok := strings.Cut(s, "/")
	if !ok {
		return false
	}
	a, b, ok := strings.Cut(rng, "-")
	if !ok {
		return false
	}
	st, err1 := strconv.ParseInt(a, 10, 64)
	en, err2 := strconv.ParseInt(b, 10, 64)
	tl, err3 := strconv.ParseInt(tot, 10, 64)
	return err1 == nil && err2 == nil && err3 == nil && st == wantStart && en == wantEnd && tl == wantTotal
}

type rangeBlock struct {
	cur int64
	end int64
}

// fetchParallel stripes bounded parallel HTTP Range GET requests across full
// sources (v0.1.x coexistence and forged-recipe fallback) while keeping
// streaming prefix and heldBack whole-blob SHA-256 verification.
func (c *Cache) fetchParallel(ctx context.Context, digest string, size int64, sources []api.BlobSource) (*blob.File, error) {
	blockSize := int64(rangeBlockLarge)
	if size < 16<<20 {
		blockSize = rangeBlockSmall
	}
	var blocks []rangeBlock
	for off := int64(0); off < size; off += blockSize {
		blocks = append(blocks, rangeBlock{cur: off, end: min(off+blockSize, size)})
	}
	if len(blocks) <= 1 {
		return nil, errNoRange
	}

	// Synchronously open block 0 before creating a writer so non-Range peers
	// (200 OK full body), permanent errors (404/403/dead), and TLS errors
	// fail or fall back immediately without hanging streaming callers.
	pSrc, pResp, pCancel, pStart, err := c.probeRangeBlock0(ctx, sources, size, blocks[0].end)
	if err != nil {
		return nil, err
	}
	dropProbe := func() {
		pCancel()
		_ = pResp.Body.Close()
	}
	return c.o.Blobs.FetchParallelWithCleanup(ctx, digest, size, dropProbe, func(pctx context.Context, w *blob.Writer) error {
		stopProbeCancel := context.AfterFunc(pctx, pCancel)
		defer stopProbeCancel()
		var mu sync.Mutex
		next := 1 // block 0 is already opened above
		peerBusy := map[string]int{}
		failures := rangeFailures{}
		var firstErr error

		pickBlock := func() (int, bool) {
			mu.Lock()
			defer mu.Unlock()
			if firstErr != nil || next >= len(blocks) {
				return 0, false
			}
			i := next
			next++
			return i, true
		}

		workers := min(maxTransferWorkers, len(blocks))
		var wg sync.WaitGroup
		// Worker 0 drains the already-open block 0 first, then joins the pool.
		wg.Go(func() {
			buf := chunkWireBuffers.Get().(*[]byte)
			defer chunkWireBuffers.Put(buf)
			blk0 := &blocks[0]
			mu.Lock()
			peerBusy[pSrc.Agent]++
			mu.Unlock()
			err0 := c.drainRangeBody(pctx, pSrc, pResp, pCancel, pStart, blk0, w, *buf)
			mu.Lock()
			peerBusy[pSrc.Agent]--
			failures.record(pSrc.Agent, false, err0)
			mu.Unlock()
			if err0 != nil && blk0.cur < blk0.end && pctx.Err() == nil {
				// Resume remaining bytes of block 0 from another peer.
				if rerr := c.retryRangeBlock(pctx, sources, size, blk0, w, *buf, &mu, peerBusy, failures, &firstErr); rerr != nil {
					return
				}
			}
			for {
				idx, ok := pickBlock()
				if !ok {
					return
				}
				if rerr := c.retryRangeBlock(pctx, sources, size, &blocks[idx], w, *buf, &mu, peerBusy, failures, &firstErr); rerr != nil {
					return
				}
			}
		})
		for range workers - 1 {
			wg.Go(func() {
				buf := chunkWireBuffers.Get().(*[]byte)
				defer chunkWireBuffers.Put(buf)
				for {
					idx, ok := pickBlock()
					if !ok {
						return
					}
					if rerr := c.retryRangeBlock(pctx, sources, size, &blocks[idx], w, *buf, &mu, peerBusy, failures, &firstErr); rerr != nil {
						return
					}
				}
			})
		}
		wg.Wait()
		if pctx.Err() != nil {
			return pctx.Err()
		}
		return firstErr
	})
}

func (c *Cache) probeRangeBlock0(ctx context.Context, sources []api.BlobSource, totalSize, end int64) (api.BlobSource, *http.Response, context.CancelFunc, time.Time, error) {
	ranked := c.stats.rank(sources, end, nil, true, time.Now())
	var permanent, lastFailed []error
	deadline := time.Now().Add(startTimeout)
	tries := 0
	for {
		var next []api.BlobSource
		var failed []error
		for _, src := range ranked {
			if ctx.Err() != nil {
				return api.BlobSource{}, nil, nil, time.Time{}, ctx.Err()
			}
			tries++
			if tries > maxTries || time.Now().After(deadline) {
				if len(failed) == 0 {
					failed = lastFailed
				}
				return api.BlobSource{}, nil, nil, time.Time{}, errors.Join(append(append(permanent, failed...), fmt.Errorf("gave up after %d attempts", tries-1))...)
			}
			hdrs := http.Header{"Range": []string{fmt.Sprintf("bytes=0-%d", end-1)}}
			// Detach the response body from the caller's ctx once headers arrive
			// so a short-lived lookup request does not abort block 0 mid-stream.
			// stopCancel forwards cancellation only while probing.
			rctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
			stopCancel := context.AfterFunc(ctx, cancel)
			resp, started, err := c.peerDo(rctx, src, http.MethodGet, src.URL, nil, hdrs)
			if err != nil {
				stopCancel()
				cancel()
				if ctx.Err() != nil {
					return api.BlobSource{}, nil, nil, time.Time{}, ctx.Err()
				}
				c.stats.recordFailure(src.Agent, time.Now())
				permanent = append(permanent, fmt.Errorf("%s: %w", src.Agent, err))
				continue
			}
			if resp.StatusCode == http.StatusOK && resp.ContentLength == totalSize && end < totalSize {
				stopCancel()
				_ = resp.Body.Close()
				cancel()
				return api.BlobSource{}, nil, nil, time.Time{}, errNoRange
			}
			if resp.StatusCode == http.StatusPartialContent && resp.ContentLength == end &&
				rangeMatches(resp.Header.Get("Content-Range"), 0, end-1, totalSize) {
				if !stopCancel() {
					_ = resp.Body.Close()
					cancel()
					return api.BlobSource{}, nil, nil, time.Time{}, ctx.Err()
				}
				return src, resp, cancel, started, nil
			}
			stopCancel()
			st := resp.StatusCode
			cl := resp.ContentLength
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, smallDrain))
			_ = resp.Body.Close()
			cancel()
			if st == http.StatusServiceUnavailable {
				c.stats.recordFailure(src.Agent, time.Now())
				next = append(next, src)
				failed = append(failed, fmt.Errorf("%s: %w", src.Agent, errBusy))
				continue
			}
			c.stats.recordFailure(src.Agent, time.Now())
			permanent = append(permanent, fmt.Errorf("%s: answered %s with %d bytes", src.Agent, resp.Status, cl))
		}
		ranked = next
		if len(ranked) == 0 {
			return api.BlobSource{}, nil, nil, time.Time{}, errors.Join(append(permanent, failed...)...)
		}
		lastFailed = failed
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return api.BlobSource{}, nil, nil, time.Time{}, ctx.Err()
		}
	}
}

// rangeFailures shares the retry budget across all workers on this transfer.
// The caller holds the same lock used for peerBusy.
type rangeFailures map[string]int

func (f rangeFailures) record(agent string, permanent bool, err error) {
	switch {
	case permanent:
		f[agent] = maxSlowFails
	case errors.Is(err, errSlowPeer):
		f[agent]++
	case err == nil && f[agent] < maxSlowFails:
		delete(f, agent)
	}
}

func (c *Cache) retryRangeBlock(pctx context.Context, sources []api.BlobSource, size int64, blk *rangeBlock, w *blob.Writer, buf []byte, mu *sync.Mutex, peerBusy map[string]int, failures rangeFailures, firstErr *error) error {
	var tries int
	var lastAgent string
	deadline := time.Now().Add(rangeBlockTimeout)
	for blk.cur < blk.end {
		if pctx.Err() != nil {
			return pctx.Err()
		}
		tries++
		if tries > maxTries || time.Now().After(deadline) {
			err := fmt.Errorf("%s stopped after %d of %d bytes: gave up after %d attempts", lastAgent, blk.cur, size, tries-1)
			mu.Lock()
			if *firstErr == nil {
				*firstErr = err
			}
			mu.Unlock()
			return err
		}
		mu.Lock()
		if *firstErr != nil {
			err := *firstErr
			mu.Unlock()
			return err
		}
		var alive []api.BlobSource
		for _, s := range sources {
			if failures[s.Agent] < maxSlowFails {
				alive = append(alive, s)
			}
		}
		if len(alive) == 0 {
			err := errors.New("no other machine has it")
			if *firstErr == nil {
				*firstErr = err
			}
			mu.Unlock()
			return err
		}
		ranked := c.stats.rank(alive, blk.end-blk.cur, peerBusy, true, time.Now())
		chosen := ranked[0]
		if len(ranked) >= 2 {
			for _, s := range ranked {
				if peerBusy[s.Agent] < maxWorkersPerPeer {
					chosen = s
					break
				}
			}
		}
		peerBusy[chosen.Agent]++
		lastAgent = chosen.Agent
		mu.Unlock()

		rel, aerr := c.acquireOutbound(pctx)
		if aerr != nil {
			mu.Lock()
			peerBusy[chosen.Agent]--
			mu.Unlock()
			return aerr
		}
		before := blk.cur
		permanent, busy, err := c.fetchRangeBlock(pctx, chosen, size, blk, w, buf)
		rel()
		if blk.cur > before && !errors.Is(err, errSlowPeer) {
			deadline = time.Now().Add(rangeBlockTimeout)
		}

		mu.Lock()
		peerBusy[chosen.Agent]--
		failures.record(chosen.Agent, permanent, err)
		mu.Unlock()

		if errors.Is(err, errNoRange) {
			mu.Lock()
			if *firstErr == nil {
				*firstErr = errNoRange
			}
			mu.Unlock()
			return errNoRange
		}
		if err == nil && blk.cur >= blk.end {
			return nil
		}
		if pctx.Err() != nil {
			return pctx.Err()
		}
		if busy {
			select {
			case <-time.After(250 * time.Millisecond):
			case <-pctx.Done():
				return pctx.Err()
			}
		}
	}
	return nil
}

func (c *Cache) drainRangeBody(ctx context.Context, src api.BlobSource, resp *http.Response, cancel context.CancelFunc, started time.Time, blk *rangeBlock, w *blob.Writer, buf []byte) error {
	defer cancel()
	defer resp.Body.Close()
	var got int64
	sr := &stallReader{r: resp.Body, cancel: cancel}
	for blk.cur < blk.end {
		rem := min(int64(len(buf)), blk.end-blk.cur)
		n, rerr := sr.Read(buf[:rem])
		if n > 0 {
			if _, werr := w.WriteAt(buf[:n], blk.cur); werr != nil {
				return werr
			}
			blk.cur += int64(n)
			got += int64(n)
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) && blk.cur >= blk.end {
				break
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			c.stats.recordFailure(src.Agent, time.Now())
			return rerr
		}
	}
	c.stats.recordThroughput(src.Agent, got, time.Since(started), time.Now())
	c.stats.recordSuccess(src.Agent, time.Now())
	return nil
}

func (c *Cache) fetchRangeBlock(ctx context.Context, src api.BlobSource, totalSize int64, blk *rangeBlock, w *blob.Writer, buf []byte) (permanent, busy bool, err error) {
	wantLen := blk.end - blk.cur
	hdrs := http.Header{"Range": []string{fmt.Sprintf("bytes=%d-%d", blk.cur, blk.end-1)}}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()

	resp, started, err := c.peerDo(rctx, src, http.MethodGet, src.URL, nil, hdrs)
	if err != nil {
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		c.stats.recordFailure(src.Agent, time.Now())
		return false, false, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusForbidden, http.StatusNotFound:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, smallDrain))
		return true, false, fmt.Errorf("%s: answered %s", src.Agent, resp.Status)
	case http.StatusServiceUnavailable:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, smallDrain))
		c.stats.recordFailure(src.Agent, time.Now())
		return false, true, errBusy
	}
	if blk.cur == 0 && blk.end < totalSize && resp.StatusCode == http.StatusOK && resp.ContentLength == totalSize {
		_ = resp.Body.Close()
		return false, false, errNoRange
	}
	ok206 := resp.StatusCode == http.StatusPartialContent && resp.ContentLength == wantLen &&
		rangeMatches(resp.Header.Get("Content-Range"), blk.cur, blk.end-1, totalSize)
	ok200 := resp.StatusCode == http.StatusOK && blk.cur == 0 && blk.end == totalSize && resp.ContentLength == totalSize
	if !ok206 && !ok200 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, smallDrain))
		c.stats.recordFailure(src.Agent, time.Now())
		return true, false, fmt.Errorf("%s: answered %s with %d bytes", src.Agent, resp.Status, resp.ContentLength)
	}

	var got int64
	sr := &stallReader{r: resp.Body, cancel: cancel}
	for blk.cur < blk.end {
		rem := min(int64(len(buf)), blk.end-blk.cur)
		n, rerr := sr.Read(buf[:rem])
		if n > 0 {
			if _, werr := w.WriteAt(buf[:n], blk.cur); werr != nil {
				return false, false, werr
			}
			blk.cur += int64(n)
			got += int64(n)
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) && blk.cur >= blk.end {
				break
			}
			if ctx.Err() != nil {
				return false, false, ctx.Err()
			}
			c.stats.recordFailure(src.Agent, time.Now())
			return false, false, rerr
		}
	}
	c.stats.recordThroughput(src.Agent, got, time.Since(started), time.Now())
	c.stats.recordSuccess(src.Agent, time.Now())
	return false, false, nil
}

// rangeBlockTimeout bounds how long a single parallel Range block waits without
// making progress. Overridden in tests.
var rangeBlockTimeout = startTimeout
