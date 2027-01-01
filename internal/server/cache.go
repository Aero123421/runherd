package server

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/cacheindex"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/store"
)

// cachePart is the cache index as machines see it. They have the bytes and talk
// to the jobs; the index knows which entry has which bytes, and decides who may
// read and write it. The rules for that are in cache_access.go.
type cachePart struct {
	tokens cacheindex.Tokens
	s3     cacheindex.S3Key
	// patience is how long a job that saves something waits for GitHub's message
	// that it has started. Everything else waits for a fifth of that.
	patience time.Duration
	now      func() time.Time
	// warned holds what is in the log already, see cacheWarn.
	warned sync.Map
	// replicas holds the latest desired background replica plan per agent ID.
	replicas atomic.Pointer[map[string][]api.ReplicaSpec]

	mu sync.Mutex
	// sticky keeps assigned replica targets stable for replicaStickyFor.
	sticky map[string]replicaAssignment
	// counts is kept for compatibility with tests that initialize cachePart directly.
	counts map[string]store.CacheCount
	// dayCounts are the lookups that the database does not know of yet, by UTC day
	// and repository.
	dayCounts map[string]map[string]store.CacheCount
	swarm     swarmTracker
}

const (
	// cacheS3 is where the key pair for gitlab-runner is kept, sealed.
	cacheS3 = "cache/s3"
	// cacheUnused is how long bytes stay that no entry refers to.
	cacheUnused = time.Hour
	// cacheEntries is how many entries a repository can keep. The limit people
	// meet is cache.max_size_per_repo; this one is for floods of tiny ones.
	cacheEntries = 100_000
)

func (p *cachePart) open(ctx context.Context, s *Server) error {
	p.tokens.HTTP, p.patience, p.now = s.http, 10*time.Second, time.Now
	p.counts, p.dayCounts = map[string]store.CacheCount{}, map[string]map[string]store.CacheCount{}
	sealed, err := s.db.Get(ctx, cacheS3)
	if errors.Is(err, store.ErrNotFound) {
		p.s3 = cacheindex.S3Key{ID: id.New("runherd"), Secret: id.Secret()}
		plain, err := json.Marshal(p.s3)
		if err != nil {
			return err
		}
		if sealed, err = s.box.Seal(cacheS3, plain); err != nil {
			return err
		}
		return s.db.Set(ctx, cacheS3, sealed)
	}
	if err != nil {
		return err
	}
	plain, err := s.box.Open(cacheS3, sealed)
	if err != nil {
		return err
	}
	return json.Unmarshal(plain, &p.s3)
}

func (p *cachePart) routes(s *Server, mux *http.ServeMux) {
	mux.Handle("POST /agent/v1/cache/lookup", s.forLeadAgents(s.cacheLookup))
	mux.Handle("POST /agent/v1/cache/reserve", s.forLeadAgents(s.cacheReserve))
	mux.Handle("POST /agent/v1/cache/commit", s.forLeadAgents(s.cacheCommit))
	mux.Handle("POST /agent/v1/cache/abort", s.forLeadAgents(s.cacheAbort))
	mux.Handle("POST /agent/v1/cache/object", s.forLeadAgents(s.cacheObject))
	mux.Handle("POST /agent/v1/cache/inventory", s.forLeadAgents(s.cacheInventory))
	mux.Handle("POST "+api.PeerCheckPath, s.forLeadAgents(s.cachePeer))
	mux.Handle("GET /api/v1/gitlab/cache", s.allow(api.RoleAdmin, s.cacheGitLab))
}

func (p *cachePart) run(ctx context.Context, s *Server) error {
	// Apply changed repository limits soon after a restart, ahead of the
	// heavier job history cleanup that starts after at least a minute.
	firstClean := 2*time.Second + rand.N(3*time.Second)
	var wg sync.WaitGroup
	wg.Go(func() { p.runReplicas(ctx, s, replicaPlanEvery) })
	defer wg.Wait()
	return p.runWithSchedule(ctx, s, time.Minute, time.Hour, firstClean)
}

func (p *cachePart) runWithSchedule(ctx context.Context, s *Server, statsEvery, cleanEvery, firstClean time.Duration) error {
	flush := func() error {
		last, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		p.write(last, s)
		return nil
	}
	minute := time.NewTicker(statsEvery)
	defer minute.Stop()
	clean := time.NewTimer(firstClean)
	defer clean.Stop()
	first := true
	for {
		if ctx.Err() != nil {
			return flush()
		}
		select {
		case <-minute.C:
			p.write(ctx, s)
		case <-clean.C:
			if ctx.Err() != nil {
				return flush()
			}
			if !first {
				p.warned.Clear()
			}
			first = false
			clean.Reset(cleanEvery)
			p.clean(ctx, s)
		case <-ctx.Done():
			return flush()
		}
	}
}

// clean drops what is old or too much. A failure only means that it stays a little
// longer.
func (p *cachePart) clean(ctx context.Context, s *Server) {
	// The time of the last use can be an hour too old, see store.UseCache.
	before := time.Now().Add(-s.cfg.Cache.Retention.D() - time.Hour)
	n, err := s.db.ExpireCache(ctx, before, int64(s.cfg.Cache.MaxSizePerRepo), cacheEntries)
	if err != nil && ctx.Err() == nil {
		s.log.Error("could not clean up the cache", "error", err)
	} else if n > 0 {
		s.log.Info("cleaned up the cache", "entries", n)
	}
}

func (p *cachePart) utcDay() string {
	now := p.now
	if now == nil {
		now = time.Now
	}
	return now().UTC().Format(time.DateOnly)
}

// count adds to the statistics for the current UTC day.
func (p *cachePart) count(repo string, hits, misses int64) {
	day := p.utcDay()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.addCount(day, repo, hits, misses)
}

func (p *cachePart) addCount(day, repo string, hits, misses int64) {
	if p.dayCounts == nil {
		p.dayCounts = map[string]map[string]store.CacheCount{}
	}
	repos := p.dayCounts[day]
	if repos == nil {
		repos = map[string]store.CacheCount{}
		p.dayCounts[day] = repos
	}
	n := repos[repo]
	repos[repo] = store.CacheCount{Hits: n.Hits + hits, Misses: n.Misses + misses}
}

// write moves the statistics to the database. Not for each lookup: a build can make
// thousands of them, and each would wait for the disk.
func (p *cachePart) write(ctx context.Context, s *Server) {
	p.mu.Lock()
	counts := p.dayCounts
	p.dayCounts = map[string]map[string]store.CacheCount{}
	p.mu.Unlock()
	if len(counts) == 0 {
		return
	}
	if err := s.db.CountCacheByDay(ctx, counts); err != nil {
		s.log.Warn("could not write the statistics of the cache", "error", err)
		p.mu.Lock()
		for day, repos := range counts {
			for repo, n := range repos {
				p.addCount(day, repo, n.Hits, n.Misses)
			}
		}
		p.mu.Unlock()
	}
}

func (s *Server) cacheLookup(r *http.Request, a *store.Agent) (any, error) {
	var in api.CacheLookupRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	var out api.CacheLookupResponse
	if in.VerifyOnly {
		if s.cfg.Cache.Disabled {
			return nil, httpjson.Errorf(api.CodeForbidden, "the cache is turned off on this server")
		}
		if in.Kind != api.CacheVolume {
			return nil, httpjson.Errorf(api.CodeBadRequest, "verify_only is only supported for the volume cache")
		}
		ctx := r.Context()
		if _, err := s.cacheIdentify(ctx, a, in.Instance, in.RuntimeToken); err != nil {
			return nil, err
		}
		if err := s.db.CheckLead(ctx); err != nil {
			return nil, err
		}
		out.Verified = true
		return out, nil
	}
	if s.cfg.Cache.Disabled {
		return out, nil
	}
	if err := cacheNames(in.Kind, in.Version, in.Keys...); err != nil {
		return nil, err
	}
	ctx := r.Context()
	j, err := s.cacheIdentify(ctx, a, in.Instance, in.RuntimeToken)
	if err != nil {
		return nil, err
	}
	machines := sync.OnceValue(s.fleet.Machines) // only needed when there is an entry
	local := false
	e, err := s.cacheFind(ctx, j, &in, func(digest string) (err error) {
		out.Sources, local, err = s.cacheSources(ctx, machines(), a, digest)
		return err
	})
	switch {
	case err == nil:
		out.Entry = e
		if local {
			s.fleet.NoteCache(in.Instance, a.ID)
		} else if !in.LookupOnly && e.Size >= minSwarmBlobSize && peerBlobURL(a.Facts.PeerURL, e.Digest) != "" {
			now := s.cache.now
			if now == nil {
				now = time.Now
			}
			ts := now()
			ms := machines()
			exclude := make(map[string]bool, len(out.Sources))
			for _, src := range out.Sources {
				exclude[src.Agent] = true
			}
			out.Sources = append(out.Sources, s.cache.swarm.leechers(e.Digest, a.ID, a.Facts.PeerURL, ms, exclude, maxSwarmLeechers, ts)...)
			s.cache.swarm.record(e.Digest, a.ID, ts)
		}
		if !in.LookupOnly {
			s.cache.count(j.Report.Repository, 1, 0)
		}
	case errors.Is(err, store.ErrNotFound):
		if !in.LookupOnly {
			s.cache.count(j.Report.Repository, 0, 1)
		}
	default:
		return nil, err
	}
	if err := s.db.CheckLead(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) cacheReserve(r *http.Request, a *store.Agent) (any, error) {
	var in api.CacheReserveRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	if err := s.cacheAccepts(in.Size); err != nil {
		return nil, err
	}
	if err := cacheNames(in.Kind, in.Version, in.Key); err != nil {
		return nil, err
	}
	ctx := r.Context()
	j, err := s.cacheIdentify(ctx, a, in.Instance, in.RuntimeToken)
	if err != nil {
		return nil, err
	}
	ref, shared, err := s.cacheWritable(ctx, j)
	if err != nil {
		return nil, err
	}
	u := &store.CacheUpload{
		ID: id.New("upl"), Agent: a.ID, Instance: j.ID, RepoID: j.repoID, Shared: shared,
		Entry: api.CacheEntry{Kind: in.Kind, Repo: j.Report.Repository, Scope: ref, Key: in.Key, Version: in.Version},
	}
	// Saved entries do not change. One that no machine can deliver is no use to
	// anybody, though, and would block its key for as long as a machine is away.
	e, err := s.db.CacheEntry(ctx, in.Kind, store.CacheScope{RepoID: j.repoID, Ref: ref}, in.Key, in.Version)
	if err == nil {
		if _, _, err = s.cacheSources(ctx, s.fleet.Machines(), a, e.Digest); errors.Is(err, store.ErrNotFound) {
			u.Lost = e.Digest
		}
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if err := s.cacheOpenUpload(ctx, u); err != nil {
		return nil, err
	}
	return api.CacheReserveResponse{Upload: u.ID, MaxBytes: int64(s.cfg.Cache.MaxEntrySize)}, nil
}

// cacheAccepts refuses what cannot be saved for anybody. A size of 0 may also
// mean that it is not known yet.
func (s *Server) cacheAccepts(size int64) error {
	switch limit := int64(s.cfg.Cache.MaxEntrySize); {
	case s.cfg.Cache.Disabled:
		return httpjson.Errorf(api.CodeForbidden, "the cache is turned off on this server")
	case size < 0:
		return httpjson.Errorf(api.CodeBadRequest, "the size is negative")
	case size > limit:
		return httpjson.Errorf(api.CodeForbidden, "it has %d bytes, this server takes up to %d (cache.max_entry_size)", size, limit)
	}
	return nil
}

func (s *Server) cacheOpenUpload(ctx context.Context, u *store.CacheUpload) error {
	// It ends with its VM. This is for those that have none.
	u.Until = time.Now().Add(s.cfg.Jobs.MaxDuration.D())
	err := s.db.ReserveCache(ctx, u)
	switch {
	case errors.Is(err, store.ErrExists):
		return httpjson.Errorf(api.CodeConflict, "this key is saved already, or another job is saving it right now")
	case errors.Is(err, store.ErrUploads):
		return httpjson.Errorf(api.CodeForbidden, "too many caches are being saved at the same time")
	}
	return err
}

func (s *Server) cacheCommit(r *http.Request, a *store.Agent) (any, error) {
	var in api.CacheCommitRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	if err := s.cacheAccepts(in.Size); err != nil {
		return nil, err
	}
	if !cacheDigest.MatchString(in.Digest) {
		return nil, httpjson.Errorf(api.CodeBadRequest, "the digest is not valid")
	}
	e, err := s.db.CommitCache(r.Context(), in.Upload, in.Instance, a.ID, in.Digest, in.Size)
	if errors.Is(err, store.ErrNotFound) {
		return nil, httpjson.Errorf(api.CodeNotFound, "there is no such upload, or it is over")
	}
	if err != nil {
		return nil, err
	}
	if e.Kind == api.CacheActions || e.Kind == api.CacheVolume {
		s.fleet.NoteCache(in.Instance, a.ID)
	}
	return api.CacheCommitResponse{EntryID: e.ID}, nil
}

func (s *Server) cacheAbort(r *http.Request, a *store.Agent) (any, error) {
	var in api.CacheAbortRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	return nil, s.db.AbortCache(r.Context(), in.Upload, in.Instance, a.ID)
}

// cacheObject answers for the S3 store of gitlab-runner. Its presigned addresses
// are the proof: only GitLab's runner has the key, and it signs one object for
// one job.
func (s *Server) cacheObject(r *http.Request, a *store.Agent) (any, error) {
	var in api.ObjectRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	if err := s.cache.s3.Verify(&in, time.Now()); err != nil {
		return nil, httpjson.Errorf(api.CodeForbidden, "%v", err)
	}
	project, key, err := cacheindex.Object(in.Path)
	if err != nil {
		return nil, httpjson.Errorf(api.CodeBadRequest, "%v", err)
	}
	ctx := r.Context()
	switch in.Method {
	case http.MethodGet, http.MethodHead:
		return s.cacheObjectGet(ctx, a, &in, project, key)
	case http.MethodPut:
		return s.cacheObjectPut(ctx, a, &in, project, key)
	}
	return nil, httpjson.Errorf(api.CodeBadRequest, "objects can be read and written, and nothing else")
}

func (s *Server) cacheObjectGet(ctx context.Context, a *store.Agent, in *api.ObjectRequest, project, key string) (any, error) {
	var out api.ObjectResponse
	if s.cfg.Cache.Disabled {
		return out, nil
	}
	e, err := s.db.CacheEntry(ctx, api.CacheObject, store.CacheScope{RepoID: project}, key, "")
	local := false
	var ms []api.Machine
	if err == nil {
		ms = s.fleet.Machines()
		out.Sources, local, err = s.cacheSources(ctx, ms, a, e.Digest)
	}
	if err == nil {
		out.Entry = e
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	// gitlab-runner may ask with HEAD first, then for one byte, and fetch a large
	// object in pieces. Every download has one request for its beginning.
	part := strings.ToLower(strings.TrimSpace(in.Header["range"]))
	if in.Method == http.MethodHead || part == "bytes=0-0" {
		if err := s.db.CheckLead(ctx); err != nil {
			return nil, err
		}
		return out, nil
	}
	if part != "" && !strings.HasPrefix(part, "bytes=0-") {
		// Record use on continuation/non-zero-start GETs so an unsigned Range
		// header cannot skip UseCache retention updates.
		if out.Entry != nil {
			return out, s.db.UseCache(ctx, e)
		}
		if err := s.db.CheckLead(ctx); err != nil {
			return nil, err
		}
		return out, nil
	}
	if out.Entry == nil {
		if err := s.db.CheckLead(ctx); err != nil {
			return nil, err
		}
		s.cache.count(project, 0, 1)
		return out, nil
	}
	if !local && e.Size >= minSwarmBlobSize && peerBlobURL(a.Facts.PeerURL, e.Digest) != "" {
		now := s.cache.now
		if now == nil {
			now = time.Now
		}
		ts := now()
		exclude := make(map[string]bool, len(out.Sources))
		for _, src := range out.Sources {
			exclude[src.Agent] = true
		}
		out.Sources = append(out.Sources, s.cache.swarm.leechers(e.Digest, a.ID, a.Facts.PeerURL, ms, exclude, maxSwarmLeechers, ts)...)
		s.cache.swarm.record(e.Digest, a.ID, ts)
	}
	s.cache.count(project, 1, 0)
	return out, s.db.UseCache(ctx, e)
}

func (s *Server) cacheObjectPut(ctx context.Context, a *store.Agent, in *api.ObjectRequest, project, key string) (any, error) {
	if err := s.cacheAccepts(0); err != nil {
		return nil, err
	}
	meta, err := cacheindex.Meta(in)
	if err != nil {
		return nil, httpjson.Errorf(api.CodeBadRequest, "%v", err)
	}
	u := &store.CacheUpload{
		ID: id.New("upl"), Agent: a.ID, Instance: in.Instance, RepoID: project, Replace: true,
		Entry: api.CacheEntry{Kind: api.CacheObject, Repo: project, Key: key, Meta: meta},
	}
	if err := s.cacheOpenUpload(ctx, u); err != nil {
		return nil, err
	}
	return api.ObjectResponse{Upload: u.ID, MaxBytes: int64(s.cfg.Cache.MaxEntrySize)}, nil
}

// cacheInventory notes what a machine has and tells it what nobody needs.
func (s *Server) cacheInventory(r *http.Request, a *store.Agent) (any, error) {
	var in api.InventoryRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	for _, b := range in.Blobs {
		if !cacheDigest.MatchString(b.Digest) || b.Size < 0 || b.Tier != "ssd" && b.Tier != "hdd" {
			return nil, httpjson.Errorf(api.CodeBadRequest, "the blob %q is not described correctly", b.Digest)
		}
	}
	for _, d := range in.Removed {
		if !cacheDigest.MatchString(d) {
			return nil, httpjson.Errorf(api.CodeBadRequest, "%q is not a digest", d)
		}
	}
	ctx := r.Context()
	if err := s.db.PutInventory(ctx, a.ID, in); err != nil {
		return nil, err
	}
	httpjson.Applied(ctx)
	unused, err := s.db.UnusedBlobs(ctx, a.ID, time.Now().Add(-cacheUnused))
	if err != nil {
		return nil, err
	}
	// Images are kept in the same stores, and no entry refers to them.
	images := s.images.digests()
	return api.InventoryResponse{Delete: slices.DeleteFunc(unused, func(d string) bool { return slices.Contains(images, d) })}, nil
}

// cachePeer reports whether another machine's TLS identity matches a currently
// enrolled agent and its current or previous recorded certificate serial. It
// does not mutate the peer's record and remains available when the job cache is
// disabled so image transfers keep working.
func (s *Server) cachePeer(r *http.Request, _ *store.Agent) (any, error) {
	var in api.PeerCheckRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	if in.AgentID == "" || in.CertSerial == "" {
		return nil, httpjson.Errorf(api.CodeBadRequest, "the peer identity is incomplete")
	}
	ctx := r.Context()
	if err := s.db.CheckLead(ctx); err != nil {
		return nil, err
	}
	peer, err := s.db.Agent(ctx, in.AgentID)
	if !errors.Is(err, store.ErrNotLeader) {
		if errors.Is(context.Cause(ctx), api.ErrNotLeader) {
			return nil, store.ErrNotLeader
		}
		if leadErr := s.db.CheckLead(ctx); leadErr != nil {
			if errors.Is(leadErr, store.ErrNotLeader) || err == nil || errors.Is(err, store.ErrNotFound) {
				return nil, leadErr
			}
		}
	}
	if errors.Is(err, store.ErrNotFound) {
		return api.PeerCheckResponse{Allowed: false}, nil
	}
	if err != nil {
		return nil, err
	}
	allowed := in.CertSerial == peer.CertSerial || (peer.PrevSerial != "" && in.CertSerial == peer.PrevSerial)
	return api.PeerCheckResponse{Allowed: allowed}, nil
}

// cacheGitLab tells an administrator what to write into gitlab-runner's
// configuration.
func (s *Server) cacheGitLab(r *http.Request, who auth.Identity) (any, error) {
	if err := s.audit(r.Context(), who, "gitlab.cache.show", "", nil); err != nil {
		return nil, err
	}
	return api.GitLabCacheResponse{
		ServerAddress: net.JoinHostPort(api.CacheHost, strconv.Itoa(api.GuestPort)),
		Bucket:        cacheindex.Bucket,
		Region:        "us-east-1", // means nothing here, but clients want one
		AccessKey:     s.cache.s3.ID, SecretKey: api.Secret(s.cache.s3.Secret),
	}, nil
}

// cacheSources returns the other machines that can deliver a blob right now, SSDs
// first, and whether the asking machine already holds it. It fails with
// ErrNotFound when there are none and the asking machine does not have the blob
// either.
func (s *Server) cacheSources(ctx context.Context, machines []api.Machine, a *store.Agent, digest string) ([]api.BlobSource, bool, error) {
	holders, err := s.db.BlobHolders(ctx, digest)
	if err != nil {
		return nil, false, err
	}
	return cacheReachable(machines, holders, a.ID, digest)
}

// Images and job caches use the same peer endpoint. A holder can still have
// a local copy when it has no address for other machines to use.
func cacheReachable(machines []api.Machine, holders []store.BlobHolder, asking, digest string) ([]api.BlobSource, bool, error) {
	byID := map[string]api.Machine{}
	var askingPeerURL string
	for _, m := range machines {
		if m.ID == asking {
			askingPeerURL = m.Facts.PeerURL
		}
		if m.Online {
			byID[m.ID] = m
		}
	}
	var out []api.BlobSource
	has := false
	for _, h := range holders {
		if h.Agent == asking {
			has = true
		} else if m, ok := byID[h.Agent]; ok {
			if u := peerBlobURL(m.Facts.PeerURL, digest); u != "" {
				src := api.BlobSource{Agent: h.Agent, URL: u, Tier: h.Tier}
				enrichBlobSource(&src, askingPeerURL, m)
				out = append(out, src)
			}
		}
	}
	if !has && out == nil {
		return nil, false, store.ErrNotFound
	}
	sortBlobSources(out)
	return out, has, nil
}

// cacheWarn logs what a job can cause as often as it likes, but for each VM only
// once an hour.
func (s *Server) cacheWarn(instance, text string, args ...any) {
	if _, again := s.cache.warned.LoadOrStore([2]string{instance, text}, true); !again {
		s.log.Warn(text, append(args, "instance", instance)...)
	}
}

var cacheDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// cacheNames checks what a job made up. GitHub's own client sends up to 10 keys
// of 512 characters. Control characters would end up in people's terminals.
func cacheNames(kind api.CacheKind, version string, keys ...string) error {
	if kind != api.CacheActions && kind != api.CacheVolume {
		return httpjson.Errorf(api.CodeBadRequest, "there is no cache of the kind %q", kind)
	}
	if len(keys) == 0 || len(keys) > 10 {
		return httpjson.Errorf(api.CodeBadRequest, "a cache is looked up by 1 to 10 keys")
	}
	for _, name := range slices.Concat(keys, []string{version}) {
		if name == "" || len(name) > 1024 || strings.ContainsFunc(name, unicode.IsControl) {
			return httpjson.Errorf(api.CodeBadRequest, "a key or version is empty, longer than 1024 bytes, or has control characters")
		}
	}
	return nil
}
