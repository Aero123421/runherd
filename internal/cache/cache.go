// Package cache gives jobs their caches from this machine's disks.
//
// The server decides who may read and write which entry. This package moves the
// bytes: between guests and the blobs of this machine, and between machines.
// Whatever goes wrong here is a cache miss for the job and never fails it.
package cache

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mathrand "math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
)

const (
	// serverTimeout bounds calls to the server that a job waits for.
	serverTimeout = 5 * time.Second
	// reserveTimeout is longer, because the server may have to wait for GitHub to
	// say that the job has started.
	reserveTimeout = 15 * time.Second
	// holdFor is how long a blob is kept ready for a guest that does not come.
	holdFor = 5 * time.Minute
	// addressLife bounds signed addresses. Most end earlier, with their VM.
	addressLife = 6 * time.Hour

	// What one VM can keep busy. Real clients stay far below.
	maxRequests = 64       // requests at a time, others wait
	maxLookups  = 2        // of them that search the server's index, which all jobs share
	maxHeld     = 64       // blobs kept ready
	maxVolumes  = 12       // blobs that cannot be dropped as long as the VM runs; matches QEMU's hotplug ports
	maxUploads  = 256      // unfinished uploads
	maxBlocks   = 50_000   // blocks of one upload, as in Azure; twice that of all
	maxMessage  = 64 << 10 // bytes of a request that is not a blob

	// maxLines is what the cache may add to a job's log.
	maxLines = 10
)

// Options connect the cache to the rest of the agent.
type Options struct {
	Blobs  *blob.Store
	Server interface { // *agent.Link
		Do(ctx context.Context, method, path string, in, out any) (bool, error)
	}
	Peer *tls.Config // Link.PeerTLS(); nil means no other agents
	// Key signs guest blob URLs. When empty or shorter than 32 bytes, a random
	// ephemeral key is generated.
	Key []byte
	Log *slog.Logger
}

// Cache implements agent.Cache. It is safe for concurrent use.
type Cache struct {
	o       Options
	key     []byte      // signs addresses
	start   time.Time   // what the expiry of addresses counts from
	peerTLS *tls.Config // cloned base config for PinPeerTLS; nil without other agents

	// How long an upload that is complete waits for the server. A restart is over by
	// then.
	commitFor time.Duration
	// How long an idle unfinished upload is kept before being reclaimed.
	// uploadStartIdle applies before the first block begins; uploadIdle applies
	// once a block has started arriving.
	uploadStartIdle time.Duration
	uploadIdle      time.Duration

	// Optional timing overrides for background replica tests.
	replicaPoll       time.Duration
	replicaBackoffMin time.Duration
	replicaBackoffMax time.Duration
	replicaLocalWait  time.Duration

	fgTransfers atomic.Int32 // active outbound foreground peer transfers
	fgInbound   atomic.Int32 // active inbound foreground peer streams

	repMu      sync.Mutex
	repDesired []api.ReplicaSpec
	repActive  *replicaActive
	repWake    chan struct{} // capacity 1

	mu       sync.Mutex
	vms      map[string]*vm
	busy     map[string]int        // GitLab's requests in progress, by the VM's address
	peerPool map[string]*peerEntry // pinned per-agent transports
}

// New returns a cache without any VMs.
func New(o Options) *Cache {
	c := &Cache{
		o:               o,
		key:             make([]byte, 32),
		start:           time.Now(),
		commitFor:       15 * time.Second,
		uploadStartIdle: time.Hour,
		uploadIdle:      silence,
		repWake:         make(chan struct{}, 1),
		vms:             map[string]*vm{},
		busy:            map[string]int{},
		peerPool:        map[string]*peerEntry{},
	}
	if len(o.Key) >= 32 {
		copy(c.key, o.Key[:32])
	} else {
		_, _ = rand.Read(c.key) // never fails since Go 1.24
	}
	if o.Peer != nil {
		c.peerTLS = o.Peer.Clone()
	}
	return c
}

// vm is what one VM has going on. GitLab's requests do not say which VM they come
// from; all of them share the one with an empty ID, which never ends.
//
// An upload's lock may be held when taking mu, never the other way round.
type vm struct {
	id    string
	ctx   context.Context // ends with the VM
	end   context.CancelFunc
	slots chan struct{} // one for each request in progress
	looks chan struct{} // one for each lookup in progress

	mu      sync.Mutex
	held    map[string]*held      // by digest
	uploads map[string]*upload    // by number
	made    int                   // the last upload's number
	blocks  int                   // of all unfinished uploads
	room    map[string]int64      // that they take on the disk, by what upload.from says
	extra   map[string]int64      // temporary disk room for duplicate-block replacements
	pins    map[string]*volumePin // by digest, volumes pinned for the VM
	entries []entry               // for the job's log, at most maxLines
	count   int                   // of all entries
	bytes   int64                 // of all entries
	logged  map[string]time.Time  // when each kind of trouble was last logged
}

type volumePin struct {
	path     string // pinned blob path once installed
	release  func() // nil while initial Pin is still in flight
	pending  int    // in-flight PrepareVolume calls holding this pin
	attached bool   // true once an attach succeeded; stays pinned until Ended
	logged   bool   // true once the restored line was logged
}

func (v *vm) dropVolumePin(digest string, p *volumePin) {
	var drop func()
	v.mu.Lock()
	if v.pins != nil && v.pins[digest] == p {
		p.pending--
		if !p.attached && p.pending == 0 {
			delete(v.pins, digest)
			drop = p.release
		}
	}
	v.mu.Unlock()
	if drop != nil {
		drop()
	}
}

func (c *Cache) vm(id string) *vm {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := c.vms[id]
	if v == nil {
		v = &vm{id: id, slots: make(chan struct{}, maxRequests), looks: make(chan struct{}, maxLookups), held: map[string]*held{},
			uploads: map[string]*upload{}, room: map[string]int64{}, extra: map[string]int64{}, pins: map[string]*volumePin{}, logged: map[string]time.Time{},
			// A number that was given out before the agent restarted must not mean a new upload.
			made: mathrand.IntN(1 << 30)}
		v.ctx, v.end = context.WithCancel(context.Background())
		c.vms[id] = v
	}
	return v
}

// within runs a request, but not more than maxRequests at a time and none for
// longer than the VM: one that is switched off leaves its connections hanging.
func (v *vm) within(w http.ResponseWriter, r *http.Request, serve func(r *http.Request)) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	conn := http.NewResponseController(w)
	defer context.AfterFunc(v.ctx, func() {
		cancel()
		_ = conn.SetReadDeadline(time.Now())
		_ = conn.SetWriteDeadline(time.Now())
	})()
	select {
	case v.slots <- struct{}{}:
		defer func() { <-v.slots }()
		serve(r.WithContext(ctx))
	case <-ctx.Done():
		panic(http.ErrAbortHandler) // or the client would take this for a success
	}
}

// Ended lets go of everything a VM had.
func (c *Cache) Ended(instance string) {
	v := c.vm(instance)
	v.end()
	v.mu.Lock()
	for _, h := range v.held {
		h.release()
	}
	uploads, pins := v.uploads, v.pins
	v.held, v.uploads, v.pins = nil, nil, nil
	v.mu.Unlock()
	for _, p := range pins {
		if p.release != nil {
			p.release()
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, u := range uploads {
		c.abort(ctx, u)
	}
	// Requests that were on their way for longer than this do not exist.
	time.AfterFunc(time.Minute, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.vms, instance)
	})
}

// Tiers reports how full the disks are.
func (c *Cache) Tiers() []api.TierState { return c.o.Blobs.Tiers() }

// trouble logs why a VM has to do without its cache. Guests can cause any number of
// problems but must not fill the log, so it takes one line a second of each kind.
func (c *Cache) trouble(v *vm, what string, err error) {
	v.mu.Lock()
	often := time.Since(v.logged[what]) < time.Second
	if !often {
		v.logged[what] = time.Now()
	}
	v.mu.Unlock()
	if often {
		return
	}
	level := slog.LevelWarn
	if errors.As(err, new(*api.Error)) {
		level = slog.LevelInfo // it was refused, so nothing is broken
	}
	c.o.Log.Log(v.ctx, level, what, "instance", v.id, "error", err)
}

// ask calls the server while a job waits.
func (c *Cache) ask(ctx context.Context, call string, in, out any) error {
	limit := serverTimeout
	if call == "reserve" {
		limit = reserveTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	_, err := c.o.Server.Do(ctx, http.MethodPost, "/agent/v1/cache/"+call, in, out)
	return err
}

// find asks the server for an entry. Every failure is a miss.
func (c *Cache) find(ctx context.Context, v *vm, in api.CacheLookupRequest) (*api.CacheEntry, []api.BlobSource) {
	if ctx.Err() != nil {
		return nil, nil
	}
	in.Instance = v.id
	select {
	case v.looks <- struct{}{}:
		defer func() { <-v.looks }()
	case <-ctx.Done():
		return nil, nil
	}
	if ctx.Err() != nil {
		return nil, nil
	}
	var out api.CacheLookupResponse
	if err := c.ask(ctx, "lookup", in, &out); err != nil {
		c.trouble(v, "could not look up a cache entry", err)
		return nil, nil
	}
	return out.Entry, out.Sources
}

// verifyVolume asks the server to validate the running job's token and VM
// identity for the volume cache without looking up entries, transferring bytes,
// or holding blobs. It shares the per-VM lookup concurrency bound.
func (c *Cache) verifyVolume(ctx context.Context, j client) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	select {
	case j.vm.looks <- struct{}{}:
		defer func() { <-j.vm.looks }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	in := api.CacheLookupRequest{
		Instance:     j.vm.id,
		Kind:         api.CacheVolume,
		RuntimeToken: j.token,
		VerifyOnly:   true,
	}
	var out api.CacheLookupResponse
	if err := c.ask(ctx, "lookup", in, &out); err != nil {
		c.trouble(j.vm, "could not verify volume cache access", err)
		return err
	}
	if !out.Verified {
		return httpjson.Errorf(api.CodeUnsupported, "the server does not support volume access verification")
	}
	return nil
}

// Volume brings a volume here completely, pins it until the VM is gone, and
// logs the restore immediately. Callers that attach the disk should use
// PrepareVolume instead.
func (c *Cache) Volume(ctx context.Context, instance string, req api.AttachRequest) (api.AttachResponse, string, error) {
	resp, path, finish, err := c.PrepareVolume(ctx, instance, req)
	if finish != nil {
		finish(true)
	}
	return resp, path, err
}

// PrepareVolume brings a volume here completely and pins it until finish is
// called. Passing true to finish keeps it pinned until the VM ends and logs
// the restore once; passing false releases this caller's pin when no other
// caller holds it and nothing has attached it.
func (c *Cache) PrepareVolume(ctx context.Context, instance string, req api.AttachRequest) (api.AttachResponse, string, func(attached bool), error) {
	started, miss := time.Now(), api.AttachResponse{}
	v := c.vm(instance)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(v.ctx, cancel)()

	e, sources := c.find(ctx, v, api.CacheLookupRequest{Kind: api.CacheVolume, RuntimeToken: req.RuntimeToken,
		Keys: append([]string{req.Key}, req.RestoreKeys...), Version: req.Version})
	if e == nil || ctx.Err() != nil {
		return miss, "", nil, nil
	}
	// Reserve a volume slot before downloading so a 13th distinct volume is
	// rejected immediately and concurrent calls cannot overshoot maxVolumes.
	v.mu.Lock()
	if v.ctx.Err() != nil || ctx.Err() != nil || v.pins == nil {
		v.mu.Unlock()
		return miss, "", nil, nil
	}
	p := v.pins[e.Digest]
	if p != nil {
		p.pending++
	} else if len(v.pins) >= maxVolumes {
		v.mu.Unlock()
		return miss, "", nil, httpjson.Errorf(api.CodeUnsupported, "this VM has too many volumes")
	} else {
		p = &volumePin{pending: 1}
		v.pins[e.Digest] = p
	}
	v.mu.Unlock()

	from, err := c.bring(ctx, e.Digest, e.Size, sources)
	if err != nil {
		v.dropVolumePin(e.Digest, p)
		c.trouble(v, "could not get a cached volume", err)
		return miss, "", nil, nil
	}
	path, release, err := c.o.Blobs.Pin(ctx, e.Digest)
	if err != nil {
		v.dropVolumePin(e.Digest, p)
		c.trouble(v, "could not keep a cached volume", err)
		return miss, "", nil, nil
	}
	var dup func()
	v.mu.Lock()
	if v.ctx.Err() != nil || ctx.Err() != nil || v.pins == nil || v.pins[e.Digest] != p {
		v.mu.Unlock()
		release()
		v.dropVolumePin(e.Digest, p)
		return miss, "", nil, nil
	}
	if p.release == nil {
		p.path, p.release = path, release
	} else {
		path, dup = p.path, release
	}
	v.mu.Unlock()
	if dup != nil {
		dup()
	}

	var once sync.Once
	finish := func(attached bool) {
		once.Do(func() {
			var drop func()
			v.mu.Lock()
			// If Ended ran, it cleared v.pins and already called p.release.
			if v.pins != nil && v.pins[e.Digest] == p {
				p.pending--
				if attached {
					p.attached = true
					if !p.logged && v.ctx.Err() == nil {
						p.logged = true
						v.tell(entry{key: e.Key, size: e.Size, took: time.Since(started), from: from})
					}
				} else if !p.attached && p.pending == 0 {
					delete(v.pins, e.Digest)
					drop = p.release
				}
			}
			v.mu.Unlock()
			if drop != nil {
				drop()
			}
		})
	}
	// Virtual disks have room for 20 characters.
	serial := "rh" + strings.TrimPrefix(e.Digest, "sha256:")[:18]
	return api.AttachResponse{Hit: true, MatchedKey: e.Key, Serial: serial, Size: e.Size}, path, finish, nil
}

// Bring makes a blob local. It returns once all of it is here and checked.
func (c *Cache) Bring(ctx context.Context, digest string, size int64, sources []api.BlobSource) error {
	_, err := c.bring(ctx, digest, size, sources)
	return err
}

func (c *Cache) bring(ctx context.Context, digest string, size int64, sources []api.BlobSource) (from string, err error) {
	f, from, err := c.open(ctx, digest, size, sources)
	if err != nil {
		return "", err
	}
	defer f.Close() // the transfer ends when nobody wants it
	done := make(chan error, 1)
	go func() {
		// The end of a blob can only be read once its digest has been checked.
		n, err := f.ReadAt(make([]byte, 1), max(f.Size()-1, 0))
		if n == 1 || f.Size() == 0 && errors.Is(err, io.EOF) {
			err = nil
		}
		done <- err
	}()
	select {
	case err := <-done:
		return from, err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// open returns a blob that is here, or one that is arriving from another machine,
// and says which for the job's log. Its content is certain to come.
func (c *Cache) open(ctx context.Context, digest string, size int64, sources []api.BlobSource) (f *blob.File, from string, err error) {
	if f, err := c.o.Blobs.OpenContext(ctx, digest); err == nil {
		switch f.Kind() {
		case "ssd":
			from = "this machine's SSD"
		case "hdd":
			from = "this machine's hard disk"
		default: // somebody else has just asked for it
			from = "another machine"
		}
		return f, from, nil
	}
	if err := context.Cause(ctx); err != nil {
		return nil, "", err
	}
	bg := isBackgroundPriority(ctx)
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	f, err = c.o.Blobs.Fetch(ctx, digest, size, func(fctx context.Context) (io.ReadCloser, error) {
		if bg {
			fctx = withBackgroundPriority(fctx)
		}
		return c.fetch(fctx, size, sources)
	})
	return f, "another machine", err
}

// entry is something that the job's log tells about.
type entry struct {
	key  string
	size int64
	took time.Duration
	from string // where a restored entry came from
	lost string // why an entry was not saved
}

func (e entry) String() string {
	key := e.key
	if r := []rune(key); len(r) > 80 {
		key = string(r[:79]) + "…"
	}
	seconds := max(e.took.Seconds(), 0.1)
	switch {
	case e.lost != "":
		return fmt.Sprintf("Runherd: %q was not saved: %s.", key, e.lost)
	case e.from != "":
		return fmt.Sprintf("Runherd: restored %q (%s) from %s in %.1f s.", key, human(e.size), e.from, seconds)
	}
	return fmt.Sprintf("Runherd: saved %q (%s) in %.1f s.", key, human(e.size), seconds)
}

func human(size int64) string {
	s := config.Bytes(size).String()
	unit := strings.IndexFunc(s, unicode.IsLetter)
	return s[:unit] + " " + s[unit:]
}

// tell adds a line to the job's log. The caller holds the lock.
func (v *vm) tell(e entry) {
	if len(v.entries) < maxLines {
		v.entries = append(v.entries, e)
	}
	v.count++
	v.bytes += e.size
}

// Lines says what the job got from the cache and what it saved.
func (c *Cache) Lines(instance string) []string {
	v := c.vm(instance)
	v.mu.Lock()
	defer v.mu.Unlock()
	shown, rest := v.entries, v.bytes
	if v.count > maxLines {
		shown = shown[:maxLines-1]
	}
	var lines []string
	for _, e := range shown {
		lines = append(lines, e.String())
		rest -= e.size
	}
	if n := v.count - len(shown); n > 0 {
		lines = append(lines, fmt.Sprintf("Runherd: and %d more cache entries, %s together.", n, human(rest)))
	}
	return lines
}
