package cache

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/Aero123421/runherd/internal/api"
)

const (
	// reportEvery is how soon the server learns about new and lost blobs.
	reportEvery = 3 * time.Second
	// recountEvery is how often it hears about all blobs, in case the two sides
	// disagree.
	recountEvery = time.Hour
	// maxReport is how many blobs fit into one message, see httpjson.MaxBody.
	maxReport = 100_000
)

// Run keeps the server informed about which blobs are here, and deletes those that
// no entry refers to any more.
func (c *Cache) Run(ctx context.Context) error {
	var known uint64 // the latest change that the server knows
	var counted time.Time
	wait := reportEvery
	for {
		since := known
		all := counted.IsZero() || time.Since(counted) > recountEvery
		if all {
			since = 0
		}
		latest, blobs, removed, full := c.o.Blobs.Changes(since)
		full = full || all // everything came after the beginning
		if all || latest != known {
			err := c.report(ctx, api.InventoryRequest{Full: full, Blobs: blobs, Removed: removed})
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
	slices.SortFunc(in.Blobs, func(a, b api.BlobState) int { return cmp.Compare(a.Digest, b.Digest) })
	for {
		rest := in.Blobs[min(len(in.Blobs), maxReport):]
		in.Blobs = in.Blobs[:len(in.Blobs)-len(rest)]
		in.To = ""
		if in.Full && len(rest) > 0 {
			in.To = rest[0].Digest
		}
		var out api.InventoryResponse
		ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		_, err := c.o.Server.Do(ctx, http.MethodPost, "/agent/v1/cache/inventory", in, &out)
		cancel()
		if err != nil {
			return err
		}
		c.o.Blobs.Delete(out.Delete...)
		if len(rest) == 0 {
			return nil
		}
		in = api.InventoryRequest{Full: in.Full, From: in.To, Blobs: rest}
	}
}
