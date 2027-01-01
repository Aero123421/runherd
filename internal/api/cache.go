package api

import (
	"strings"
	"time"
)

// Agents store cached bytes; the server decides who may read and write which
// entry and knows which machine has which bytes. An agent never decides about
// access by itself: it forwards the job's own proof (GitHub's signed runtime
// token, or a presigned GitLab URL) and moves bytes once the server agrees.
//
// Every failure on this path is a cache miss for the job, never a failed job.

// CacheKind separates entries that must never be mixed up.
type CacheKind string

const (
	CacheActions CacheKind = "actions" // actions/cache and everything speaking its protocol
	CacheVolume  CacheKind = "volume"  // file system images mounted by the Runherd cache action
	CacheObject  CacheKind = "object"  // GitLab's distributed cache objects
)

// StrictCacheClient tells by its user agent whether a client of GitHub's cache fails
// the job when it cannot save an entry. BuildKit fails the whole build.
func StrictCacheClient(userAgent string) bool {
	return strings.HasPrefix(userAgent, "buildkit/") || strings.HasPrefix(userAgent, "go-actions-cache/")
}

// CacheEntry is one saved cache.
type CacheEntry struct {
	ID        int64             `json:"id"`
	Kind      CacheKind         `json:"kind"`
	Repo      string            `json:"repo"`  // owner/name, or the GitLab project path prefix
	Scope     string            `json:"scope"` // the ref it was written from
	Key       string            `json:"key"`
	Version   string            `json:"version"`
	Digest    string            `json:"digest"` // sha256:…
	Size      int64             `json:"size"`
	Meta      map[string]string `json:"meta,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
	UsedAt    time.Time         `json:"used_at"`
}

// BlobSource is another machine that has a blob (or verified chunks of it while
// a swarm transfer is in flight).
type BlobSource struct {
	Agent      string `json:"agent"`
	URL        string `json:"url"`
	Tier       string `json:"tier"`
	Mode       string `json:"mode,omitempty"`
	SameSubnet bool   `json:"same_subnet,omitempty"`
	LoadPct    int    `json:"load_pct,omitempty"`
	Partial    bool   `json:"partial,omitempty"`
}

// SameBlobSources compares transfer plans without restarting work for
// changes in peer load or preference order.
func SameBlobSources(a, b []BlobSource) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[BlobSource]int, len(a))
	for _, src := range a {
		src.LoadPct = 0
		counts[src]++
	}
	for _, src := range b {
		src.LoadPct = 0
		if counts[src] == 0 {
			return false
		}
		counts[src]--
	}
	return true
}

// CacheLookupRequest finds an entry for a running GitHub job.
type CacheLookupRequest struct {
	Instance     string    `json:"instance"`
	Kind         CacheKind `json:"kind"`
	RuntimeToken Secret    `json:"runtime_token"`
	// Keys in order of preference. Each matches exactly or as a prefix, newest
	// entry first, exactly as actions/cache documents it.
	Keys    []string `json:"keys"`
	Version string   `json:"version"`
	// LookupOnly marks a metadata-only probe that will not transfer bytes and
	// must not be counted in cache hit/miss statistics.
	LookupOnly bool `json:"lookup_only,omitempty"`
	// VerifyOnly asks the server to validate the running job's token and VM
	// identity for the volume cache without looking up entries or counting
	// hits/misses.
	VerifyOnly bool `json:"verify_only,omitempty"`
}

// CacheLookupResponse has a nil Entry on a miss.
type CacheLookupResponse struct {
	Entry    *CacheEntry  `json:"entry,omitempty"`
	Sources  []BlobSource `json:"sources,omitempty"`
	Verified bool         `json:"verified,omitempty"`
}

// CacheReserveRequest asks to save an entry. The server answers with a conflict
// when the key exists or another job is saving it, and with forbidden when the
// job may not write.
type CacheReserveRequest struct {
	Instance     string    `json:"instance"`
	Kind         CacheKind `json:"kind"`
	RuntimeToken Secret    `json:"runtime_token"`
	Key          string    `json:"key"`
	Version      string    `json:"version"`
	Size         int64     `json:"size,omitempty"` // when known
}

// CacheReserveResponse allows one upload.
type CacheReserveResponse struct {
	Upload   string `json:"upload"`
	MaxBytes int64  `json:"max_bytes"`
}

// CacheCommitRequest makes an uploaded entry visible.
type CacheCommitRequest struct {
	Instance string `json:"instance"`
	Upload   string `json:"upload"`
	Digest   string `json:"digest"`
	Size     int64  `json:"size"`
}

// CacheCommitResponse returns the new entry.
type CacheCommitResponse struct {
	EntryID int64 `json:"entry_id"`
}

// CacheAbortRequest gives a reservation back.
type CacheAbortRequest struct {
	Instance string `json:"instance"`
	Upload   string `json:"upload"`
}

// ObjectRequest forwards a presigned S3 request, without its body, so that only
// the server needs the signing key.
type ObjectRequest struct {
	Instance string            `json:"instance"`
	Method   string            `json:"method"` // GET, HEAD, PUT
	Host     string            `json:"host"`
	Path     string            `json:"path"` // escaped, as on the wire
	RawQuery string            `json:"raw_query"`
	Header   map[string]string `json:"header"` // lower-case names
}

// ObjectResponse has an Entry for GET and HEAD hits, and an Upload for PUT.
type ObjectResponse struct {
	Entry    *CacheEntry  `json:"entry,omitempty"`
	Sources  []BlobSource `json:"sources,omitempty"`
	Upload   string       `json:"upload,omitempty"`
	MaxBytes int64        `json:"max_bytes,omitempty"`
}

// BlobState is one blob an agent has.
type BlobState struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
	Tier   string `json:"tier"`
}

// InventoryRequest tells the server which blobs an agent has. Full replaces what
// the server knows about the digests from From up to but without To, where an
// empty To means the end; otherwise Blobs are additions or tier moves and Removed
// went away.
type InventoryRequest struct {
	Full    bool        `json:"full"`
	From    string      `json:"from,omitempty"`
	To      string      `json:"to,omitempty"`
	Blobs   []BlobState `json:"blobs,omitempty"`
	Removed []string    `json:"removed,omitempty"`
}

// InventoryResponse lists blobs no entry refers to any more.
type InventoryResponse struct {
	Delete []string `json:"delete,omitempty"`
}
