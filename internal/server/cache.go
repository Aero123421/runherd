package server

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"runherd/internal/api"
	"runherd/internal/auth"
	"runherd/internal/cacheindex"
	"runherd/internal/httpjson"
	"runherd/internal/id"
	"runherd/internal/store"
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
	// warned holds what is in the log already, see cacheWarn.
	warned sync.Map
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
	p.tokens.HTTP, p.patience = s.http, 10*time.Second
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
	mux.Handle("POST /agent/v1/cache/lookup", s.forAgents(s.cacheLookup))
	mux.Handle("POST /agent/v1/cache/reserve", s.forAgents(s.cacheReserve))
	mux.Handle("POST /agent/v1/cache/commit", s.forAgents(s.cacheCommit))
	mux.Handle("POST /agent/v1/cache/abort", s.forAgents(s.cacheAbort))
	mux.Handle("POST /agent/v1/cache/object", s.forAgents(s.cacheObject))
	mux.Handle("POST /agent/v1/cache/inventory", s.forAgents(s.cacheInventory))
	mux.Handle("GET /api/v1/gitlab/cache", s.allow(api.RoleAdmin, s.cacheGitLab))
}

// run cleans up every hour. A failure only means that old entries stay a little
// longer.
func (p *cachePart) run(ctx context.Context, s *Server) error {
	for t := time.NewTicker(time.Hour); ; {
		n, err := s.db.ExpireCache(ctx, time.Now().Add(-s.cfg.Cache.Retention.D()), int64(s.cfg.Cache.MaxSizePerRepo), cacheEntries)
		if err != nil && ctx.Err() == nil {
			s.log.Error("could not clean up the cache", "error", err)
		} else if n > 0 {
			s.log.Info("cleaned up the cache", "entries", n)
		}
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
			p.warned.Clear()
		}
	}
}

func (s *Server) cacheLookup(r *http.Request, a *store.Agent) (any, error) {
	var in api.CacheLookupRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	var out api.CacheLookupResponse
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
	e, err := s.cacheFind(ctx, j, &in)
	if err == nil {
		out.Sources, err = s.cacheSources(ctx, a, e.Digest)
	}
	if err == nil {
		out.Entry = e
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	s.cacheCount(ctx, j.Report.Repository, out.Entry != nil)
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
		if _, err = s.cacheSources(ctx, a, e.Digest); errors.Is(err, store.ErrNotFound) {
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
	if err == nil {
		out.Sources, err = s.cacheSources(ctx, a, e.Digest)
	}
	if err == nil {
		out.Entry = e
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	// gitlab-runner may ask with HEAD first, then for one byte, and fetch a large
	// object in pieces. Every download has one request for its beginning.
	part := in.Header["range"]
	if in.Method == http.MethodHead || part == "bytes=0-0" || part != "" && !strings.HasPrefix(part, "bytes=0-") {
		return out, nil
	}
	s.cacheCount(ctx, project, out.Entry != nil)
	if out.Entry == nil {
		return out, nil
	}
	return out, s.db.UseCache(ctx, e.ID)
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
	if err := s.db.PutInventory(ctx, a.ID, in.Full, in.Blobs, in.Removed); err != nil {
		return nil, err
	}
	unused, err := s.db.UnusedBlobs(ctx, a.ID, time.Now().Add(-cacheUnused))
	if err != nil {
		return nil, err
	}
	// Images are kept in the same stores, and no entry refers to them.
	images := s.images.digests()
	return api.InventoryResponse{Delete: slices.DeleteFunc(unused, func(d string) bool { return slices.Contains(images, d) })}, nil
}

// cacheGitLab tells an administrator what to write into gitlab-runner's
// configuration.
func (s *Server) cacheGitLab(r *http.Request, who auth.Identity) (any, error) {
	if !who.Can(api.RoleAdmin) {
		return nil, httpjson.Errorf(api.CodeForbidden, "the cache for GitLab belongs to no single account, and you are limited to some")
	}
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
// first. It fails with ErrNotFound when there are none and the asking machine
// does not have the blob either.
func (s *Server) cacheSources(ctx context.Context, a *store.Agent, digest string) ([]api.BlobSource, error) {
	holders, err := s.db.BlobHolders(ctx, digest)
	if err != nil {
		return nil, err
	}
	return cacheReachable(s.fleet.Machines(), holders, a.ID, digest)
}

func cacheReachable(machines []api.Machine, holders []store.BlobHolder, asking, digest string) ([]api.BlobSource, error) {
	peers := map[string]string{}
	for _, m := range machines {
		if m.Online {
			peers[m.ID] = m.Facts.PeerURL
		}
	}
	var out []api.BlobSource
	has := false
	for _, h := range holders {
		if h.Agent == asking {
			has = true
		} else if u := peers[h.Agent]; u != "" {
			out = append(out, api.BlobSource{Agent: h.Agent, URL: strings.TrimRight(u, "/") + api.PeerBlobPath + digest, Tier: h.Tier})
		}
	}
	if !has && out == nil {
		return nil, store.ErrNotFound
	}
	return out, nil
}

// cacheCount is for the statistics. No job should notice when it fails.
func (s *Server) cacheCount(ctx context.Context, repo string, hit bool) {
	if err := s.db.CountCache(ctx, repo, hit); err != nil && ctx.Err() == nil {
		s.log.Warn("could not count a cache lookup", "error", err)
	}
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
