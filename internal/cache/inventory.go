package cache

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

const (
	// reportEvery is how soon the server learns about new and lost blobs.
	reportEvery = 3 * time.Second
	// recountEvery is how often it hears about all blobs, in case the two sides
	// disagree.
	recountEvery = time.Hour
	// reapEvery is how often idle unfinished uploads are reclaimed.
	reapEvery = 15 * time.Second
	// maxReport bounds one inventory message so each request stays well below
	// both httpjson.MaxBody and the server's 60 s ReadTimeout on slow links
	// (~250 KB worst-case per message).
	maxReport = 2_000
)

// Run keeps the server informed about which blobs are here, deletes those that
// no entry refers to any more, and runs opportunistic background replication.
func (c *Cache) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	c.runReplicaLoop(ctx, &wg)
	defer wg.Wait()
	var known uint64 // the latest change that the server knows
	var counted, reaped time.Time
	wait := reportEvery
	for {
		if now := time.Now(); reaped.IsZero() || now.Sub(reaped) >= reapEvery {
			c.reapStaleUploads(ctx, now)
			c.prunePeerTransports(now)
			reaped = now
		}
		since := known
		all := counted.IsZero() || time.Since(counted) > recountEvery
		if all {
			since = 0
		}
		// Capture the save generation before Changes so any blob created or
		// re-saved while this report is in flight cannot be deleted by a stale
		// response from the server.
		gen := c.o.Blobs.SaveGen()
		latest, blobs, removed, full := c.o.Blobs.Changes(since)
		full = full || all // everything came after the beginning
		if all || latest != known {
			err := c.reportAt(ctx, api.InventoryRequest{Full: full, Blobs: blobs, Removed: removed}, gen)
			switch {
			case err == nil:
				known, wait = latest, reportEvery
				if full {
					counted = time.Now()
				}
			case ctx.Err() == nil:
				c.o.Log.Warn("could not tell the server which blobs are here", "error", err)
				wait = min(2*wait, time.Minute)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// report sends an inventory, in parts if it is long. Each part of a full one says
// which digests it is about, so that the server forgets no others.
func (c *Cache) report(ctx context.Context, in api.InventoryRequest) error {
	return c.reportAt(ctx, in, c.o.Blobs.SaveGen())
}

func (c *Cache) reportAt(ctx context.Context, in api.InventoryRequest, gen uint64) error {
	if in.Full {
		return c.reportFull(ctx, in, gen)
	}
	return c.reportDelta(ctx, in, gen)
}

func (c *Cache) reportFull(ctx context.Context, in api.InventoryRequest, gen uint64) error {
	blobs := slices.Clone(in.Blobs)
	slices.SortFunc(blobs, func(a, b api.BlobState) int { return cmp.Compare(a.Digest, b.Digest) })
	// Deduplicate adjacent identical digests (last entry wins, matching
	// store.PutInventory) so a digest is never split across a [From, To) boundary.
	if len(blobs) > 1 {
		out := blobs[:0]
		for i, b := range blobs {
			if i+1 < len(blobs) && blobs[i+1].Digest == b.Digest {
				continue
			}
			out = append(out, b)
		}
		blobs = out
	}
	from, end := in.From, in.To
	rest := blobs
	for {
		n := min(len(rest), maxReport)
		part := rest[:n]
		rest = rest[n:]
		to := end
		if len(rest) > 0 {
			to = rest[0].Digest
		}
		if err := c.sendInventory(ctx, api.InventoryRequest{Full: true, From: from, To: to, Blobs: part}, gen); err != nil {
			return err
		}
		if len(rest) == 0 {
			return nil
		}
		from = to
	}
}

func (c *Cache) reportDelta(ctx context.Context, in api.InventoryRequest, gen uint64) error {
	blobs, removed := in.Blobs, in.Removed
	for {
		bN := min(len(blobs), maxReport)
		rN := min(len(removed), maxReport-bN)
		msg := api.InventoryRequest{Blobs: blobs[:bN], Removed: removed[:rN]}
		blobs, removed = blobs[bN:], removed[rN:]
		if err := c.sendInventory(ctx, msg, gen); err != nil {
			return err
		}
		if len(blobs) == 0 && len(removed) == 0 {
			return nil
		}
	}
}

func (c *Cache) sendInventory(ctx context.Context, in api.InventoryRequest, gen uint64) error {
	var out api.InventoryResponse
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	_, err := c.o.Server.Do(reqCtx, http.MethodPost, "/agent/v1/cache/inventory", in, &out)
	cancel()
	if err != nil {
		return err
	}
	c.o.Blobs.DeleteIfUnchanged(gen, out.Delete...)
	return nil
}
