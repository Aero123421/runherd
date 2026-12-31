package server

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/cacheindex"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/store"
)

// cacheJob is a running GitHub job that has proven which repository it belongs
// to.
type cacheJob struct {
	store.Instance
	machine string
	host    string // of its GitHub server
	repoID  string // of the repository, different for every server
	token   *cacheindex.Token
}

// cachePulls is where the refs of pull requests begin.
const cachePulls = "refs/pull/"

var cacheRepo = regexp.MustCompile(`^[\w.-]{1,100}/[\w.-]{1,100}$`)

// cacheIdentify finds out which job is asking. Two witnesses have to agree:
// GitHub, which signed the token that the job sent, and the hook in the VM, which
// reported before any code of the repository ran.
func (s *Server) cacheIdentify(ctx context.Context, a *store.Agent, instance string, token api.Secret) (*cacheJob, error) {
	i, ok := s.fleet.Instance(instance)
	if !ok || i.AgentID != a.ID || i.Purpose != api.PurposeGitHub || i.State != api.InstanceAssigned && i.State != api.InstanceRunning {
		return nil, httpjson.Errorf(api.CodeForbidden, "no job from GitHub is running in this VM on this machine")
	}
	target, err := s.db.Target(ctx, i.TargetID)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(target.URL)
	if err != nil {
		return nil, err
	}
	host := strings.ToLower(u.Host)
	tok, err := s.cache.tokens.Verify(ctx, host, token.Reveal())
	if errors.Is(err, cacheindex.ErrKeys) {
		s.cacheWarn(i.ID, "cannot check who asks for a cache", "server", host, "error", err)
		return nil, httpjson.Errorf(api.CodeUnavailable, "GitHub's public keys cannot be fetched right now, see the server's log")
	} else if err != nil {
		return nil, httpjson.Errorf(api.CodeForbidden, "the job's token is refused: %v", err)
	}

	// The machine passes the report on without waiting for an answer.
	if _, err := s.cacheAwait(ctx, &i, s.cache.patience/5, func() (bool, error) {
		if now, ok := s.fleet.Instance(i.ID); ok {
			i = now
		}
		return i.Report != nil, nil
	}); err != nil {
		return nil, err
	}
	switch {
	case i.Report == nil || !cacheRepo.MatchString(i.Report.Repository):
		return nil, httpjson.Errorf(api.CodeForbidden, "the VM has not reported which job is running in it")
	case i.Report.Refused != "":
		return nil, httpjson.Errorf(api.CodeForbidden, "this job was not allowed to run here")
	case i.Report.RepositoryID != tok.RepositoryID:
		s.cacheWarn(i.ID, "suspicious: a job uses the token of another repository", "machine", a.Name,
			"repository", i.Report.Repository, "repository_id", i.Report.RepositoryID, "token_repository_id", tok.RepositoryID)
		return nil, httpjson.Errorf(api.CodeForbidden, "the token belongs to a job of another repository")
	}
	return &cacheJob{Instance: i, machine: a.Name, host: host, repoID: host + "/" + tok.RepositoryID, token: tok}, nil
}

// cacheFind returns the best entry that a job may read: from its own repository
// what the token lists, then, if the configuration allows it, what the default
// branches of related repositories saved. deliver is the one of store.FindCache.
func (s *Server) cacheFind(ctx context.Context, j *cacheJob, in *api.CacheLookupRequest, deliver func(digest string) error) (*api.CacheEntry, error) {
	readable := j.token.Readable()
	if len(readable) == 0 {
		return nil, store.ErrNotFound
	}
	scopes := make([]store.CacheScope, 0, len(readable))
	for _, ref := range readable {
		scopes = append(scopes, store.CacheScope{RepoID: j.repoID, Ref: ref})
	}
	e, err := s.db.FindCache(ctx, in.Kind, scopes, in.Keys, in.Version, deliver)
	if !errors.Is(err, store.ErrNotFound) || s.cfg.Cache.Scope == "repository" {
		return e, err
	}
	// A fork runs a stranger's code. Of one that was deleted meanwhile, GitHub
	// tells hooks nothing.
	if r := j.Report; r.Fork() || r.HeadRepository == "" && strings.HasPrefix(j.token.Writable(), cachePulls) {
		return nil, store.ErrNotFound
	}
	// Names decide who is related, and only the hook has told this one so far.
	if err := s.cacheConfirm(ctx, j, s.cache.patience/5, "finds nothing of other repositories"); httpjson.IsCode(err, api.CodeForbidden) {
		return nil, store.ErrNotFound
	} else if err != nil {
		return nil, err
	}
	e, err = s.db.FindSharedCache(ctx, in.Kind, j.host, j.repoID, in.Keys, in.Version, func(repo string) bool {
		return cacheindex.Shares(s.cfg.Cache, j.Report.Repository, repo)
	}, deliver)
	if err != nil {
		return nil, err
	}
	e.Repo, e.Scope = "", "" // the job may have the bytes, not know whose they are
	return e, nil
}

// cacheWritable returns the one ref whose cache a job may write to. shared is the
// GitHub server on which related repositories may read it as well.
func (s *Server) cacheWritable(ctx context.Context, j *cacheJob) (ref, shared string, err error) {
	ref = j.token.Writable()
	if ref == "" {
		return "", "", httpjson.Errorf(api.CodeForbidden, "GitHub does not allow this job to save caches")
	}
	if strings.HasPrefix(ref, cachePulls) {
		return ref, "", nil // no branch reads what a pull request saves
	}
	if !slices.Contains(s.cfg.Cache.WriteEvents, j.Report.Event) {
		return "", "", httpjson.Errorf(api.CodeForbidden, "jobs started by %q may not save caches for %s (cache.write_events)", j.Report.Event, ref)
	}
	// Another job of the repository may have lent its token to one whose event is on
	// the list.
	if ref != j.Report.Ref {
		s.cacheWarn(j.ID, "suspicious: a job uses the token of another branch", "machine", j.machine,
			"repository", j.Report.Repository, "ref", j.Report.Ref, "token_ref", ref)
		return "", "", httpjson.Errorf(api.CodeForbidden, "this job belongs to %s and may not save caches for %s", j.Report.Ref, ref)
	}
	if err := s.cacheConfirm(ctx, j, s.cache.patience, "could not save a cache"); err != nil {
		return "", "", err
	}
	// GitHub does not tell scheduled jobs the default branch: they run on no other.
	if r := j.Report; ref == "refs/heads/"+r.DefaultBranch || r.DefaultBranch == "" && r.Event == "schedule" {
		shared = j.host
	}
	return ref, shared, nil
}

// cacheConfirm compares what the hook reported with GitHub's own message that the
// job has started. That message may still be on its way. otherwise says what the job
// goes without if it does not come in time.
func (s *Server) cacheConfirm(ctx context.Context, j *cacheJob, limit time.Duration, otherwise string) error {
	var job *store.Job
	ok, err := s.cacheAwait(ctx, &j.Instance, limit, func() (_ bool, err error) {
		if job, err = s.db.JobByInstance(ctx, j.ID); errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	})
	if err != nil {
		return err
	}
	if !ok {
		s.cacheWarn(j.ID, "GitHub has not said in time that a job is running, so it "+otherwise, "machine", j.machine, "repository", j.Report.Repository)
		return httpjson.Errorf(api.CodeForbidden, "GitHub has not confirmed yet that this job is running")
	}
	if !strings.EqualFold(job.Repo, j.Report.Repository) || job.Event != j.Report.Event {
		s.cacheWarn(j.ID, "suspicious: a VM reports another job than GitHub does", "machine", j.machine,
			"repository", j.Report.Repository, "event", j.Report.Event, "github_repository", job.Repo, "github_event", job.Event)
		return httpjson.Errorf(api.CodeForbidden, "GitHub says that another job is running in this VM")
	}
	return nil
}

// cacheAwait asks ready again after every change to the instance and its
// siblings, for as long as limit, and reports whether it ever said yes.
func (s *Server) cacheAwait(ctx context.Context, i *store.Instance, limit time.Duration, ready func() (bool, error)) (bool, error) {
	owner, timeout := i.ScaleSetID+i.Group, time.NewTimer(limit)
	defer timeout.Stop()
	for {
		changed := s.fleet.Changed(owner)
		if ok, err := ready(); ok || err != nil {
			return ok, err
		}
		select {
		case <-changed:
		case <-timeout.C:
			return false, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}
