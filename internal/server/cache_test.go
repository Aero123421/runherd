package server

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/google/go-cmp/cmp"

	"github.com/Aero123421/runherd/internal/agent"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/cacheindex/cachetest"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

// cacheServer is a server together with a GitHub that signs tokens. Its machines
// say whatever a test wants.
type cacheServer struct {
	*testServer
	github *cachetest.GitHub
	raw    *sql.DB // the server's database

	mu sync.Mutex
	n  int
}

// cacheTest runs a test on SQLite and, when there is a server, PostgreSQL.
func cacheTest(t *testing.T, fn func(t *testing.T, s *cacheServer), edit ...func(*config.Server)) {
	t.Helper()
	for _, db := range []string{"sqlite", "postgres"} {
		t.Run(db, func(t *testing.T) {
			t.Parallel()
			g := cachetest.NewGitHub(t)
			ca := filepath.Join(t.TempDir(), "ca.pem")
			if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: g.Certificate().Raw}), 0o600); err != nil {
				t.Fatal(err)
			}
			driver, dsn := "sqlite", ""
			s := startServer(t, append(edit, func(c *config.Server) {
				// The fixture backdates entries while the server's background
				// writers are running. Wait for their transactions as the server does.
				c.CAFile, dsn = ca, "file:"+filepath.Join(c.DataDir, "runherd.db")+"?_pragma=busy_timeout(10000)"
				// An App that is still signing leaves its targets as they are.
				c.GitHub = append(c.GitHub, config.GitHub{Name: "main", ClientID: "Iv1", SignCommand: []string{os.Args[0], "sleep"}})
				if db == "postgres" {
					c.Database = storetest.PostgresURL(t)
					driver, dsn = "pgx", c.Database
				}
			})...)
			raw, err := sql.Open(driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { raw.Close() })
			s.cache.patience = time.Second
			if err := s.db.PutTarget(t.Context(), &store.Target{ID: "tgt", Kind: "github", App: "main", Name: "my-org", URL: g.URL + "/my-org"}); err != nil {
				t.Fatal(err)
			}
			fn(t, &cacheServer{testServer: s, github: g, raw: raw})
		})
	}
}

func (s *cacheServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	return s.n
}

// cacheMachine is a machine without an agent.
type cacheMachine struct {
	*agent.Link
	s     *cacheServer
	id    string
	state api.SyncRequest
}

func (s *cacheServer) cacheMachine(name, peer string) *cacheMachine {
	s.t.Helper()
	m := &cacheMachine{s: s, state: api.SyncRequest{
		Session: "a",
		Facts: api.Facts{Hostname: name, PeerURL: peer, Backends: []api.BackendFacts{
			{Name: "test", Guests: []api.Platform{{OS: api.Linux, Arch: api.X64}}},
		}},
		State: api.AgentState{
			Accepting: true, CPURatio: 1, Room: api.Resources{CPU: 10000, MemoryMiB: 1 << 30, DiskGiB: 1 << 20},
			Images: []api.ImageState{{Name: s.cfg.Sizes["runherd-linux"].Image, Phase: "ready"}},
		},
	}}
	m.Link = s.machine(name, m.state.Facts)
	for _, x := range s.fleet.Machines() {
		if x.Name == name {
			m.id = x.ID
		}
	}
	m.sync()
	return m
}

func (m *cacheMachine) sync() {
	m.s.t.Helper()
	m.state.Seq++
	if _, err := m.Do(m.s.t.Context(), http.MethodPost, "/agent/v1/sync", &m.state, nil); err != nil {
		m.s.t.Fatal(err)
	}
}

// vm starts a VM on the machine and gives it work.
func (m *cacheMachine) vm(l fleet.Launch) string {
	m.s.t.Helper()
	l.Size, l.Prefer = "runherd-linux", []string{m.id}
	i, err := m.s.fleet.Launch(m.s.t.Context(), l)
	if err != nil || i.AgentID != m.id {
		m.s.t.Fatalf("the VM is on %q: %v", i.AgentID, err)
	}
	m.state.Instances = append(m.state.Instances, api.InstanceStatus{ID: i.ID, Phase: api.PhaseReady})
	m.sync()
	// The server itself gives GitLab's VMs their work, and may be faster.
	if err := m.s.fleet.Assign(m.s.t.Context(), i.ID, api.Assignment{}); err != nil && !errors.Is(err, fleet.ErrState) {
		m.s.t.Fatal(err)
	}
	return i.ID
}

// report is what the hook in the machine's last VM says.
func (m *cacheMachine) report(r api.JobReport) {
	m.s.t.Helper()
	last := &m.state.Instances[len(m.state.Instances)-1]
	last.Phase, last.Job = api.PhaseRunning, &r
	m.sync()
}

// job starts a VM with a job that the hook reported.
func (m *cacheMachine) job(r api.JobReport) string {
	m.s.t.Helper()
	id := m.vm(fleet.Launch{Purpose: api.PurposeGitHub, TargetID: "tgt", ScaleSetID: "set"})
	m.report(r)
	return id
}

// confirmed is a job of which GitHub has said, too, that it is running.
func (m *cacheMachine) confirmed(r api.JobReport) string {
	m.s.t.Helper()
	id := m.job(r)
	m.s.confirm(id, r.Repository, r.Event)
	return id
}

// confirm is GitHub's message that a job has started.
func (s *cacheServer) confirm(instance, repo, event string) {
	s.t.Helper()
	n := s.count()
	j := &store.Job{ID: fmt.Sprint("job-", n), ScaleSetID: "set", TargetID: "tgt", RequestID: int64(n), Repo: repo, Event: event, State: api.JobRunning, InstanceID: instance}
	if err := s.db.PutJob(s.t.Context(), j); err != nil {
		s.t.Fatal(err)
	}
	if err := s.fleet.Started(s.t.Context(), instance, j.ID); err != nil {
		s.t.Fatal(err)
	}
}

func (m *cacheMachine) lookup(instance, token string, keys ...string) (out api.CacheLookupResponse, err error) {
	_, err = m.Do(m.s.t.Context(), http.MethodPost, "/agent/v1/cache/lookup",
		api.CacheLookupRequest{Instance: instance, Kind: api.CacheActions, RuntimeToken: api.Secret(token), Keys: keys, Version: "v"}, &out)
	return out, err
}

func (m *cacheMachine) reserve(instance, token, key string) (out api.CacheReserveResponse, err error) {
	_, err = m.Do(m.s.t.Context(), http.MethodPost, "/agent/v1/cache/reserve",
		api.CacheReserveRequest{Instance: instance, Kind: api.CacheActions, RuntimeToken: api.Secret(token), Key: key, Version: "v"}, &out)
	return out, err
}

func (m *cacheMachine) commit(instance, upload, digest string, size int64) error {
	_, err := m.Do(m.s.t.Context(), http.MethodPost, "/agent/v1/cache/commit",
		api.CacheCommitRequest{Instance: instance, Upload: upload, Digest: digest, Size: size}, &api.CacheCommitResponse{})
	return err
}

func (m *cacheMachine) save(instance, token, key, content string) {
	m.s.t.Helper()
	r, err := m.reserve(instance, token, key)
	if err == nil {
		err = m.commit(instance, r.Upload, cacheSum(content), int64(len(content)))
	}
	if err != nil {
		m.s.t.Fatalf("save %s: %v", key, err)
	}
}

// finds checks what a lookup returns: the content of an entry, or a miss when it
// is empty.
func (m *cacheMachine) finds(what, instance, token, content string, keys ...string) {
	m.s.t.Helper()
	got, err := m.lookup(instance, token, keys...)
	want := ""
	if content != "" {
		want = cacheSum(content)
	}
	switch {
	case err != nil:
		m.s.t.Errorf("%s: %v", what, err)
	case got.Entry == nil && want != "":
		m.s.t.Errorf("%s: a miss instead of %s", what, content)
	case got.Entry != nil && got.Entry.Digest != want:
		m.s.t.Errorf("%s: found %+v instead of %q", what, got.Entry, content)
	}
}

func cacheSum(content string) string {
	sum := sha256.Sum256([]byte(content))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func cacheCode(err error) string {
	var e *api.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return fmt.Sprint(err)
}

// cachePush is what the hook reports for a push to main.
func cachePush(repo, repoID string) api.JobReport {
	return api.JobReport{Repository: repo, RepositoryID: repoID, Event: "push", Ref: "refs/heads/main", DefaultBranch: "main"}
}

// TestCacheAttacks lets jobs try what they must not be able to do.
func TestCacheAttacks(t *testing.T) {
	t.Parallel()
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		g := s.github
		one, two := s.cacheMachine("one", ""), s.cacheMachine("two", "")
		mainToken := g.Token(t, nil)
		push := cachePush("my-org/site", "1001")
		trusted := one.confirmed(push)
		one.save(trusted, mainToken, "deps", "good")

		as := func(change func(r *api.JobReport)) api.JobReport { r := push; change(&r); return r }
		event := func(name string) api.JobReport { return as(func(r *api.JobReport) { r.Event = name }) }
		pullToken := g.Token(t, map[string]any{"ac": cachetest.Access("refs/heads/main", 1, "refs/pull/7/merge", 3)})
		der, err := x509.MarshalPKIXPublicKey(&g.Key.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		another := cachetest.NewGitHub(t)
		misnamed := one.job(push)
		s.confirm(misnamed, "my-org/other", "push")
		changed := one.job(push)
		s.confirm(changed, "my-org/site", "pull_request_target")

		const no = api.CodeForbidden
		for n, tt := range []struct {
			what         string
			from         *cacheMachine
			vm           string
			token        string
			read, write  string // hit, saved, or a code
			writesToMain bool
		}{
			{"nothing", one, trusted, mainToken, "hit", "saved", true},

			{"the token of another repository", one, trusted, g.Token(t, map[string]any{"repository_id": "2002"}), no, no, false},
			{"an expired token", one, trusted, g.Token(t, map[string]any{"exp": time.Now().Add(-2 * time.Minute).Unix()}), no, no, false},
			{"the wrong issuer", one, trusted, g.Token(t, map[string]any{"iss": "https://token.actions.githubusercontent.com"}), no, no, false},
			{"the token of another server", one, trusted, another.Token(t, nil), no, no, false},
			{"another server's key in this server's name", one, trusted, another.Token(t, map[string]any{"iss": g.Issuer()}), no, no, false},
			{"alg none", one, trusted, cachetest.Forge(t, map[string]any{"alg": "none", "kid": "one"}, g.Claims(nil), func(string) []byte { return nil }), no, no, false},
			{"HS256 with the public key", one, trusted, cachetest.Forge(t, map[string]any{"alg": "HS256", "kid": "one"}, g.Claims(nil), cachetest.HS256(der)), no, no, false},
			{"a key of its own", one, trusted, cachetest.Sign(t, jose.RS256, jose.JSONWebKey{Key: another.Key, KeyID: "one"}, g.Claims(nil), nil), no, no, false},
			{"no token", one, trusted, "", no, no, false},

			{"the VM of another machine", two, trusted, mainToken, no, no, false},
			{"a VM that does not exist", one, "ins-0000000000000000", mainToken, no, no, false},
			{"a VM for GitLab", one, one.vm(fleet.Launch{Purpose: api.PurposeGitLab, Group: "g"}), mainToken, no, no, false},
			{"a VM without a report", one, one.vm(fleet.Launch{Purpose: api.PurposeGitHub, TargetID: "tgt", ScaleSetID: "set"}), mainToken, no, no, false},
			{"a refused fork", one, one.confirmed(as(func(r *api.JobReport) { r.Refused = "forks may not run here" })), mainToken, no, no, false},
			{"a report without a repository", one, one.confirmed(as(func(r *api.JobReport) { r.Repository = "site" })), mainToken, no, no, false},
			{"a report without the repository's ID", one, one.confirmed(as(func(r *api.JobReport) { r.RepositoryID = "" })), mainToken, no, no, false},

			// All of these can read main, but none may change it.
			{"a pull request", one, one.confirmed(event("pull_request")), pullToken, "hit", "saved", false},
			{"a pull request writing to main", one, one.confirmed(event("pull_request")), mainToken, "hit", no, false},
			{"pull_request_target writing to main", one, one.confirmed(event("pull_request_target")), mainToken, "hit", no, false},
			{"issue_comment writing to main", one, one.confirmed(event("issue_comment")), mainToken, "hit", no, false},
			{"workflow_run writing to main", one, one.confirmed(event("workflow_run")), mainToken, "hit", no, false},
			{"no event at all", one, one.confirmed(event("")), mainToken, "hit", no, false},
			{"another branch with a borrowed token", one, one.confirmed(as(func(r *api.JobReport) { r.Ref = "refs/heads/dev" })), mainToken, "hit", no, false},
			{"a job that does not say its branch", one, one.confirmed(as(func(r *api.JobReport) { r.Ref = "" })), mainToken, "hit", no, false},
			{"a job that GitHub does not know", one, one.job(push), mainToken, "hit", no, false},
			{"a job that GitHub knows as another repository's", one, misnamed, mainToken, "hit", no, false},
			{"a job that GitHub knows with another event", one, changed, mainToken, "hit", no, false},
			{"a token to read", one, trusted, g.Token(t, map[string]any{"ac": cachetest.Access("refs/heads/main", 1)}), "hit", no, false},
			{"a token to write to two branches", one, trusted, g.Token(t, map[string]any{"ac": cachetest.Access("refs/heads/main", 3, "refs/heads/dev", 3)}), "hit", no, false},
		} {
			key := fmt.Sprint("attack-", n)
			got, err := tt.from.lookup(tt.vm, tt.token, "deps")
			read := cacheCode(err)
			if err == nil && got.Entry != nil && got.Entry.Digest == cacheSum("good") {
				read = "hit"
			}
			r, err := tt.from.reserve(tt.vm, tt.token, key)
			write := cacheCode(err)
			if err == nil && tt.from.commit(tt.vm, r.Upload, cacheSum("bad"), 3) == nil {
				write = "saved"
			}
			if read != tt.read || write != tt.write {
				t.Errorf("%s: read = %s, write = %s; want %s, %s", tt.what, read, write, tt.read, tt.write)
			}
			want := ""
			if tt.writesToMain {
				want = "bad"
			}
			one.finds(tt.what+", seen from main", trusted, mainToken, want, key)
		}
		one.finds("after all this", trusted, mainToken, "good", "deps")
	})
}

// TestCacheUploadAttacks is about those who know the ID of an upload.
func TestCacheUploadAttacks(t *testing.T) {
	t.Parallel()
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		ctx, token := t.Context(), s.github.Token(t, nil)
		one, two := s.cacheMachine("one", ""), s.cacheMachine("two", "")
		push := cachePush("my-org/site", "1001")
		owner, neighbour, elsewhere := one.confirmed(push), one.confirmed(push), two.confirmed(push)
		open := func(key string) string {
			t.Helper()
			r, err := one.reserve(owner, token, key)
			if err != nil || r.MaxBytes != int64(s.cfg.Cache.MaxEntrySize) {
				t.Fatalf("%+v, %v", r, err)
			}
			return r.Upload
		}
		abort := func(m *cacheMachine, instance, upload string) {
			t.Helper()
			if _, err := m.Do(ctx, http.MethodPost, "/agent/v1/cache/abort", api.CacheAbortRequest{Instance: instance, Upload: upload}, nil); err != nil {
				t.Error(err)
			}
		}

		up := open("k")
		good := cacheSum("good")
		for _, tt := range []struct {
			what         string
			from         *cacheMachine
			vm, up, blob string
			size         int64
			want         string
		}{
			{"another machine", two, owner, up, good, 4, api.CodeNotFound},
			{"another machine for its own VM", two, elsewhere, up, good, 4, api.CodeNotFound},
			{"another VM", one, neighbour, up, good, 4, api.CodeNotFound},
			{"no VM", one, "", up, good, 4, api.CodeNotFound},
			{"no upload", one, owner, "", good, 4, api.CodeNotFound},
			{"no digest", one, owner, up, "", 4, api.CodeBadRequest},
			{"a digest in capitals", one, owner, up, strings.ToUpper(good), 4, api.CodeBadRequest},
			{"a path instead of a digest", one, owner, up, "sha256:../../" + good[13:], 4, api.CodeBadRequest},
			{"a digest with a line break", one, owner, up, good + "\n", 4, api.CodeBadRequest},
			{"less than nothing", one, owner, up, good, -1, api.CodeBadRequest},
			{"too much", one, owner, up, good, int64(s.cfg.Cache.MaxEntrySize) + 1, api.CodeForbidden},
		} {
			if err := tt.from.commit(tt.vm, tt.up, tt.blob, tt.size); cacheCode(err) != tt.want {
				t.Errorf("%s: %v", tt.what, err)
			}
		}
		if _, err := one.reserve(neighbour, token, "k"); cacheCode(err) != api.CodeConflict {
			t.Errorf("two jobs save the same key: %v", err)
		}
		abort(two, owner, up)
		abort(one, neighbour, up)
		if err := one.commit(owner, up, good, 4); err != nil {
			t.Fatalf("the owner cannot finish: %v", err)
		}
		if err := one.commit(owner, up, cacheSum("bad"), 3); cacheCode(err) != api.CodeNotFound {
			t.Errorf("an upload can be replayed: %v", err)
		}
		if _, err := one.reserve(neighbour, token, "k"); cacheCode(err) != api.CodeConflict {
			t.Errorf("a saved key can be saved again: %v", err)
		}
		one.finds("after the replay", owner, token, "good", "k")

		up = open("given back")
		abort(one, owner, up)
		if err := one.commit(owner, up, good, 4); cacheCode(err) != api.CodeNotFound {
			t.Errorf("an upload that was given back: %v", err)
		}

		// An upload ends with its VM.
		up = open("late")
		if err := s.fleet.End(ctx, owner, "test"); err != nil {
			t.Fatal(err)
		}
		if _, err := one.reserve(owner, token, "later"); cacheCode(err) != api.CodeForbidden {
			t.Errorf("a VM that is being removed can save: %v", err)
		}
		one.state.Instances = one.state.Instances[1:]
		one.sync()
		if err := one.commit(owner, up, good, 4); cacheCode(err) != api.CodeNotFound {
			t.Errorf("an upload of a VM that is gone: %v", err)
		}
		if _, err := one.reserve(neighbour, token, "late"); err != nil {
			t.Errorf("the key is still blocked: %v", err)
		}

		// The server hears that the VM is gone while it cannot drop the upload. Agents
		// cause that too: they break off a request when they have news.
		if err := s.fleet.End(ctx, neighbour, "test"); err != nil {
			t.Fatal(err)
		}
		rename := func(from, to string) {
			t.Helper()
			if _, err := s.raw.ExecContext(ctx, "ALTER TABLE "+from+" RENAME TO "+to); err != nil {
				t.Fatal(err)
			}
		}
		rename("cache_uploads", "elsewhere")
		one.state.Instances = nil
		one.state.Seq++
		_, _ = one.Do(ctx, http.MethodPost, "/agent/v1/sync", &one.state, nil)
		rename("elsewhere", "cache_uploads")
		one.sync()
		if _, err := two.reserve(elsewhere, token, "late"); err != nil {
			t.Errorf("the key stays blocked: %v", err)
		}
	})
}

// TestCache follows ordinary jobs.
func TestCache(t *testing.T) {
	t.Parallel()
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		ctx, g := t.Context(), s.github
		one, two, three := s.cacheMachine("one", "https://192.0.2.1:7444/"), s.cacheMachine("two", "https://192.0.2.2:7444"), s.cacheMachine("three", "")
		mainToken := g.Token(t, nil)
		devToken := g.Token(t, map[string]any{"ac": cachetest.Access("refs/heads/dev", 3, "refs/heads/main", 1)})
		pullToken := g.Token(t, map[string]any{"ac": cachetest.Access("refs/heads/main", 1, "refs/pull/7/merge", 3)})
		push := cachePush("my-org/site", "1001")
		pull := api.JobReport{Repository: "my-org/site", RepositoryID: "1001", Event: "pull_request", Ref: "refs/pull/7/merge", DefaultBranch: "main"}

		main := one.confirmed(push)
		one.finds("empty", main, mainToken, "", "deps-1", "deps-")
		one.save(main, mainToken, "deps-1", "main 1")
		one.save(main, mainToken, "deps-2", "main 2")
		one.finds("exact", main, mainToken, "main 1", "deps-1")
		one.finds("the newest", main, mainToken, "main 2", "deps-3", "deps-")
		one.finds("no pattern", main, mainToken, "", "deps_")

		// Pull requests see main's cache until they have their own, which nobody
		// else sees. They need no confirmation from GitHub.
		pr := one.job(pull)
		one.finds("a pull request before saving", pr, pullToken, "main 1", "deps-1")
		one.save(pr, pullToken, "deps-1", "pr")
		one.finds("a pull request after saving", pr, pullToken, "pr", "deps-1")
		one.finds("main after a pull request", main, mainToken, "main 1", "deps-1")
		branch := push
		branch.Ref = "refs/heads/dev"
		dev := one.confirmed(branch)
		one.save(dev, devToken, "deps-9", "dev")
		one.finds("main after a branch", main, mainToken, "", "deps-9")
		one.finds("a branch reads main", dev, devToken, "main 2", "deps-2")

		// The kinds do not mix.
		var volume api.CacheLookupResponse
		if _, err := one.Do(ctx, http.MethodPost, "/agent/v1/cache/lookup",
			api.CacheLookupRequest{Instance: main, Kind: api.CacheVolume, RuntimeToken: api.Secret(mainToken), Keys: []string{"deps-1"}, Version: "v"}, &volume); err != nil || volume.Entry != nil {
			t.Errorf("a volume was found: %+v, %v", volume, err)
		}

		// Another machine is told where to get it, SSDs first.
		blob := cacheSum("main 1")
		far := three.confirmed(push)
		got, err := three.lookup(far, mainToken, "deps-1")
		if err != nil || got.Entry == nil {
			t.Fatalf("on another machine: %+v, %v", got, err)
		}
		if d := cmp.Diff([]api.BlobSource{{Agent: one.id, URL: "https://192.0.2.1:7444/peer/v1/blobs/" + blob, Tier: "ssd"}}, got.Sources); d != "" {
			t.Error(d)
		}
		if e := got.Entry; e.Repo != "my-org/site" || e.Scope != "refs/heads/main" || e.Key != "deps-1" || e.Version != "v" || e.Size != 6 {
			t.Errorf("entry = %+v", e)
		}
		one.inventory(api.InventoryRequest{Blobs: []api.BlobState{{Digest: blob, Size: 6, Tier: "hdd"}}})
		two.inventory(api.InventoryRequest{Blobs: []api.BlobState{{Digest: blob, Size: 6, Tier: "ssd"}}})
		got, err = three.lookup(far, mainToken, "deps-1")
		if err != nil || len(got.Sources) != 2 || got.Sources[0].Agent != two.id || got.Sources[1].Agent != one.id {
			t.Errorf("sources = %+v, %v", got.Sources, err)
		}
		// A machine that has it needs nobody, but hears of the others.
		got, err = one.lookup(main, mainToken, "deps-1")
		if err != nil || got.Entry == nil || len(got.Sources) != 1 || got.Sources[0].Agent != two.id {
			t.Errorf("on the machine that has it: %+v, %v", got, err)
		}

		// Machine three cannot be asked for anything. What only it has is a miss
		// for others, and can be saved again.
		three.save(far, mainToken, "lonely", "three")
		three.finds("where it was saved", far, mainToken, "three", "lonely")
		one.finds("out of reach", main, mainToken, "", "lonely")
		three.finds("still there", far, mainToken, "three", "lonely")
		one.save(main, mainToken, "lonely", "again")
		three.finds("replaced", far, mainToken, "again", "lonely")
		one.save(main, mainToken, "near-1", "one")
		three.save(far, mainToken, "near-2", "three")
		one.finds("the newest within reach", main, mainToken, "one", "near-")
		three.finds("the newest", far, mainToken, "three", "near-")

		for what, r := range map[string]api.CacheReserveRequest{
			"no key":            {Key: "", Version: "v"},
			"a long key":        {Key: strings.Repeat("x", 1025), Version: "v"},
			"no version":        {Key: "k"},
			"a control code":    {Key: "k\x1b[2J", Version: "v"},
			"a zero byte":       {Key: "k\x00", Version: "v"},
			"a negative size":   {Key: "k", Version: "v", Size: -1},
			"an unknown kind":   {Key: "k", Version: "v", Kind: "docker"},
			"an object of S3":   {Key: "k", Version: "v", Kind: api.CacheObject},
			"no kind":           {Key: "k", Version: "v", Kind: " "},
			"more than allowed": {Key: "k", Version: "v", Size: int64(s.cfg.Cache.MaxEntrySize) + 1},
		} {
			r.Instance, r.RuntimeToken = main, api.Secret(mainToken)
			if r.Kind == "" {
				r.Kind = api.CacheActions
			}
			_, err := one.Do(ctx, http.MethodPost, "/agent/v1/cache/reserve", r, nil)
			if code := cacheCode(err); code != api.CodeBadRequest && (r.Size <= 0 || code != api.CodeForbidden) {
				t.Errorf("%s: %v", what, err)
			}
		}
		if _, err := one.lookup(main, mainToken); cacheCode(err) != api.CodeBadRequest {
			t.Errorf("no keys: %v", err)
		}
		if _, err := one.lookup(main, mainToken, strings.Split("a b c d e f g h i j k", " ")...); cacheCode(err) != api.CodeBadRequest {
			t.Errorf("eleven keys: %v", err)
		}

		if n := s.counted(); n != (store.CacheCount{}) {
			t.Errorf("%+v lookups have written to the database", n)
		}
		over, end := context.WithCancel(ctx)
		end()
		s.cache.write(over, s.Server) // fails, but the numbers stay
		if err := s.cache.run(over, s.Server); err != nil {
			t.Fatal(err)
		}
		if n := s.counted(); n != (store.CacheCount{Hits: 14, Misses: 5}) {
			t.Errorf("counted %+v", n)
		}
	})
}

// counted returns the lookups that are in the statistics.
func (s *cacheServer) counted() store.CacheCount {
	s.t.Helper()
	sum, err := s.db.CacheSummary(s.t.Context(), 1)
	if err != nil {
		s.t.Fatal(err)
	}
	return store.CacheCount{Hits: sum.Hits, Misses: sum.Misses}
}

func (m *cacheMachine) inventory(r api.InventoryRequest) []string {
	m.s.t.Helper()
	var out api.InventoryResponse
	if _, err := m.Do(m.s.t.Context(), http.MethodPost, "/agent/v1/cache/inventory", r, &out); err != nil {
		m.s.t.Fatal(err)
	}
	return out.Delete
}

// TestCacheLateMessages has the hook's report and GitHub's message arrive after
// the job has asked for the cache.
func TestCacheLateMessages(t *testing.T) {
	t.Parallel()
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		s.cache.patience = 20 * time.Second
		one, token := s.cacheMachine("one", ""), s.github.Token(t, nil)
		vm := one.vm(fleet.Launch{Purpose: api.PurposeGitHub, TargetID: "tgt", ScaleSetID: "set"})
		done := make(chan error, 1)
		go func() { _, err := one.reserve(vm, token, "k"); done <- err }()
		waits := func(what string) {
			t.Helper()
			select {
			case err := <-done:
				t.Fatalf("no wait for %s: %v", what, err)
			case <-time.After(200 * time.Millisecond):
			}
		}
		waits("the report")
		one.report(cachePush("my-org/site", "1001"))
		waits("GitHub's message")
		s.confirm(vm, "My-Org/Site", "push") // names have no case
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

// TestCacheRace lets many jobs save the same key at the same time.
func TestCacheRace(t *testing.T) {
	t.Parallel()
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		one, token := s.cacheMachine("one", ""), s.github.Token(t, nil)
		var vms []string
		for range 8 {
			vms = append(vms, one.confirmed(cachePush("my-org/site", "1001")))
		}
		var wg sync.WaitGroup
		won := make(chan string, len(vms))
		for _, vm := range vms {
			wg.Go(func() {
				r, err := one.reserve(vm, token, "k")
				if err != nil {
					if cacheCode(err) != api.CodeConflict {
						t.Error(err)
					}
					return
				}
				if err := one.commit(vm, r.Upload, cacheSum(vm), 1); err != nil {
					t.Error(err)
				}
				won <- vm
			})
		}
		wg.Wait()
		if len(won) != 1 {
			t.Fatalf("%d jobs saved the same key", len(won))
		}
		one.finds("the winner's", vms[0], token, <-won, "k")
	})
}

// TestCacheSharing has four repositories, two of them in a group.
func TestCacheSharing(t *testing.T) {
	t.Parallel()
	for scope, want := range map[string]struct{ api, secret string }{
		"repository":   {"", ""},
		"group":        {"api", ""},
		"organization": {"api", "secret"},
	} {
		t.Run(scope, func(t *testing.T) {
			t.Parallel()
			cacheTest(t, func(t *testing.T, s *cacheServer) {
				g, one := s.github, s.cacheMachine("one", "")
				token := func(id, ref string) string {
					return g.Token(t, map[string]any{"repository_id": id, "ac": cachetest.Access(ref, 3, "refs/heads/main", 1)})
				}
				siteToken := g.Token(t, nil)
				fill := func(r api.JobReport, ref, key, content string) {
					t.Helper()
					r.Ref = ref
					one.save(one.confirmed(r), token(r.RepositoryID, ref), key, content)
				}
				fill(cachePush("my-org/api-v1", "2"), "refs/heads/main", "deps-api", "api")
				fill(cachePush("my-org/api-v1", "2"), "refs/heads/dev", "dev", "from a branch")
				fill(cachePush("my-org/secret", "3"), "refs/heads/main", "deps-secret", "secret")
				fill(cachePush("other-org/api-v1", "4"), "refs/heads/main", "deps-other", "other")
				nightly := cachePush("my-org/api-v2", "5")
				nightly.Event, nightly.DefaultBranch = "schedule", ""
				fill(nightly, "refs/heads/trunk", "nightly", "api")
				// A pull request of a related repository does not count as its default branch.
				pull := cachePush("my-org/api-v1", "2")
				pull.Event = "pull_request"
				fill(pull, "refs/pull/1/merge", "pull", "from a pull request")

				site := one.confirmed(cachePush("my-org/site", "1001"))
				one.finds("a related repository", site, siteToken, want.api, "deps-api")
				one.finds("a scheduled job of one", site, siteToken, want.api, "nightly")
				one.finds("its branch", site, siteToken, "", "dev")
				one.finds("its pull request", site, siteToken, "", "pull")
				one.finds("one outside the group", site, siteToken, want.secret, "deps-secret")
				one.finds("another owner", site, siteToken, "", "deps-other")
				one.finds("the newest that may be read", site, siteToken, max(want.api, want.secret), "deps-")
				if got, err := one.lookup(site, siteToken, "deps-api"); err != nil || got.Entry != nil && got.Entry.Repo+got.Entry.Scope != "" {
					t.Errorf("the answer names the other repository: %+v, %v", got.Entry, err)
				}

				one.finds("without a word from GitHub", one.job(cachePush("my-org/site", "1001")), siteToken, "", "deps-api")
				liar := one.job(cachePush("my-org/site", "1001"))
				s.confirm(liar, "my-org/public", "push")
				one.finds("under a false name", liar, siteToken, "", "deps-api")
				pr := cachePush("my-org/site", "1001")
				pr.Event, pr.HeadRepository = "pull_request", "my-org/site"
				one.finds("a pull request", one.confirmed(pr), token("1001", "refs/pull/3/merge"), want.api, "deps-api")
				pr.HeadRepository = "stranger/site"
				one.finds("a fork", one.confirmed(pr), token("1001", "refs/pull/3/merge"), "", "deps-api")
				one.finds("a fork with the token of main", one.confirmed(pr), siteToken, "", "deps-api")
				pr.HeadRepository = ""
				one.finds("a fork that was deleted", one.confirmed(pr), token("1001", "refs/pull/3/merge"), "", "deps-api")

				one.save(site, siteToken, "deps-0", "own")
				devToken := g.Token(t, map[string]any{"ac": cachetest.Access("refs/heads/dev", 3)})
				one.finds("the own main without permission", site, devToken, "", "deps-0")
				one.finds("the own cache comes first", site, siteToken, "own", "deps-")
				// Nobody writes into another repository's cache: an own entry with the
				// same key appears instead.
				one.save(site, siteToken, "deps-api", "mine")
				one.finds("the own one", site, siteToken, "mine", "deps-api")
				one.finds("the other one", one.confirmed(cachePush("my-org/api-v1", "2")), token("2", "refs/heads/main"), "api", "deps-api")
			}, func(c *config.Server) {
				c.Cache.Scope = scope
				c.Cache.Groups = map[string][]string{"web": {"my-org/site", "my-org/api-*"}, "all": {"other-org/*"}}
			})
		})
	}
}

// TestCacheOfTwoServers has a repository with the same name and ID on two GitHub
// servers.
func TestCacheOfTwoServers(t *testing.T) {
	t.Parallel()
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		one := s.cacheMachine("one", "")
		twin := cachetest.NewGitHub(t)
		if err := s.db.PutTarget(t.Context(), &store.Target{ID: "twin", Kind: "github", Name: "my-org", URL: twin.URL + "/my-org"}); err != nil {
			t.Fatal(err)
		}
		push := cachePush("my-org/site", "1001")
		one.save(one.confirmed(push), s.github.Token(t, nil), "k", "here")
		vm := one.vm(fleet.Launch{Purpose: api.PurposeGitHub, TargetID: "twin", ScaleSetID: "set"})
		one.report(push)
		s.confirm(vm, push.Repository, push.Event)
		if _, err := one.lookup(vm, s.github.Token(t, nil), "k"); cacheCode(err) != api.CodeForbidden {
			t.Errorf("a token of the other server: %v", err)
		}
		one.finds("the twin", vm, twin.Token(t, nil), "", "k")
		one.save(vm, twin.Token(t, nil), "k", "there")
		one.finds("the first one", one.confirmed(push), s.github.Token(t, nil), "here", "k")
	}, func(c *config.Server) { c.Cache.Scope = "organization" })
}

// TestCacheKeysGone has GitHub's keys out of reach.
func TestCacheKeysGone(t *testing.T) {
	t.Parallel()
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		one, token := s.cacheMachine("one", ""), s.github.Token(t, nil)
		s.github.Close()
		if _, err := one.lookup(one.confirmed(cachePush("my-org/site", "1001")), token, "k"); cacheCode(err) != api.CodeUnavailable {
			t.Errorf("without GitHub's keys: %v", err)
		}
	})
}

func TestCacheDisabled(t *testing.T) {
	t.Parallel()
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		const path = "/runherd/project/1/k"
		one, token := s.cacheMachine("one", ""), s.github.Token(t, nil)
		vm := one.confirmed(cachePush("my-org/site", "1001"))
		one.save(vm, token, "k", "x")
		put, err := one.object(http.MethodPut, path, nil)
		if err == nil {
			err = one.commit("", put.Upload, cacheSum("x"), 1)
		}
		if err != nil {
			t.Fatal(err)
		}
		late, err := one.reserve(vm, token, "late")
		if err != nil {
			t.Fatal(err)
		}

		s.cfg.Cache.Disabled = true // as after a restart
		one.finds("a lookup", vm, token, "", "k")
		if _, err := one.reserve(vm, token, "k2"); cacheCode(err) != api.CodeForbidden {
			t.Errorf("saving: %v", err)
		}
		if err := one.commit(vm, late.Upload, cacheSum("x"), 1); cacheCode(err) != api.CodeForbidden {
			t.Errorf("finishing: %v", err)
		}
		if got, err := one.object(http.MethodGet, path, nil); err != nil || got.Entry != nil {
			t.Errorf("reading an object: %+v, %v", got, err)
		}
		if _, err := one.object(http.MethodPut, path, nil); cacheCode(err) != api.CodeForbidden {
			t.Errorf("writing an object: %v", err)
		}
	})
}

// TestCacheWarn is about jobs that try to fill the server's log.
func TestCacheWarn(t *testing.T) {
	var log strings.Builder
	s := &Server{log: slog.New(slog.NewTextHandler(&log, nil))}
	for range 3 {
		s.cacheWarn("ins-1", "suspicious", "n", 1)
		s.cacheWarn("ins-2", "suspicious", "n", 1)
		s.cacheWarn("ins-1", "strange")
	}
	if got := strings.Count(log.String(), "\n"); got != 3 || !strings.Contains(log.String(), "msg=suspicious n=1 instance=ins-2") {
		t.Errorf("%d lines in the log:\n%s", got, log.String())
	}
}

// object sends a presigned request.
func (m *cacheMachine) object(method, path string, signed map[string]string, more ...string) (out api.ObjectResponse, err error) {
	k := m.s.cache.s3
	r := cachetest.Presign(k.ID, k.Secret, method, "cache.runherd.internal:7470", path, signed)
	for i := 0; i < len(more); i += 2 {
		r.Header[more[i]] = more[i+1]
	}
	return m.send(r)
}

func (m *cacheMachine) send(r *api.ObjectRequest) (out api.ObjectResponse, err error) {
	_, err = m.Do(m.s.t.Context(), http.MethodPost, "/agent/v1/cache/object", r, &out)
	return out, err
}

func TestCacheObjects(t *testing.T) {
	t.Parallel()
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		ctx := t.Context()
		one, two := s.cacheMachine("one", "https://192.0.2.1:7444"), s.cacheMachine("two", "")
		const path = "/runherd/runner/t1_abcdef/project/42/deps%20%C3%A4-protected"
		put := func(m *cacheMachine, path, content string) {
			t.Helper()
			r, err := m.object(http.MethodPut, path, map[string]string{"content-type": "application/octet-stream", "x-amz-meta-cachekey": content}, "x-amz-meta-forged", "x")
			if err != nil || r.MaxBytes != int64(s.cfg.Cache.MaxEntrySize) {
				t.Fatalf("PUT = %+v, %v", r, err)
			}
			if err := two.commit("", r.Upload, cacheSum("bad"), 1); m != two && cacheCode(err) != api.CodeNotFound {
				t.Errorf("another machine finishes the upload: %v", err)
			}
			if err := m.commit("", r.Upload, cacheSum(content), int64(len(content))); err != nil {
				t.Fatal(err)
			}
		}
		get := func(method, content string, more ...string) {
			t.Helper()
			r, err := one.object(method, path, nil, more...)
			if err != nil {
				t.Fatal(err)
			}
			if content == "" {
				if r.Entry != nil {
					t.Errorf("%s found %+v", method, r.Entry)
				}
				return
			}
			if r.Entry == nil || r.Entry.Digest != cacheSum(content) || !cmp.Equal(r.Entry.Meta, map[string]string{"cachekey": content}) {
				t.Errorf("%s = %+v, want %s", method, r.Entry, content)
			}
		}
		get(http.MethodHead, "")
		get(http.MethodGet, "")
		put(one, path, "first")
		get(http.MethodHead, "first")
		get(http.MethodGet, "first")
		put(one, path, "second") // the last writer wins
		get(http.MethodGet, "second", "range", "bytes=0-0")
		get(http.MethodGet, "second", "range", "bytes=0-99")
		get(http.MethodGet, "second", "range", "bytes=100-199")
		s.cache.write(ctx, s.Server)
		if sum, err := s.db.CacheSummary(ctx, 1); err != nil || sum.Hits != 2 || sum.Misses != 1 || len(sum.Repos) != 1 || sum.Repos[0].Repo != "runner/t1_abcdef/project/42" || sum.Repos[0].Bytes != 6 {
			t.Errorf("summary = %+v, %v", sum, err)
		}
		if r, err := two.object(http.MethodGet, path, nil); err != nil || r.Entry == nil || len(r.Sources) != 1 || r.Sources[0].Agent != one.id {
			t.Errorf("on another machine: %+v, %v", r, err)
		}
		// What is downloaded stays longer.
		used := func() time.Time {
			t.Helper()
			e, err := s.db.CacheEntries(ctx, "runner/t1_abcdef/project/42", "", 2)
			if err != nil || len(e) != 1 {
				t.Fatalf("%d entries, %v", len(e), err)
			}
			return e[0].UsedAt
		}
		if _, err := s.raw.ExecContext(ctx, "UPDATE cache_entries SET used_at = used_at - 3600000"); err != nil {
			t.Fatal(err)
		}
		before := used()
		get(http.MethodHead, "second")
		if used() != before {
			t.Error("HEAD counts as use")
		}
		get(http.MethodGet, "second")
		if !used().After(before) {
			t.Error("a download does not count as use")
		}

		// Tricks with paths. The key belongs to the job, the rest to GitLab.
		put(one, "/runherd/project/1/x/project/2/k", "one's")
		for what, tt := range map[string]struct{ path, want string }{
			"another project":            {"/runherd/project/2/k", "miss"},
			"the inner project":          {"/runherd/x/project/2/k", "miss"},
			"the same, written in %":     {"/runherd/project/1/x%2Fproject/2/k", "hit"},
			"the name in capitals":       {"/runherd/project/1/x/project/2/K", "miss"},
			"a longer project":           {"/runherd/project/11/x/project/2/k", "miss"},
			"up":                         {"/runherd/project/2/../1/x/project/2/k", api.CodeBadRequest},
			"up, written in %":           {"/runherd/project/2/%2e%2e/1/x/project/2/k", api.CodeBadRequest},
			"up, slashes too":            {"/runherd/project/2%2F%2E%2E%2F1/x/project/2/k", api.CodeBadRequest},
			"a dot":                      {"/runherd/project/1/./x/project/2/k", api.CodeBadRequest},
			"nothing between slashes":    {"/runherd/project/1//x/project/2/k", api.CodeBadRequest},
			"a zero byte":                {"/runherd/project/1/x%00", api.CodeBadRequest},
			"another bucket":             {"/runherd2/project/1/x/project/2/k", api.CodeBadRequest},
			"a bucket and nothing else":  {"/runherd/", api.CodeBadRequest},
			"an object without project":  {"/runherd/runner/t1_abcdef/k", api.CodeBadRequest},
			"a project without a number": {"/runherd/project/../k", api.CodeBadRequest},
		} {
			r, err := one.object(http.MethodGet, tt.path, nil)
			got := cacheCode(err)
			if err == nil {
				if got = "miss"; r.Entry != nil {
					got = "hit"
				}
			}
			if got != tt.want {
				t.Errorf("%s: %s, want %s", what, got, tt.want)
			}
		}
		if _, err := one.object(http.MethodDelete, path, nil); cacheCode(err) != api.CodeBadRequest {
			t.Errorf("DELETE: %v", err)
		}
		if _, err := one.object(http.MethodPut, path, map[string]string{"x-amz-meta-cachekey": strings.Repeat("x", 3000)}); cacheCode(err) != api.CodeBadRequest {
			t.Errorf("3000 bytes of metadata: %v", err)
		}

		// Signatures. The details are tested in package cacheindex.
		k := s.cache.s3
		for what, r := range map[string]*api.ObjectRequest{
			"no signature":     {Method: http.MethodGet, Host: "cache.runherd.internal:7470", Path: path},
			"another secret":   cachetest.Presign(k.ID, "guess", http.MethodGet, "cache.runherd.internal:7470", path, nil),
			"another key":      cachetest.Presign("someone", k.Secret, http.MethodGet, "cache.runherd.internal:7470", path, nil),
			"signed for HEAD":  cachetest.Presign(k.ID, k.Secret, http.MethodHead, "cache.runherd.internal:7470", path, nil),
			"signed elsewhere": cachetest.Presign(k.ID, k.Secret, http.MethodGet, "cache.runherd.internal:7470", "/runherd/project/1/k", nil),
		} {
			r.Method, r.Path = http.MethodGet, path
			if _, err := one.send(r); cacheCode(err) != api.CodeForbidden {
				t.Errorf("%s: %v", what, err)
			}
		}
	})
}

// TestCacheInventory is about bytes that no entry refers to.
func TestCacheInventory(t *testing.T) {
	t.Parallel()
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		ctx, token := t.Context(), s.github.Token(t, nil)
		one, two := s.cacheMachine("one", ""), s.cacheMachine("two", "")
		vm := one.confirmed(cachePush("my-org/site", "1001"))
		one.save(vm, token, "used", "used")
		one.save(vm, token, "purged", "purged")
		all := api.InventoryRequest{Full: true}
		for _, c := range []string{"used", "purged", "junk"} {
			all.Blobs = append(all.Blobs, api.BlobState{Digest: cacheSum(c), Size: 1, Tier: "ssd"})
		}
		// upkeep is what the server does every hour, and an hour later is when
		// the clock says so.
		upkeep := func() {
			t.Helper()
			if _, err := s.db.ExpireCache(ctx, time.Now().Add(-time.Hour), 1<<30, 1<<30); err != nil {
				t.Fatal(err)
			}
		}
		later := func(d time.Duration) {
			t.Helper()
			if _, err := s.raw.ExecContext(ctx, fmt.Sprintf("UPDATE cache_blobs SET unused_since = unused_since - %d WHERE unused_since > 0", d.Milliseconds())); err != nil {
				t.Fatal(err)
			}
		}
		deletes := func(what string, want ...string) {
			t.Helper()
			got := one.inventory(all)
			for n, c := range want {
				want[n] = cacheSum(c)
			}
			slices.Sort(want)
			slices.Sort(got)
			if d := cmp.Diff(want, got); d != "" {
				t.Errorf("%s: %s", what, d)
			}
		}
		deletes("at first")
		upkeep()
		later(59 * time.Minute)
		deletes("before the hour is over")
		later(2 * time.Minute)
		deletes("after an hour", "junk")
		// The upkeep may have looked just before an entry appeared.
		mark := func(from, to int) {
			t.Helper()
			if _, err := s.raw.ExecContext(ctx, fmt.Sprintf("UPDATE cache_blobs SET unused_since = %d WHERE unused_since = %d", to, from)); err != nil {
				t.Fatal(err)
			}
		}
		mark(0, 1)
		deletes("with entries that the upkeep missed", "junk")
		mark(1, 0)
		if _, err := s.db.PurgeCache(ctx, "my-org/site", "purged"); err != nil {
			t.Fatal(err)
		}
		deletes("right after a purge", "junk")
		upkeep()
		later(time.Hour)
		deletes("an hour after a purge", "junk", "purged")
		if got := two.inventory(api.InventoryRequest{Full: true}); got != nil {
			t.Errorf("a machine without anything is told to delete %v", got)
		}
		all.Blobs = all.Blobs[:1]
		deletes("once they are gone")

		for what, r := range map[string]api.InventoryRequest{
			"digest":  {Blobs: []api.BlobState{{Digest: "sha256:abc", Tier: "ssd"}}},
			"tier":    {Blobs: []api.BlobState{{Digest: cacheSum("x"), Tier: "tape"}}},
			"size":    {Blobs: []api.BlobState{{Digest: cacheSum("x"), Size: -1, Tier: "ssd"}}},
			"removal": {Removed: []string{"/etc/passwd"}},
		} {
			if _, err := one.Do(ctx, http.MethodPost, "/agent/v1/cache/inventory", r, nil); cacheCode(err) != api.CodeBadRequest {
				t.Errorf("a wrong %s: %v", what, err)
			}
		}
	})
}

func TestCacheReachable(t *testing.T) {
	machines := []api.Machine{
		{ID: "a", Online: true, Facts: api.Facts{PeerURL: "https://a:7444"}},
		{ID: "b", Online: true, Facts: api.Facts{PeerURL: "https://b:7444/"}},
		{ID: "asleep", Facts: api.Facts{PeerURL: "https://c:7444"}},
		{ID: "closed", Online: true},
		{ID: "invalid", Online: true, Facts: api.Facts{PeerURL: "https://host/path?x=1"}},
	}
	source := func(id string) api.BlobSource {
		return api.BlobSource{Agent: id, URL: "https://" + id + ":7444/peer/v1/blobs/d", Tier: "ssd"}
	}
	for _, tt := range []struct {
		holders string
		asking  string
		found   bool
		local   bool
		want    []api.BlobSource
	}{
		{"", "a", false, false, nil},
		{"a", "a", true, true, nil},
		{"b a", "a", true, true, []api.BlobSource{source("b")}},
		{"b a", "closed", true, false, []api.BlobSource{source("b"), source("a")}},
		{"asleep closed gone", "a", false, false, nil},
		{"invalid", "a", false, false, nil},
		{"invalid b", "a", true, false, []api.BlobSource{source("b")}},
		{"asleep a closed", "b", true, false, []api.BlobSource{source("a")}},
		{"closed", "closed", true, true, nil},
	} {
		var holders []store.BlobHolder
		for _, id := range strings.Fields(tt.holders) {
			holders = append(holders, store.BlobHolder{Agent: id, Tier: "ssd"})
		}
		got, local, err := cacheReachable(machines, holders, tt.asking, "d")
		if d := cmp.Diff(tt.want, got); d != "" || (err == nil) != tt.found || local != tt.local {
			t.Errorf("%s asks for something that %q have: local=%v (want %v) %v %s", tt.asking, tt.holders, local, tt.local, err, d)
		}
	}
}

func TestCacheHintSignals(t *testing.T) {
	t.Parallel()
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		ctx, token := t.Context(), s.github.Token(t, nil)
		ms := []*cacheMachine{
			s.cacheMachine("one", "https://192.0.2.1:7444"),
			s.cacheMachine("two", "https://192.0.2.2:7444"),
			s.cacheMachine("three", "https://192.0.2.3:7444"),
		}
		slices.SortFunc(ms, func(a, b *cacheMachine) int { return strings.Compare(a.id, b.id) })
		_, writer, reader := ms[0], ms[1], ms[2] // ms[0] is the default tie-break winner.
		push := cachePush("my-org/site", "1001")
		endVM := func(m *cacheMachine, id string) {
			t.Helper()
			if err := s.fleet.End(ctx, id, "done"); err != nil {
				t.Fatal(err)
			}
			m.state.Instances = slices.DeleteFunc(m.state.Instances, func(x api.InstanceStatus) bool { return x.ID == id })
			m.sync()
		}
		coldPick := func(what, want string) {
			t.Helper()
			i, err := s.fleet.Launch(ctx, fleet.Launch{Purpose: api.PurposeGitHub, Size: "runherd-linux", ScaleSetID: "set"})
			if err != nil {
				t.Fatal(err)
			}
			if i.AgentID != want {
				t.Errorf("%s: cold launch picked %q, want %q", what, i.AgentID, want)
			}
			if err := s.fleet.End(ctx, i.ID, "done"); err != nil {
				t.Fatal(err)
			}
			for _, m := range ms {
				m.sync()
			}
		}

		// Commit records a hint for writer.
		vm := writer.confirmed(push)
		writer.save(vm, token, "deps", "data")
		endVM(writer, vm)
		coldPick("after commit", writer.id)

		// Take writer offline for placement so the next checks distinguish reader
		// from the default tie-break winner (ms[0]) since scheduler.Pick treats
		// all hinted machines as equally preferred.
		writer.state.State.Accepting = false
		writer.sync()

		// Miss and remote lookup on reader must not record a hint for reader.
		vm = reader.confirmed(push)
		reader.finds("miss", vm, token, "", "missing")
		got, err := reader.lookup(vm, token, "deps")
		if err != nil || got.Entry == nil || len(got.Sources) != 1 || got.Sources[0].Agent != writer.id {
			t.Fatalf("remote lookup = %+v, %v", got, err)
		}
		endVM(reader, vm)
		coldPick("after miss and remote lookup", ms[0].id)

		// Confirmed local lookup on reader refreshes the hint to reader.
		reader.inventory(api.InventoryRequest{Blobs: []api.BlobState{{Digest: cacheSum("data"), Size: 4, Tier: "ssd"}}})
		vm = reader.confirmed(push)
		reader.finds("local hit", vm, token, "data", "deps")
		endVM(reader, vm)
		coldPick("after local lookup", reader.id)
	})
}

// TestCacheForGitLab shows an administrator what gitlab-runner needs.
func TestCacheForGitLab(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var first api.GitLabCacheResponse
	for _, run := range []string{"first", "restarted"} {
		t.Run(run, func(t *testing.T) {
			s := startServer(t, func(c *config.Server) { c.DataDir = dir })
			show := func(who *httpjson.Client) (out api.GitLabCacheResponse, err error) {
				_, err = who.Do(t.Context(), http.MethodGet, "/api/v1/gitlab/cache", nil, &out)
				return out, err
			}
			got, err := show(s.person(api.RoleAdmin))
			if err != nil {
				t.Fatal(err)
			}
			if run == "first" {
				first = got
			} else if got != first {
				t.Error("the key has changed")
			}
			if got.ServerAddress != "cache.runherd.internal:7470" || got.Bucket != "runherd" || got.Region != "us-east-1" || got.AccessKey == "" || len(got.SecretKey) < 40 {
				t.Errorf("got %+v", got)
			}
			for what, who := range map[string]*httpjson.Client{
				"an operator":                          s.person(api.RoleOperator),
				"a viewer":                             s.person(api.RoleViewer),
				"an administrator of one account only": s.person(api.RoleAdmin, "tgt"),
			} {
				if _, err := show(who); cacheCode(err) != api.CodeForbidden {
					t.Errorf("%s: %v", what, err)
				}
			}
			if _, err := s.machine(run, api.Facts{}).Do(t.Context(), http.MethodGet, "/api/v1/gitlab/cache", nil, nil); cacheCode(err) != api.CodeUnauthorized {
				t.Errorf("a machine: %v", err)
			}
			events, err := s.db.Audit(t.Context(), -1, 100)
			if err != nil || !slices.ContainsFunc(events, func(e *api.AuditEvent) bool { return e.Action == "gitlab.cache.show" && e.Actor == "token:admin" }) {
				t.Errorf("the audit log has %v, %v", events, err)
			}
			sealed, err := s.db.Get(context.WithoutCancel(t.Context()), cacheS3)
			if err != nil || strings.Contains(string(sealed), got.SecretKey.Reveal()) || strings.Contains(string(sealed), got.AccessKey) {
				t.Errorf("the key is not sealed: %v", err)
			}
		})
	}
}

func TestCacheCommitRetryAndConcurrentObjects(t *testing.T) {
	t.Parallel()
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		ctx := t.Context()
		token := s.github.Token(t, nil)
		one, two := s.cacheMachine("one", "https://192.0.2.1:7444"), s.cacheMachine("two", "https://192.0.2.2:7444")
		vm := one.confirmed(cachePush("my-org/site", "1001"))

		// B-M35: retrying commit with identical parameters returns the original entry ID.
		res, err := one.reserve(vm, token, "retry-key")
		if err != nil {
			t.Fatal(err)
		}
		commitReq := api.CacheCommitRequest{Instance: vm, Upload: res.Upload, Digest: cacheSum("payload"), Size: 7}
		var first, retry api.CacheCommitResponse
		if _, err := one.Do(ctx, http.MethodPost, "/agent/v1/cache/commit", commitReq, &first); err != nil {
			t.Fatal(err)
		}
		if _, err := one.Do(ctx, http.MethodPost, "/agent/v1/cache/commit", commitReq, &retry); err != nil {
			t.Fatalf("retried commit failed: %v", err)
		}
		if first.EntryID == 0 || retry.EntryID != first.EntryID {
			t.Fatalf("first=%+v retry=%+v, want identical non-zero EntryID", first, retry)
		}
		bad := commitReq
		bad.Digest = cacheSum("other")
		if _, err := one.Do(ctx, http.MethodPost, "/agent/v1/cache/commit", bad, &retry); cacheCode(err) != api.CodeNotFound {
			t.Fatalf("mismatched retry got %v, want not_found", err)
		}

		// B-M36: concurrent GitLab PUT reservations do not cancel each other.
		const path = "/runherd/project/42/shared-obj"
		r1, err := one.object(http.MethodPut, path, map[string]string{"content-type": "application/octet-stream"})
		if err != nil {
			t.Fatal(err)
		}
		r2, err := two.object(http.MethodPut, path, map[string]string{"content-type": "application/octet-stream"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := two.Do(ctx, http.MethodPost, "/agent/v1/cache/abort", api.CacheAbortRequest{Upload: r2.Upload}, nil); err != nil {
			t.Fatal(err)
		}
		if err := one.commit("", r1.Upload, cacheSum("winner"), 6); err != nil {
			t.Fatalf("first PUT failed after concurrent PUT aborted: %v", err)
		}
		got, err := one.object(http.MethodGet, path, nil)
		if err != nil || got.Entry == nil || got.Entry.Digest != cacheSum("winner") {
			t.Fatalf("GET after survivor commit = %+v, %v", got, err)
		}
	})
}

func TestCacheWriteOnlyTokenNoSharedRead(t *testing.T) {
	t.Parallel()
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		one := s.cacheMachine("one", "")
		otherVM := one.confirmed(cachePush("my-org/other", "2"))
		otherTok := s.github.Token(t, map[string]any{"repository_id": "2"})
		one.save(otherVM, otherTok, "shared-k", "secret-shared")

		siteVM := one.confirmed(cachePush("my-org/site", "1001"))
		writeOnly := s.github.Token(t, map[string]any{"ac": cachetest.Access("refs/heads/main", 2)})
		readOnly := s.github.Token(t, map[string]any{"ac": cachetest.Access("refs/heads/main", 1)})

		one.finds("write-only token must not read shared cache", siteVM, writeOnly, "", "shared-k")
		one.finds("read-only token reads shared cache", siteVM, readOnly, "secret-shared", "shared-k")
	}, func(c *config.Server) {
		c.Cache.Scope = "organization"
	})
}

func TestCacheObjectUnsignedRangeUseCache(t *testing.T) {
	t.Parallel()
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		ctx := t.Context()
		one := s.cacheMachine("one", "")
		const path = "/runherd/project/9/obj"
		r, err := one.object(http.MethodPut, path, map[string]string{"content-type": "application/octet-stream"})
		if err != nil {
			t.Fatal(err)
		}
		if err := one.commit("", r.Upload, cacheSum("data"), 4); err != nil {
			t.Fatal(err)
		}
		used := func() time.Time {
			t.Helper()
			e, err := s.db.CacheEntries(ctx, "project/9", "", 1)
			if err != nil || len(e) != 1 {
				t.Fatalf("entries = %v, %v", e, err)
			}
			return e[0].UsedAt
		}
		backdate := func() time.Time {
			t.Helper()
			if _, err := s.raw.ExecContext(ctx, "UPDATE cache_entries SET used_at = used_at - 7200000"); err != nil {
				t.Fatal(err)
			}
			return used()
		}

		// Single-byte probe does not count as use or hit.
		before := backdate()
		if _, err := one.object(http.MethodGet, path, nil, "range", "bytes=0-0"); err != nil {
			t.Fatal(err)
		}
		if !used().Equal(before) {
			t.Error("bytes=0-0 probe unexpectedly updated used_at")
		}

		// Non-zero-start Range GET updates used_at so unsigned Range cannot bypass retention.
		if _, err := one.object(http.MethodGet, path, nil, "range", "bytes=1-3"); err != nil {
			t.Fatal(err)
		}
		if !used().After(before) {
			t.Error("non-zero-start Range GET did not update used_at")
		}
		s.cache.write(ctx, s.Server)
		if sum, err := s.db.CacheSummary(ctx, 1); err != nil || sum.Hits != 0 || sum.Misses != 0 {
			t.Errorf("summary = %+v, %v, want Hits=0 Misses=0", sum, err)
		}
	})
}

func TestCacheStatsUTCDayBoundary(t *testing.T) {
	t.Parallel()
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		ctx := t.Context()
		t1 := time.Date(2026, 12, 30, 23, 59, 50, 0, time.UTC)
		t2 := time.Date(2026, 12, 31, 0, 0, 10, 0, time.UTC)
		now := t1
		s.cache.now = func() time.Time { return now }
		s.cache.count("my-org/site", 2, 1)

		// Flush after UTC midnight: counts must remain on 2026-12-30.
		now = t2
		s.cache.write(ctx, s.Server)
		var day string
		var hits, misses int64
		if err := s.raw.QueryRowContext(ctx, "SELECT day, hits, misses FROM cache_days WHERE repo = 'my-org/site'").Scan(&day, &hits, &misses); err != nil {
			t.Fatal(err)
		}
		if day != "2026-12-30" || hits != 2 || misses != 1 {
			t.Fatalf("cache_days = (%s, %d, %d), want (2026-12-30, 2, 1)", day, hits, misses)
		}

		// Failed flush retains original day when retried on the next day.
		now = t1
		s.cache.count("my-org/other", 1, 0)
		now = t2
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		s.cache.write(cancelled, s.Server)
		s.cache.write(ctx, s.Server)
		if err := s.raw.QueryRowContext(ctx, "SELECT day, hits, misses FROM cache_days WHERE repo = 'my-org/other'").Scan(&day, &hits, &misses); err != nil {
			t.Fatal(err)
		}
		if day != "2026-12-30" || hits != 1 || misses != 0 {
			t.Fatalf("retried cache_days = (%s, %d, %d), want (2026-12-30, 1, 0)", day, hits, misses)
		}
	})
}

func TestCacheLookupOnlyCounts(t *testing.T) {
	t.Parallel()
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		ctx := t.Context()
		one, token := s.cacheMachine("one", ""), s.github.Token(t, nil)
		vm := one.confirmed(cachePush("my-org/site", "1001"))
		one.save(vm, token, "deps-1", "payload")

		probe := func(key string) (api.CacheLookupResponse, error) {
			var out api.CacheLookupResponse
			_, err := one.Do(ctx, http.MethodPost, "/agent/v1/cache/lookup",
				api.CacheLookupRequest{Instance: vm, Kind: api.CacheActions, RuntimeToken: api.Secret(token), Keys: []string{key}, Version: "v", LookupOnly: true}, &out)
			return out, err
		}

		// Metadata-only probes return hit/miss accurately without counting.
		if got, err := probe("deps-1"); err != nil || got.Entry == nil || got.Entry.Key != "deps-1" {
			t.Fatalf("probe hit = %+v, %v", got, err)
		}
		if got, err := probe("missing"); err != nil || got.Entry != nil {
			t.Fatalf("probe miss = %+v, %v", got, err)
		}
		s.cache.write(ctx, s.Server)
		if n := s.counted(); n != (store.CacheCount{Hits: 0, Misses: 0}) {
			t.Fatalf("after probes only: counted %+v, want {Hits:0 Misses:0}", n)
		}

		// Two-phase restore: probe then real lookup counts exactly once.
		if got, err := probe("deps-1"); err != nil || got.Entry == nil {
			t.Fatalf("second probe hit = %+v, %v", got, err)
		}
		one.finds("restore after probe", vm, token, "payload", "deps-1")
		if got, err := probe("missing"); err != nil || got.Entry != nil {
			t.Fatalf("second probe miss = %+v, %v", got, err)
		}
		one.finds("lookup after probe miss", vm, token, "", "missing")
		s.cache.write(ctx, s.Server)
		if n := s.counted(); n != (store.CacheCount{Hits: 1, Misses: 1}) {
			t.Fatalf("after two-phase lookups: counted %+v, want {Hits:1 Misses:1}", n)
		}

		// Backward compatibility: omitting lookup_only counts normally.
		var rawOut api.CacheLookupResponse
		_, err := one.Do(ctx, http.MethodPost, "/agent/v1/cache/lookup", map[string]any{
			"instance":      vm,
			"kind":          api.CacheActions,
			"runtime_token": token,
			"keys":          []string{"deps-1"},
			"version":       "v",
		}, &rawOut)
		if err != nil || rawOut.Entry == nil {
			t.Fatalf("legacy lookup = %+v, %v", rawOut, err)
		}
		s.cache.write(ctx, s.Server)
		if n := s.counted(); n != (store.CacheCount{Hits: 2, Misses: 1}) {
			t.Fatalf("after legacy lookup: counted %+v, want {Hits:2 Misses:1}", n)
		}
	})
}

func TestCacheVerifyOnly(t *testing.T) {
	t.Parallel()
	cacheTest(t, func(t *testing.T, s *cacheServer) {
		ctx := t.Context()
		one, other := s.cacheMachine("one", ""), s.cacheMachine("two", "")
		token := s.github.Token(t, nil)
		vm := one.confirmed(cachePush("my-org/site", "1001"))
		otherToken := s.github.Token(t, map[string]any{"repository_id": "9999"})
		unreported := one.vm(fleet.Launch{Purpose: api.PurposeGitHub, TargetID: "tgt", ScaleSetID: "set"})
		one.save(vm, token, "deps-1", "payload")

		verify := func(m *cacheMachine, req api.CacheLookupRequest) (api.CacheLookupResponse, error) {
			var out api.CacheLookupResponse
			_, err := m.Do(ctx, http.MethodPost, "/agent/v1/cache/lookup", req, &out)
			return out, err
		}

		// Valid volume VerifyOnly succeeds with explicit Verified=true and no keys/version.
		got, err := verify(one, api.CacheLookupRequest{
			Instance: vm, Kind: api.CacheVolume, RuntimeToken: api.Secret(token), VerifyOnly: true,
		})
		if err != nil || !got.Verified || got.Entry != nil || len(got.Sources) != 0 {
			t.Fatalf("valid verify-only = %+v, %v", got, err)
		}

		// VerifyOnly + LookupOnly still succeeds without returning entries or counting.
		got, err = verify(one, api.CacheLookupRequest{
			Instance: vm, Kind: api.CacheVolume, RuntimeToken: api.Secret(token), VerifyOnly: true, LookupOnly: true,
		})
		if err != nil || !got.Verified || got.Entry != nil {
			t.Fatalf("verify+lookup-only = %+v, %v", got, err)
		}

		// Refusals: bad token, wrong repo token, unreported VM, wrong machine, unknown VM.
		for name, fn := range map[string]func() (api.CacheLookupResponse, error){
			"bad token": func() (api.CacheLookupResponse, error) {
				return verify(one, api.CacheLookupRequest{Instance: vm, Kind: api.CacheVolume, RuntimeToken: "forged", VerifyOnly: true})
			},
			"wrong repo": func() (api.CacheLookupResponse, error) {
				return verify(one, api.CacheLookupRequest{Instance: vm, Kind: api.CacheVolume, RuntimeToken: api.Secret(otherToken), VerifyOnly: true})
			},
			"unreported vm": func() (api.CacheLookupResponse, error) {
				return verify(one, api.CacheLookupRequest{Instance: unreported, Kind: api.CacheVolume, RuntimeToken: api.Secret(token), VerifyOnly: true})
			},
			"wrong machine": func() (api.CacheLookupResponse, error) {
				return verify(other, api.CacheLookupRequest{Instance: vm, Kind: api.CacheVolume, RuntimeToken: api.Secret(token), VerifyOnly: true})
			},
			"unknown vm": func() (api.CacheLookupResponse, error) {
				return verify(one, api.CacheLookupRequest{Instance: "ins_missing", Kind: api.CacheVolume, RuntimeToken: api.Secret(token), VerifyOnly: true})
			},
		} {
			if out, err := fn(); cacheCode(err) != api.CodeForbidden || out.Verified {
				t.Errorf("%s: got out=%+v err=%v, want forbidden and Verified=false", name, out, err)
			}
		}

		// VerifyOnly is restricted to volume cache.
		if out, err := verify(one, api.CacheLookupRequest{
			Instance: vm, Kind: api.CacheActions, RuntimeToken: api.Secret(token), VerifyOnly: true,
		}); cacheCode(err) != api.CodeBadRequest || out.Verified {
			t.Errorf("actions verify-only: got out=%+v err=%v, want bad_request", out, err)
		}

		// Disabled cache disallows VerifyOnly.
		s.cfg.Cache.Disabled = true
		if out, err := verify(one, api.CacheLookupRequest{
			Instance: vm, Kind: api.CacheVolume, RuntimeToken: api.Secret(token), VerifyOnly: true,
		}); cacheCode(err) != api.CodeForbidden || out.Verified {
			t.Errorf("disabled cache verify-only: got out=%+v err=%v, want forbidden", out, err)
		}
		s.cfg.Cache.Disabled = false

		// No hits or misses were counted during any VerifyOnly call.
		s.cache.write(ctx, s.Server)
		if n := s.counted(); n != (store.CacheCount{Hits: 0, Misses: 0}) {
			t.Fatalf("after verify-only calls: counted %+v, want {Hits:0 Misses:0}", n)
		}

		// Normal lookup still authorizes and counts normally.
		one.finds("normal lookup after verify-only", vm, token, "payload", "deps-1")
		s.cache.write(ctx, s.Server)
		if n := s.counted(); n != (store.CacheCount{Hits: 1, Misses: 0}) {
			t.Fatalf("after normal lookup: counted %+v, want {Hits:1 Misses:0}", n)
		}
	})
}
