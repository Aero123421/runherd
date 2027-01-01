package cache

import (
	"cmp"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/blob"
	"github.com/Aero123421/runherd/internal/httpjson"
)

// loneWait is how long a block waits for a second one to compare sizes with.
const loneWait = time.Second

// buffers are large because every write is a system call.
var buffers = sync.Pool{New: func() any { b := make([]byte, 256<<10); return &b }}

// client is the job that a request of GitHub's protocol comes from.
type client struct {
	vm     *vm
	kind   api.CacheKind
	token  api.Secret
	strict bool // see api.StrictCacheClient
}

// upload is an entry on its way from a guest into one new blob.
type upload struct {
	number       int // for the guest
	vm           *vm
	from         string // the address of the VM if it is one of GitLab's
	kind         api.CacheKind
	key, version string
	strict       bool
	max          int64                     // 0 means no limit
	over         atomic.Bool               // the client will not come back
	disposable   atomic.Bool               // lost, closed, and idle; safe to evict if maxUploads is reached
	heard        atomic.Pointer[time.Time] // when it last sent something

	mu          sync.Mutex
	reservation string            // for the server, until it is used or given back
	size        int64             // as announced, 0 when it was not
	w           *blob.Writer      // since the first block
	begun       time.Time         // when that came
	blocks      map[string]*block // by the client's ID
	order       []*block          // what the client says the entry consists of
	room        int64             // that it takes on the disk
	busy        int               // blocks that are arriving
	retried     bool              // a block was sent more than once
	idle        chan struct{}     // finalizers waiting for outstanding block requests
	closed      bool              // no more blocks, please
	end         int64             // of everything that has a place
	lost        bool              // it will not be saved
	replaced    bool              // superseded an earlier unfinalized upload of the same entry
	digest      string            // of the entry, once the server has it
	entry       int64             // the server's number for it

	// What place knows about numbered blocks.
	unit     int64 // size of all but the last, 0 until that is known
	measured chan struct{}
	lone     struct{ number, size int64 } // the one that came first
	taken    map[int64]bool               // numbers in use
	loose    bool                         // numbers mean nothing here
}

// block is a part of an upload and its place in the file.
type block struct {
	off, size int64
	digest    string // non-empty when replaced by a complete duplicate block blob
	release   func() // pins digest in blobs until replaced or upload closes

	mu  sync.Mutex // held while first-attempt bytes arrive into u.w
	got int64      // bytes that are in u.w
}

func (b *block) complete() bool { return b.digest != "" || b.got >= b.size }

func (j client) newUpload(key, version string, size int64) *upload {
	return &upload{vm: j.vm, kind: j.kind, key: key, version: version, strict: j.strict, size: size,
		blocks: map[string]*block{}, taken: map[int64]bool{}, measured: make(chan struct{})}
}

// find returns a client's latest upload for a key. There is always one; what does
// not exist is closed.
func (j client) find(key, version string) *upload {
	j.vm.mu.Lock()
	defer j.vm.mu.Unlock()
	u := j.newUpload(key, version, 0)
	u.closed = true
	return cmp.Or(j.vm.latest(u), u)
}

// latest returns the last upload of the same entry, if there is one. The caller
// holds the lock.
func (v *vm) latest(u *upload) (last *upload) {
	for _, other := range v.uploads {
		if other.kind == u.kind && other.key == u.key && other.version == u.version && (last == nil || other.number > last.number) {
			last = other
		}
	}
	return last
}

// upload returns the upload with the number that the guest was given. One that is not
// known, because the agent was restarted since, is closed.
func (j client) upload(number string) *upload {
	v := j.vm
	v.mu.Lock()
	defer v.mu.Unlock()
	u := v.uploads[number]
	if u == nil {
		u = &upload{vm: v, key: "upload " + number, strict: j.strict, closed: true}
		if v.uploads != nil && len(v.uploads) < maxUploads {
			v.uploads[number] = u // so that the job's log tells of it only once
		}
	}
	return u
}

// add remembers a new upload, unless there is one of the same entry that goes on: the
// end of an upload only names the entry. Those that are over stay as long as there is
// room, because clients repeat calls.
func (v *vm) add(u *upload) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.ctx.Err() != nil {
		return v.ctx.Err()
	}
	now := time.Now()
	last := v.latest(u)
	if last != nil && !last.over.Load() && !last.disposable.Load() && now.Sub(*last.heard.Load()) < silence {
		return httpjson.Errorf(api.CodeConflict, "another step of this job is saving this key")
	}
	u.replaced = last != nil && last.digest == ""
	v.made++
	u.number = v.made
	u.heard.Store(&now)
	if len(v.uploads) >= maxUploads {
		maps.DeleteFunc(v.uploads, func(_ string, u *upload) bool { return u.over.Load() })
	}
	if len(v.uploads) >= maxUploads {
		var oldestKey string
		var oldestTime time.Time
		for k, existing := range v.uploads {
			if !existing.disposable.Load() {
				continue
			}
			var h time.Time
			if hp := existing.heard.Load(); hp != nil {
				h = *hp
			}
			if oldestKey == "" || h.Before(oldestTime) {
				oldestKey, oldestTime = k, h
			}
		}
		if oldestKey != "" {
			delete(v.uploads, oldestKey)
		}
	}
	if len(v.uploads) >= maxUploads {
		return httpjson.Errorf(api.CodeForbidden, "this job has %d unfinished cache uploads", maxUploads)
	}
	v.uploads[strconv.Itoa(u.number)] = u
	return nil
}

func (v *vm) forget(u *upload) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.uploads, strconv.Itoa(u.number))
}

// claim counts the blocks of all uploads, because each costs some memory. It
// returns false when there are too many.
func (v *vm) claim(n int) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.blocks+n > 2*maxBlocks {
		return false
	}
	v.blocks += n
	return true
}

// reserve asks the server whether an entry may be saved. A strict client is not told
// about a refusal, unless the entry exists already or is being saved.
func (c *Cache) reserve(ctx context.Context, j client, key, version string, size int64) (*upload, error) {
	u, last := j.newUpload(key, version, size), j.find(key, version)
	err := j.vm.add(u)
	if err == nil {
		last.over.Store(true)
		c.abort(context.WithoutCancel(ctx), last) // one that has just stopped still has its room
		err = c.allow(ctx, u, j.token)
	}
	if err == nil {
		return u, nil
	}
	if !httpjson.IsCode(err, api.CodeConflict) {
		c.lose(ctx, u, err)
		if u.strict {
			return u, nil
		}
	}
	j.vm.forget(u)
	c.abort(context.WithoutCancel(ctx), u) // a block can come before the answer: numbers are easy to guess
	return nil, err
}

func (c *Cache) allow(ctx context.Context, u *upload, token api.Secret) error {
	var out api.CacheReserveResponse
	err := c.ask(ctx, "reserve", api.CacheReserveRequest{Instance: u.vm.id, Kind: u.kind, RuntimeToken: token,
		Key: u.key, Version: u.version, Size: u.size}, &out)
	u.mu.Lock()
	defer u.mu.Unlock()
	u.reservation, u.max = out.Upload, out.MaxBytes
	switch {
	case err != nil:
		return err
	case u.closed:
		return errors.New("the VM ended before the server answered")
	}
	return u.fits(u.size)
}

// lose gives up on an upload. A strict client does not hear of it: what else it
// sends is thrown away, and the job's log says so at the end.
func (c *Cache) lose(ctx context.Context, u *upload, err error) {
	u.mu.Lock()
	known := u.lost || u.digest != ""
	u.lost = true
	u.mu.Unlock()
	if known {
		return
	}
	c.trouble(u.vm, "a cache entry will not be saved", err)
	if u.strict {
		u.vm.mu.Lock()
		u.vm.tell(entry{key: u.key, lost: reason(err)})
		u.vm.mu.Unlock()
	} else {
		u.over.Store(true)
	}
	c.abort(context.WithoutCancel(ctx), u)
}

// abort ends an upload and gives its reservation back, so that another job can save
// the entry.
func (c *Cache) abort(ctx context.Context, u *upload) {
	u.mu.Lock()
	reservation := u.reservation
	u.reservation = ""
	u.close()
	u.mu.Unlock()
	if reservation == "" {
		return
	}
	if err := c.ask(ctx, "abort", api.CacheAbortRequest{Instance: u.vm.id, Upload: reservation}, nil); err != nil {
		c.trouble(u.vm, "could not give a cache reservation back", err)
	}
}

// close lets go of the content, once no block is arriving any more. The caller
// holds the lock.
func (u *upload) close() {
	u.closed = true
	for _, b := range u.blocks {
		if b.release != nil {
			b.release()
			b.release = nil
		}
	}
	u.vm.claim(-len(u.blocks))
	u.blocks, u.order, u.taken = nil, nil, nil
	if u.busy > 0 {
		return
	}
	if u.w != nil {
		u.w.Abort() // which does nothing to a finished blob
		u.w = nil
	}
	if u.lost {
		u.disposable.Store(true)
	}
	u.vm.mu.Lock()
	defer u.vm.mu.Unlock()
	if u.vm.room[u.from] -= u.room; u.vm.room[u.from] == 0 {
		delete(u.vm.room, u.from)
	}
	u.room = 0
}

// expire marks an idle, unfinished upload closed so no concurrent request can
// start writing to it. Before the first block begins, startIdle applies so slow
// preparation (such as mkfs.erofs or BuildKit layer packing) is not interrupted
// by the shorter mid-upload silence timeout.
func (u *upload) expire(now time.Time, startIdle, idle time.Duration) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed || u.busy > 0 || u.digest != "" || u.over.Load() {
		return false
	}
	h := u.heard.Load()
	limit := idle
	if u.begun.IsZero() {
		limit = startIdle
	}
	if h == nil || now.Sub(*h) < limit {
		return false
	}
	u.closed = true
	return true
}

// reapStaleUploads closes and aborts uploads that have been idle past their
// applicable threshold, and marks idle lost/closed strict uploads over so they
// do not consume maxUploads slots indefinitely.
func (c *Cache) reapStaleUploads(ctx context.Context, now time.Time) {
	c.mu.Lock()
	if len(c.vms) == 0 {
		c.mu.Unlock()
		return
	}
	vms := make([]*vm, 0, len(c.vms))
	for _, v := range c.vms {
		vms = append(vms, v)
	}
	c.mu.Unlock()

	var stale []*upload
	for _, v := range vms {
		v.mu.Lock()
		for _, u := range v.uploads {
			if !u.over.Load() {
				stale = append(stale, u)
			}
		}
		v.mu.Unlock()
	}
	if len(stale) == 0 {
		return
	}
	idleErr := httpjson.Errorf(api.CodeBadRequest, "the upload was idle for too long")
	for _, u := range stale {
		if u.disposable.Load() {
			if h := u.heard.Load(); h != nil && now.Sub(*h) >= c.uploadIdle {
				u.over.Store(true)
			}
			continue
		}
		if !u.expire(now, c.uploadStartIdle, c.uploadIdle) {
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, serverTimeout)
		c.lose(rctx, u, idleErr)
		cancel()
		u.over.Store(true)
	}
}

// take runs receive, which stores a part of an upload. A refusal would fail the job of
// a strict client, so what it sends in vain is read all the same. When that does not
// work, as when the agent stops, the connection breaks off and the client tries again.
func (c *Cache) take(u *upload, body *incoming, receive func() error) error {
	body.heard = &u.heard
	err := receive()
	if err != nil && body.err == nil {
		c.lose(body.r.Context(), u, err)
		if u.strict {
			_, err = io.Copy(io.Discard, body)
		}
	}
	if err != nil && u.strict {
		panic(http.ErrAbortHandler)
	}
	return err
}

// whole takes an entry in one piece.
func (u *upload) whole(ctx context.Context, blobs *blob.Store, size int64, body io.Reader) error {
	u.mu.Lock()
	u.size = size
	u.mu.Unlock()
	if err := u.put(ctx, blobs, "", 0, size, body); err != nil {
		return err
	}
	u.inSequence()
	return nil
}

// put takes a block and writes it to its place: off, or what place makes of the ID
// if that is negative. Duplicate blocks with the same ID and size are received in
// full into a separate blob and replace the block only once complete, matching
// Azure's "last Put Block wins" semantics without mixing partial bytes.
func (u *upload) put(ctx context.Context, blobs *blob.Store, id string, off, size int64, body io.Reader) error {
	b, dup, err := u.place(ctx, blobs, id, off, size)
	if err != nil {
		return err
	}
	if dup {
		return u.putDuplicate(ctx, blobs, id, b, size, body)
	}
	defer func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		u.blockDone()
		if u.closed {
			u.close()
		}
	}()
	b.mu.Lock()
	defer b.mu.Unlock()
	buf := buffers.Get().(*[]byte)
	defer buffers.Put(buf)
	n, err := io.CopyBuffer(io.NewOffsetWriter(u.w, b.off+b.got), io.LimitReader(body, b.size-b.got), *buf)
	b.got += n
	if err == nil && b.got < b.size {
		err = io.ErrUnexpectedEOF
	}
	return err
}

func (u *upload) putDuplicate(ctx context.Context, blobs *blob.Store, id string, existing *block, size int64, body io.Reader) error {
	repW, err := blobs.Create(size)
	if err != nil {
		u.mu.Lock()
		u.releaseExtra(size)
		u.blockDone()
		if u.closed {
			u.close()
		}
		u.mu.Unlock()
		return err
	}
	defer repW.Abort()
	buf := buffers.Get().(*[]byte)
	n, readErr := io.CopyBuffer(repW, io.LimitReader(body, size), *buf)
	buffers.Put(buf)
	if readErr == nil && n < size {
		readErr = io.ErrUnexpectedEOF
	}
	var (
		st   api.BlobState
		rel  func()
		err2 error
	)
	if readErr == nil {
		u.mu.Lock()
		closed := u.closed
		u.mu.Unlock()
		if closed {
			readErr = httpjson.Errorf(api.CodeBadRequest, "this upload is over")
		}
	}
	if readErr == nil {
		st, err2 = repW.Commit(size)
		if err2 == nil {
			rel, err2 = blobs.PinLocal(context.WithoutCancel(ctx), st.Digest)
		}
	} else {
		err2 = readErr
	}
	var oldRel func()
	u.mu.Lock()
	u.releaseExtra(size)
	u.blockDone()
	switch {
	case err2 != nil:
		if u.closed {
			u.close()
		}
	case u.closed || u.blocks[id] != existing:
		if u.closed {
			u.close()
		}
		oldRel = rel
		err2 = httpjson.Errorf(api.CodeBadRequest, "this upload is over")
	default:
		oldRel = existing.release
		existing.digest = st.Digest
		existing.release = rel
	}
	u.mu.Unlock()
	if oldRel != nil {
		oldRel()
	}
	return err2
}

// blockDone is called with u.mu held after a block request finishes.
func (u *upload) blockDone() {
	u.busy--
	if u.busy == 0 && u.idle != nil {
		close(u.idle)
		u.idle = nil
	}
}

// place says where in the file a block goes. Blocks arrive in parallel, but nearly
// all clients number them and give all but the last the same size, so that the
// place follows from the number. Any other block goes behind what is there
// already, which is right for clients that send one after the other. store puts the
// rest in order.
func (u *upload) place(ctx context.Context, blobs *blob.Store, id string, off, size int64) (*block, bool, error) {
	now := time.Now()
	u.heard.Store(&now)
	u.mu.Lock()
	defer u.mu.Unlock()
	number, numbered := blockNumber(id)
	if off < 0 && numbered {
		u.measure(ctx, number, size)
	}
	if u.closed {
		return nil, false, httpjson.Errorf(api.CodeBadRequest, "this upload is over")
	}
	if b := u.blocks[id]; b != nil {
		if b.size != size {
			return nil, false, httpjson.Errorf(api.CodeBadRequest, "a block was repeated with another size")
		}
		if err := u.occupyExtra(blobs, size); err != nil {
			return nil, false, err
		}
		u.retried = true
		u.busy++
		return b, true, nil
	}
	if off < 0 {
		u.loose = u.loose || !numbered || u.taken[number] || size > u.unit
		if u.loose {
			off = u.end
		} else {
			off = number * u.unit
			u.taken[number] = true
		}
	}
	if off >= 0 && u.size > 0 && off+size > u.size {
		return nil, false, httpjson.Errorf(api.CodeBadRequest, "a chunk goes beyond the reserved %d bytes", u.size)
	}
	if err := u.fits(off + size); err != nil {
		return nil, false, err
	}
	if err := u.occupy(blobs, max(u.size, off+size)); err != nil {
		return nil, false, err
	}
	if err := u.begin(blobs); err != nil {
		return nil, false, err
	}
	if len(u.blocks) >= maxBlocks || !u.vm.claim(1) {
		return nil, false, httpjson.Errorf(api.CodeBadRequest, "it has more than %d blocks", maxBlocks)
	}
	b := &block{off: off, size: size}
	u.blocks[id] = b
	u.end = max(u.end, off+size)
	u.busy++
	return b, false, nil
}

func (u *upload) fits(size int64) error {
	if u.max > 0 && size > u.max {
		return httpjson.Errorf(api.CodeBadRequest, "it is larger than %s, the most that one entry may have", human(u.max))
	}
	return nil
}

// occupy counts what the unfinished uploads of a VM take on the disk. Other caches
// have to make room for them, and one byte is enough for that when it belongs to the
// end of a large entry. So together they get no more than the largest entry may have,
// or a quarter of the largest disk of those that new entries go to first. The caller
// holds the lock.
func (u *upload) roomLimit(blobs *blob.Store) int64 {
	most, tiers := u.max, blobs.Tiers()
	ssd := slices.ContainsFunc(tiers, func(t api.TierState) bool { return t.Kind == "ssd" })
	for _, t := range tiers {
		if t.Kind == "ssd" || !ssd {
			most = max(most, t.Capacity/4)
		}
	}
	return most
}

func (u *upload) occupy(blobs *blob.Store, room int64) error {
	if room <= u.room {
		return nil
	}
	most := u.roomLimit(blobs)
	u.vm.mu.Lock()
	defer u.vm.mu.Unlock()
	if room-u.room > most-u.vm.room[u.from] {
		return httpjson.Errorf(api.CodeForbidden, "this job saves too much at the same time")
	}
	u.vm.room[u.from] += room - u.room
	u.room = room
	return nil
}

func (u *upload) occupyExtra(blobs *blob.Store, size int64) error {
	most := u.roomLimit(blobs)
	u.vm.mu.Lock()
	defer u.vm.mu.Unlock()
	if size > most-u.vm.extra[u.from] {
		return httpjson.Errorf(api.CodeForbidden, "this job saves too much at the same time")
	}
	u.vm.extra[u.from] += size
	return nil
}

func (u *upload) releaseExtra(size int64) {
	u.vm.mu.Lock()
	defer u.vm.mu.Unlock()
	if u.vm.extra[u.from] -= size; u.vm.extra[u.from] == 0 {
		delete(u.vm.extra, u.from)
	}
}

// begin makes sure that there is a file. The caller holds the lock.
func (u *upload) begin(blobs *blob.Store) (err error) {
	if u.w == nil {
		u.begun = time.Now()
		u.w, err = blobs.Create(u.size)
	}
	return err
}

// measure finds out the size of all blocks but the last. The first block has it,
// and so has the larger one of any two. Somebody who comes alone waits for the
// second without having read its content.
func (u *upload) measure(ctx context.Context, number, size int64) {
	switch {
	case u.unit > 0 || u.loose || u.closed:
		return
	case number == 0:
		u.unit = size
	case u.lone.size > 0 && u.lone.number != number:
		u.unit = max(size, u.lone.size)
	default:
		u.lone.number, u.lone.size = number, size
		u.mu.Unlock()
		select {
		case <-u.measured:
		case <-time.After(loneWait):
		case <-ctx.Done():
		}
		u.mu.Lock()
		u.loose = u.loose || u.unit == 0
		return
	}
	close(u.measured)
}

// sorted returns all blocks as they lie in the file. The caller holds the lock.
func (u *upload) sorted() []*block {
	return slices.SortedFunc(maps.Values(u.blocks), func(a, b *block) int { return cmp.Compare(a.off, b.off) })
}

// inSequence makes the entry consist of all blocks as they lie in the file, unless
// they overlap or leave gaps.
func (u *upload) inSequence() {
	u.mu.Lock()
	defer u.mu.Unlock()
	var end int64
	blocks := u.sorted()
	for _, b := range blocks {
		if b.off != end {
			return
		}
		end += b.size
	}
	u.order = append([]*block{}, blocks...) // not nil, even if the entry is empty
}

// finish makes an entry of an upload, for all jobs that may see it. It can be
// repeated.
func (c *Cache) finish(ctx context.Context, u *upload, size int64) (entryID int64, err error) {
	return c.finishUpload(ctx, u, size, false)
}

// finishByKey is like finish for v2 FinalizeCacheEntryUpload, which carries no
// upload ID. When a re-reserved upload replaced an earlier unfinalized upload,
// an incompatible Finalize leaves the newer upload open so it can still complete.
func (c *Cache) finishByKey(ctx context.Context, u *upload, size int64) (entryID int64, err error) {
	return c.finishUpload(ctx, u, size, true)
}

func (c *Cache) finishUpload(ctx context.Context, u *upload, size int64, byKey bool) (entryID int64, err error) {
	entryID, keep, err := c.commit(ctx, u, size, byKey)
	if !keep {
		u.over.Store(true)
	}
	if err != nil && !keep {
		c.lose(ctx, u, err)
	}
	if u.strict {
		return entryID, nil
	}
	return entryID, err
}

func (c *Cache) commit(ctx context.Context, u *upload, size int64, byKey bool) (entryID int64, keep bool, err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	// A successful retry may beat the original, disconnected request
	// through the server. Let outstanding writers wind down before store
	// checks completeness. Never wait indefinitely for a stalled client.
	if u.retried && u.busy > 0 && u.order != nil && !u.closed {
		if u.idle == nil {
			u.idle = make(chan struct{})
		}
		idle := u.idle
		u.mu.Unlock()
		select {
		case <-idle:
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
		u.mu.Lock()
	}
	if u.digest != "" {
		return u.entry, false, nil
	}
	b, keep, err := u.store(c.o.Blobs, size, byKey)
	if err != nil {
		return 0, keep, err
	}
	in := api.CacheCommitRequest{Instance: u.vm.id, Upload: u.reservation, Digest: b.Digest, Size: b.Size}
	var out api.CacheCommitResponse
	for end := time.Now().Add(c.commitFor); ; {
		err := c.ask(ctx, "commit", in, &out)
		if err == nil {
			break
		}
		if httpjson.Decided(err) || time.Now().After(end) {
			return 0, false, err
		}
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return 0, false, err
		}
	}
	u.digest, u.entry, u.reservation = b.Digest, out.EntryID, ""
	u.vm.mu.Lock()
	defer u.vm.mu.Unlock()
	u.vm.tell(entry{key: u.key, size: b.Size, took: time.Since(u.begun)})
	return u.entry, false, nil
}

// reason is what a job may know about a failure.
func reason(err error) string {
	var e *api.Error
	switch {
	case errors.As(err, &e):
		return e.Message
	case errors.Is(err, blob.ErrFull):
		return "the machine has no room for it"
	case errors.Is(err, context.DeadlineExceeded):
		return "the Runherd server did not answer in time"
	case errors.As(err, new(*url.Error)):
		return "the Runherd server cannot be reached"
	}
	return "the log of the Runherd agent has the reason"
}

// store makes a blob of the blocks. The caller holds the lock.
func (u *upload) store(blobs *blob.Store, size int64, byKey bool) (api.BlobState, bool, error) {
	keepIfReplaced := byKey && u.replaced
	fail := func(keep bool, err error) (api.BlobState, bool, error) {
		if !keep {
			u.close()
		}
		return api.BlobState{}, keep, err
	}
	if u.closed {
		return fail(false, httpjson.Errorf(api.CodeBadRequest, "it was not uploaded completely"))
	}
	if u.order == nil || u.busy > 0 {
		return fail(keepIfReplaced, httpjson.Errorf(api.CodeBadRequest, "it was not uploaded completely"))
	}
	if err := u.begin(blobs); err != nil {
		return fail(false, err)
	}
	var total int64
	inPlace := len(u.order) == len(u.blocks)
	for _, b := range u.order {
		if !b.complete() {
			return fail(keepIfReplaced, httpjson.Errorf(api.CodeBadRequest, "it was not uploaded completely"))
		}
		inPlace = inPlace && b.digest == "" && b.off == total
		total += b.size
	}
	if err := u.fits(total); err != nil {
		return fail(false, err) // a list can name a block many times
	}
	if u.size > 0 && size != u.size {
		return fail(keepIfReplaced, httpjson.Errorf(api.CodeBadRequest, "%d bytes were reserved but %d finalized", u.size, size))
	}
	if total != size {
		return fail(keepIfReplaced, httpjson.Errorf(api.CodeBadRequest, "%d bytes were announced but %d uploaded", size, total))
	}
	defer u.close()
	if inPlace {
		st, err := u.w.Commit(total)
		return st, false, err
	}
	if err := u.occupy(blobs, total); err != nil {
		return api.BlobState{}, false, err // a list that names a small block often makes a large entry
	}
	st, err := u.assemble(blobs, total)
	return st, false, err
}

// assemble copies the blocks into the right order. What has been written can only
// be read as a blob, and a blob has no holes. The server has that first blob
// deleted later, because no entry refers to it; doing so here could hit another
// entry with the same content.
func (u *upload) assemble(blobs *blob.Store, total int64) (api.BlobState, error) {
	var first *blob.File
	if slices.ContainsFunc(u.order, func(b *block) bool { return b.digest == "" }) {
		var end int64
		for _, b := range u.sorted() {
			if err := errors.Join(u.zero(end, b.off), u.zero(b.off+b.got, b.off+b.size)); err != nil {
				return api.BlobState{}, err
			}
			end = b.off + b.size
		}
		st, err := u.w.Commit(end)
		if err != nil {
			return api.BlobState{}, err
		}
		first, err = blobs.Open(st.Digest)
		if err != nil {
			return api.BlobState{}, err
		}
		defer first.Close()
	}
	var opened map[string]*blob.File
	defer func() {
		for _, f := range opened {
			_ = f.Close()
		}
	}()
	w, err := blobs.Create(total)
	if err != nil {
		return api.BlobState{}, err
	}
	defer w.Abort()
	buf := buffers.Get().(*[]byte)
	defer buffers.Put(buf)
	for _, b := range u.order {
		src, off := first, b.off
		if b.digest != "" {
			if opened == nil {
				opened = map[string]*blob.File{}
			}
			f := opened[b.digest]
			if f == nil {
				f, err = blobs.OpenDirect(b.digest)
				if err != nil {
					return api.BlobState{}, err
				}
				opened[b.digest] = f
			}
			src, off = f, 0
		}
		if _, err := io.CopyBuffer(w, io.NewSectionReader(src, off, b.size), *buf); err != nil {
			return api.BlobState{}, err
		}
	}
	return w.Commit(total)
}

func (u *upload) zero(from, to int64) error {
	_, err := io.CopyN(io.NewOffsetWriter(u.w, from), zeros{}, max(to-from, 0))
	return err
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }
