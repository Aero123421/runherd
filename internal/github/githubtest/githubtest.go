// Package githubtest is a stand-in for GitHub: the REST calls an App makes, the
// runner scale set service, and enough of the job queue to run jobs on fake
// runners. Shapes and status codes follow the tests of
// github.com/actions/scaleset.
package githubtest

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"

	"github.com/Aero123421/runherd/internal/cacheindex/cachetest"
)

// ClientID is the App's client ID.
const ClientID = "Iv1.test"

// Server is a fake GitHub Enterprise Server.
type Server struct {
	*httptest.Server
	// KeyPEM is the App's private key.
	KeyPEM []byte
	// PollTime is how long an empty message poll is held.
	PollTime time.Duration
	// SessionTime is how long a session that nobody closed outlives its last
	// poll.
	SessionTime time.Duration
	// Manifest is the last App manifest that was submitted.
	Manifest map[string]any

	t         testing.TB
	key       *rsa.PrivateKey
	pipes     chan net.Conn // set for servers without a network
	cut       *atomic.Bool  // of the connections made since the last Cut
	mu        sync.Mutex
	cond      *sync.Cond
	nextID    int
	installs  []*install
	groups    []*group
	sets      map[int]*set
	runners   map[int]*runner
	jobs      []*Job
	intercept func(http.ResponseWriter, *http.Request) bool
	lose      func(*http.Request) bool
	code      string // for the App that was just made
	requests  map[string]int
	ids       map[string]int // of repositories, by name

	// connMu guards the rest. It is not mu, because a handler may hold that while it
	// waits for its connection.
	connMu   sync.Mutex
	open     map[net.Conn]bool
	accepted int
}

type install struct {
	id        int
	accountID int
	login     string
	kind      string // Organization, User
	repos     []string
	archived  []string
	suspended bool
}

// group is a runner group. Number 1 always exists.
type group struct {
	id   int
	org  string
	name string
}

type set struct {
	scaleset.RunnerScaleSet
	target   string // org or owner/repo
	session  *scaleset.RunnerScaleSetSession
	polled   time.Time // when the session was last heard of
	messages []message
}

type message struct {
	id   int
	body []any
}

type runner struct {
	id     int
	name   string
	set    *set
	secret string
	online bool
	job    *Job
}

// Job is one job in the queue. Set the exported fields when queueing it.
type Job struct {
	Repo   string // owner/name
	Label  string
	Name   string
	Event  string            // default: push
	Ref    string            // default: refs/heads/main
	Head   string            // repository of the pull request's branch
	Script string            // run by the fake runner
	Always string            // run after that in any case, like a step with the condition always()
	Env    map[string]string // for the script

	id       int
	set      *set
	state    string // queued, available, assigned, running, completed
	result   string
	log      string
	runner   string
	queued   time.Time
	assigned time.Time
	started  time.Time
	finished time.Time
}

// State returns queued, available, assigned, running or completed.
func (s *Server) State(j *Job) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return j.state
}

// New starts a fake GitHub that ends with the test.
func New(t testing.TB) *Server {
	t.Helper()
	s := prepare(t)
	s.StartTLS()
	return s
}

// NewInMemory starts a fake GitHub without a network, for tests that run in fake
// time: package synctest cannot tell whether anything still happens on a real
// connection. Only the client that HTTP returns reaches it.
func NewInMemory(t testing.TB) *Server {
	t.Helper()
	s := prepare(t)
	s.pipes = make(chan net.Conn)
	s.Listener.Close()
	s.Listener = pipeListener{s.pipes, make(chan struct{})}
	s.PollTime = 50 * time.Second // as at GitHub; it costs nothing here
	s.StartTLS()
	s.URL = "https://example.com" // the name in httptest's certificate
	return s
}

var newKey = sync.OnceValues(func() (*rsa.PrivateKey, error) { return rsa.GenerateKey(rand.Reader, 2048) })

func prepare(t testing.TB) *Server {
	key, err := newKey()
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{
		KeyPEM:   pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}),
		PollTime: 2 * time.Second, SessionTime: 5 * time.Minute, t: t, key: key, nextID: 100,
		cut: new(atomic.Bool), sets: map[int]*set{}, runners: map[int]*runner{}, requests: map[string]int{}, ids: map[string]int{}, open: map[net.Conn]bool{},
	}
	s.cond = sync.NewCond(&s.mu)
	s.Server = httptest.NewUnstartedServer(s.routes())
	s.EnableHTTP2 = true
	s.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}} // the client chooses, as at GitHub
	s.Config.ConnState = func(c net.Conn, state http.ConnState) {
		s.connMu.Lock()
		defer s.connMu.Unlock()
		switch state {
		case http.StateNew:
			s.open[c] = true
			s.accepted++
		case http.StateClosed, http.StateHijacked:
			delete(s.open, c)
		}
	}
	t.Cleanup(func() {
		s.CloseClientConnections()
		s.Close()
	})
	return s
}

type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
}

func (l pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l pipeListener) Close() error {
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	return nil
}
func (l pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

// HTTP returns a client like Runherd's own that trusts and reaches this server.
func (s *Server) HTTP() *http.Client {
	pool := x509.NewCertPool()
	pool.AddCert(s.Certificate())
	client := scaleset.NewHTTPClient(scaleset.HTTPClientConfig{RootCAs: pool})
	tr := client.Transport.(*http.Transport)
	if s.pipes != nil {
		tr.Proxy = nil
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			ours, theirs := net.Pipe()
			select {
			case s.pipes <- theirs:
				s.mu.Lock()
				defer s.mu.Unlock()
				return &line{Conn: ours, cut: s.cut}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	s.t.Cleanup(tr.CloseIdleConnections)
	return client
}

// Cut makes all connections go dead without a word, as when a router forgets
// them. New ones work. It is for servers in memory.
func (s *Server) Cut() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cut.Store(true)
	s.cut = new(atomic.Bool)
}

// line is a connection that can go dead: what is written to it is lost, and
// nothing arrives any more.
type line struct {
	net.Conn
	cut *atomic.Bool
}

func (l *line) Read(b []byte) (int, error) {
	for {
		n, err := l.Conn.Read(b)
		if err != nil || !l.cut.Load() {
			return n, err
		}
	}
}

func (l *line) Write(b []byte) (int, error) {
	if l.cut.Load() {
		return len(b), nil
	}
	return l.Conn.Write(b)
}

// CAPEM is the certificate clients must trust.
func (s *Server) CAPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
}

// Intercept lets fn answer requests in place of the fake. It returns false for
// those it leaves alone. Nil ends it.
func (s *Server) Intercept(fn func(http.ResponseWriter, *http.Request) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.intercept = fn
}

// Fail makes requests fail with the status fn returns. 0 lets one through.
func (s *Server) Fail(fn func(*http.Request) int) {
	if fn == nil {
		s.Intercept(nil)
		return
	}
	s.Intercept(func(w http.ResponseWriter, r *http.Request) bool {
		status := fn(r)
		if status != 0 {
			reply(w, status, map[string]string{"message": "made to fail"})
		}
		return status != 0
	})
}

// Lose drops the answers to requests that fn picks, after the fake has done what
// they ask for.
func (s *Server) Lose(fn func(*http.Request) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lose = fn
}

// Requests returns how many requests came since the last call, by pattern.
func (s *Server) Requests() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.requests
	s.requests = map[string]int{}
	return out
}

// Connections returns how many connections are open and how many there were.
func (s *Server) Connections() (open, accepted int) {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	return len(s.open), s.accepted
}

// Install puts the App on an account. kind is Organization or User; repos are
// full names. Reinstalling on the same account yields a new installation ID
// while keeping the same account ID, matching GitHub.
func (s *Server) Install(login, kind string, repos ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	acct := s.ids["account:"+login]
	if acct == 0 {
		acct = s.nextID
		s.ids["account:"+login] = acct
	}
	s.installs = append(s.installs, &install{id: s.nextID, accountID: acct, login: login, kind: kind, repos: repos})
}

// Uninstall takes the App off an account.
func (s *Server) Uninstall(login string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.installs = slices.DeleteFunc(s.installs, func(i *install) bool { return i.login == login })
}

// change runs fn on the installation of an account.
func (s *Server) change(login string, fn func(*install)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, i := range s.installs {
		if i.login == login {
			fn(i)
		}
	}
}

// Suspend suspends the App on an account, or lifts that.
func (s *Server) Suspend(login string, yes bool) {
	s.change(login, func(i *install) { i.suspended = yes })
}

// Repos changes the repositories of an account that the App may see.
func (s *Server) Repos(login string, repos ...string) {
	s.change(login, func(i *install) { i.repos = repos })
}

// RecreateRepo assigns a new immutable repository ID to repo while keeping its
// full name (and any existing scale sets registered under that name), matching
// deleting and recreating a repository on GitHub.
func (s *Server) RecreateRepo(repo string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	s.ids[repo] = s.nextID
}

// Archive makes a repository read-only.
func (s *Server) Archive(login, repo string) {
	s.change(login, func(i *install) { i.archived = append(i.archived, repo) })
}

// Rename gives a repository or an organization another name.
func (s *Server) Rename(from, to string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, i := range s.installs {
		if i.login == from {
			i.login = to
		}
		for n := range i.repos {
			if i.repos[n] == from {
				i.repos[n] = to
				s.ids[to] = s.ids[from]
				delete(s.ids, from)
			}
		}
	}
	for _, v := range s.sets {
		if v.target == from {
			v.target = to
		}
	}
}

// AddGroup makes a runner group in an organization.
func (s *Server) AddGroup(org, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	s.groups = append(s.groups, &group{s.nextID, org, name})
}

// RemoveGroup deletes a runner group. Its scale sets move to the default group.
func (s *Server) RemoveGroup(org, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.groups = slices.DeleteFunc(s.groups, func(g *group) bool {
		if g.org != org || g.name != name {
			return false
		}
		for _, v := range s.sets {
			if v.RunnerGroupID == g.id {
				v.RunnerGroupID = 1
			}
		}
		return true
	})
}

// RemoveSet deletes a scale set, as a person can do on the website. Its jobs go
// back to the queue.
func (s *Server) RemoveSet(target, label string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.sets {
		if v.target == target && v.Name == label {
			s.removeSet(v)
		}
	}
}

func (s *Server) removeSet(v *set) {
	delete(s.sets, v.ID)
	for _, j := range s.jobs {
		if j.set == v && (j.state == "available" || j.state == "assigned") {
			j.set, j.state = nil, "queued"
		}
	}
	for id, r := range s.runners {
		if r.set == v && r.job == nil {
			delete(s.runners, id)
		}
	}
	s.offer()
	s.cond.Broadcast()
}

// RemoveRunner deletes a runner, as a person can do on the website.
func (s *Server) RemoveRunner(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, r := range s.runners {
		if r.name == name {
			delete(s.runners, id)
		}
	}
	s.cond.Broadcast()
}

// Queue adds a job. It waits like at GitHub until a matching scale set exists.
func (s *Server) Queue(j *Job) *Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	j.id, j.state, j.queued = s.nextID, "queued", time.Now()
	if j.Event == "" {
		j.Event = "push"
	}
	if j.Ref == "" {
		j.Ref = "refs/heads/main"
	}
	s.jobs = append(s.jobs, j)
	s.offer()
	return j
}

// Cancel ends a job from GitHub's side.
func (s *Server) Cancel(j *Job) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.complete(j, "canceled")
}

// Requeue takes an assigned job back because no runner picked it up in time, and
// offers it again under the same number, all in one message.
func (s *Server) Requeue(j *Job) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j.state != "assigned" {
		s.t.Errorf("a job that is %s cannot be put back", j.state)
		return
	}
	j.state, j.finished = "available", time.Now()
	s.send(j.set,
		scaleset.JobAvailable{JobMessageBase: base(j, scaleset.MessageTypeJobAvailable)},
		scaleset.JobCompleted{Result: "canceled", JobMessageBase: base(j, scaleset.MessageTypeJobCompleted)})
}

// Wait returns the result and log of a job once it is completed.
func (s *Server) Wait(j *Job, timeout time.Duration) (result, log string) {
	s.t.Helper()
	s.WaitFor(fmt.Sprintf("job %q to complete", j.Name), timeout, func() bool { return j.state == "completed" })
	s.mu.Lock()
	defer s.mu.Unlock()
	return j.result, j.log
}

// WaitFor waits until cond holds. cond may look at jobs, runs under the lock and
// must not call other methods.
func (s *Server) WaitFor(what string, timeout time.Duration, cond func() bool) {
	s.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		s.mu.Lock()
		ok := cond()
		s.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("gave up waiting for %s after %v; jobs: %s", what, timeout, s.describe())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (s *Server) describe() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for _, j := range s.jobs {
		fmt.Fprintf(&b, "\n  %s %s %s runner=%q result=%q\n%s", j.Repo, j.Name, j.state, j.runner, j.result, j.log)
	}
	return b.String()
}

// Runners returns the names of all registered runners.
func (s *Server) Runners() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.runners {
		out = append(out, r.name)
	}
	slices.Sort(out)
	return out
}

// Sessions returns "target label owner" for every open session.
func (s *Server) Sessions() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, v := range s.sets {
		if v.session != nil {
			out = append(out, v.target+" "+v.Name+" "+v.session.OwnerName)
		}
	}
	slices.Sort(out)
	return out
}

// Hold gives a scale set a session of somebody else that stays, or ends it.
func (s *Server) Hold(target, label string, yes bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.sets {
		if v.target == target && v.Name == label {
			v.session = nil
			if yes {
				v.session, v.polled = &scaleset.RunnerScaleSetSession{OwnerName: "somebody else"}, time.Now().AddDate(1, 0, 0)
			}
		}
	}
	s.cond.Broadcast()
}

// ScaleSets returns "target label" for every scale set.
func (s *Server) ScaleSets() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, v := range s.sets {
		out = append(out, v.target+" "+v.Name)
	}
	slices.Sort(out)
	return out
}

// ExpireTokens makes GitHub refuse the message tokens it has given out.
func (s *Server) ExpireTokens() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.sets {
		if v.session != nil {
			v.session.MessageQueueAccessToken = uuid.NewString()
		}
	}
	s.cond.Broadcast()
}

// DropSessions forgets all sessions without telling anyone.
func (s *Server) DropSessions() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.sets {
		v.session = nil
	}
	s.cond.Broadcast()
}

func base(j *Job, kind scaleset.MessageType) scaleset.JobMessageBase {
	owner, repo, _ := strings.Cut(j.Repo, "/")
	return scaleset.JobMessageBase{
		JobMessageType:  scaleset.JobMessageType{MessageType: kind},
		RunnerRequestID: int64(j.id), OwnerName: owner, RepositoryName: repo, JobID: strconv.Itoa(j.id),
		JobDisplayName: j.Name, JobWorkflowRef: j.Repo + "/.github/workflows/ci.yml@" + j.Ref, WorkflowRunID: int64(j.id) * 10,
		EventName: j.Event, RequestLabels: []string{j.Label}, QueueTime: j.queued,
		ScaleSetAssignTime: j.assigned, RunnerAssignTime: j.started, FinishTime: j.finished,
	}
}

// offer matches queued jobs with scale sets. Repository sets come first.
func (s *Server) offer() {
	for _, j := range s.jobs {
		if j.state != "queued" {
			continue
		}
		owner, _, _ := strings.Cut(j.Repo, "/")
		for _, target := range []string{j.Repo, owner} {
			for _, v := range s.sets {
				if j.state == "queued" && v.target == target && slices.ContainsFunc(v.Labels, func(l scaleset.Label) bool { return l.Name == j.Label }) {
					j.set, j.state = v, "available"
					s.send(v, scaleset.JobAvailable{JobMessageBase: base(j, scaleset.MessageTypeJobAvailable)})
				}
			}
		}
	}
}

func (s *Server) send(v *set, body ...any) {
	s.nextID++
	v.messages = append(v.messages, message{id: s.nextID, body: body})
	s.cond.Broadcast()
}

// dispatch gives assigned jobs to idle runners.
func (s *Server) dispatch(v *set) {
	for _, j := range s.jobs {
		if j.set != v || j.state != "assigned" {
			continue
		}
		for _, r := range s.runners {
			if r.set == v && r.online && r.job == nil {
				r.job, j.state, j.runner, j.started = j, "running", r.name, time.Now()
				s.send(v, scaleset.JobStarted{RunnerID: r.id, RunnerName: r.name, JobMessageBase: base(j, scaleset.MessageTypeJobStarted)})
				break
			}
		}
	}
	s.cond.Broadcast()
}

func (s *Server) complete(j *Job, result string) {
	if j.state == "completed" {
		return
	}
	known := j.set != nil && j.state != "available"
	j.state, j.result, j.finished = "completed", result, time.Now()
	if known {
		m := scaleset.JobCompleted{Result: result, RunnerName: j.runner, JobMessageBase: base(j, scaleset.MessageTypeJobCompleted)}
		for id, r := range s.runners {
			if r.job == j {
				m.RunnerID = r.id
				delete(s.runners, id) // ephemeral
			}
		}
		s.send(j.set, m)
	}
	s.cond.Broadcast()
}

func (s *Server) statistics(v *set) *scaleset.RunnerScaleSetStatistic {
	st := &scaleset.RunnerScaleSetStatistic{}
	for _, j := range s.jobs {
		if j.set != v {
			continue
		}
		switch j.state {
		case "available":
			st.TotalAvailableJobs++
		case "assigned":
			st.TotalAssignedJobs++
		case "running":
			st.TotalAssignedJobs++
			st.TotalRunningJobs++
		}
	}
	for _, r := range s.runners {
		if r.set != v {
			continue
		}
		st.TotalRegisteredRunners++
		switch {
		case r.job != nil:
			st.TotalBusyRunners++
		case r.online:
			st.TotalIdleRunners++
		}
	}
	return st
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	handle := func(pattern string, fn func(w http.ResponseWriter, r *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			s.mu.Lock()
			s.requests[pattern]++
			intercept, lose := s.intercept, s.lose
			s.mu.Unlock()
			if intercept != nil && intercept(w, r) {
				return
			}
			if lose != nil && lose(r) {
				fn(httptest.NewRecorder(), r)
				panic(http.ErrAbortHandler)
			}
			fn(w, r)
		})
	}

	// The App.
	handle("GET /api/v3/app/installations", s.asApp(s.listInstallations))
	handle("POST /api/v3/app/installations/{id}/access_tokens", s.asApp(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, in := range s.installs {
			if strconv.Itoa(in.id) != r.PathValue("id") {
				continue
			}
			if in.suspended {
				reply(w, http.StatusForbidden, map[string]string{"message": "This installation has been suspended"})
				return
			}
			reply(w, http.StatusCreated, map[string]any{"token": "ghs_" + r.PathValue("id"), "expires_at": time.Now().Add(time.Hour)})
			return
		}
		reply(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
	}))
	handle("POST /settings/apps/new", s.submitManifest)
	handle("POST /organizations/{org}/settings/apps/new", s.submitManifest)
	handle("POST /api/v3/app-manifests/{code}/conversions", s.convertManifest)
	handle("GET /api/v3/installation/repositories", s.listRepositories)
	handle("GET /api/v3/repos/{owner}/{repo}/actions/workflows", func(w http.ResponseWriter, r *http.Request) {
		n := 1
		if strings.Contains(r.PathValue("repo"), "no-ci") {
			n = 0
		}
		reply(w, http.StatusOK, map[string]any{"total_count": n, "workflows": []any{}})
	})
	handle("POST /api/v3/orgs/{org}/actions/runners/registration-token", s.registrationToken)
	handle("POST /api/v3/repos/{owner}/{repo}/actions/runners/registration-token", s.registrationToken)
	handle("POST /api/v3/actions/runner-registration", s.registration)

	// The scale set service.
	const sets = "/tenant/_apis/runtime/runnerscalesets"
	handle("GET "+sets, s.findSet)
	handle("POST "+sets, s.createSet)
	handle("GET "+sets+"/{id}", s.withSet(func(w http.ResponseWriter, r *http.Request, v *set) {
		out := v.RunnerScaleSet
		out.Statistics = s.statistics(v)
		reply(w, http.StatusOK, out)
	}))
	handle("PATCH "+sets+"/{id}", s.withSet(s.updateSet))
	handle("DELETE "+sets+"/{id}", s.withSet(func(w http.ResponseWriter, r *http.Request, v *set) {
		s.removeSet(v)
		w.WriteHeader(http.StatusNoContent)
	}))
	handle("GET /tenant/_apis/runtime/runnergroups/", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		out := scaleset.RunnerGroupList{RunnerGroups: []scaleset.RunnerGroup{}}
		for _, g := range s.groups {
			if g.org == target(r) && g.name == r.FormValue("groupName") {
				out.RunnerGroups = append(out.RunnerGroups, scaleset.RunnerGroup{ID: g.id, Name: g.name})
			}
		}
		out.Count = len(out.RunnerGroups)
		reply(w, http.StatusOK, out)
	})
	handle("POST "+sets+"/{id}/sessions", s.withSet(s.openSession))
	handle("PATCH "+sets+"/{id}/sessions/{session}", s.withSet(func(w http.ResponseWriter, r *http.Request, v *set) {
		if v.session == nil || v.session.SessionID.String() != r.PathValue("session") {
			reply(w, http.StatusNotFound, exception("session not found"))
			return
		}
		v.session.MessageQueueAccessToken, v.polled = uuid.NewString(), time.Now()
		reply(w, http.StatusOK, v.session)
	}))
	handle("DELETE "+sets+"/{id}/sessions/{session}", s.withSet(func(w http.ResponseWriter, r *http.Request, v *set) {
		if v.session != nil && v.session.SessionID.String() == r.PathValue("session") {
			v.session = nil
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	handle("POST "+sets+"/{id}/acquirejobs", s.withSet(s.acquire))
	handle("POST "+sets+"/{id}/generatejitconfig", s.withSet(s.generateJIT))
	handle("GET /queue/{id}", s.poll)
	handle("DELETE /queue/{id}/{message}", s.ack)
	handle("GET /tenant/_apis/distributedtask/pools/0/agents", s.findRunner)
	handle("DELETE /tenant/_apis/distributedtask/pools/0/agents/{id}", s.removeRunner)

	// The fake runner.
	handle("POST /runner/job", s.runnerJob)
	handle("POST /runner/result", s.runnerResult)

	// Whoever wants to check the token of a job.
	handle("GET "+issuerPath+"/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, map[string]string{"issuer": s.URL + issuerPath, "jwks_uri": s.URL + issuerPath + "/.well-known/jwks"})
	})
	handle("GET "+issuerPath+"/.well-known/jwks", func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &s.key.PublicKey, KeyID: "one", Algorithm: "RS256", Use: "sig"}}})
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.t.Errorf("unexpected request to GitHub: %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	})
	return mux
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func exception(message string) map[string]string {
	return map[string]string{"typeName": "GitHub.Actions.Runtime.WebApi.Exception", "message": message}
}

func (s *Server) listInstallations(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	page, _ := strconv.Atoi(r.FormValue("page"))
	out := []any{}
	// One per page, to exercise paging.
	if page = max(page, 1); page <= len(s.installs) {
		in := s.installs[page-1]
		entry := map[string]any{"id": in.id, "target_type": in.kind, "account": map[string]any{"id": in.accountID, "login": in.login}}
		if in.suspended {
			entry["suspended_at"] = "2000-01-01T00:00:00Z"
		}
		out = append(out, entry)
		if page < len(s.installs) {
			w.Header().Set("Link", fmt.Sprintf(`<%s/api/v3/app/installations?per_page=100&page=%d>; rel="next"`, s.URL, page+1))
		}
	}
	reply(w, http.StatusOK, out)
}

func (s *Server) listRepositories(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, in := range s.installs {
		if r.Header.Get("Authorization") == fmt.Sprintf("Bearer ghs_%d", in.id) && !in.suspended {
			repos := []any{}
			for _, name := range in.repos {
				repos = append(repos, map[string]any{
					"id": s.repoID(name), "full_name": name, "pushed_at": "1999-01-01T00:00:00Z", "archived": slices.Contains(in.archived, name),
				})
			}
			reply(w, http.StatusOK, map[string]any{"total_count": len(repos), "repositories": repos})
			return
		}
	}
	reply(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
}

// repoID returns the number of a repository. s.mu is held.
func (s *Server) repoID(name string) int {
	if s.ids[name] == 0 {
		s.nextID++
		s.ids[name] = s.nextID
	}
	return s.ids[name]
}

func (s *Server) registrationToken(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	target := r.PathValue("org")
	if target == "" {
		target = r.PathValue("owner") + "/" + r.PathValue("repo")
	}
	for _, in := range s.installs {
		if r.Header.Get("Authorization") != fmt.Sprintf("Bearer ghs_%d", in.id) || in.suspended {
			continue
		}
		if in.login != target && !slices.Contains(in.repos, target) {
			reply(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		reply(w, http.StatusCreated, map[string]any{"token": "registration", "expires_at": time.Now().Add(time.Hour)})
		return
	}
	reply(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
}

func (s *Server) registration(w http.ResponseWriter, r *http.Request) {
	var in struct{ URL string }
	if json.NewDecoder(r.Body).Decode(&in) != nil || r.Header.Get("Authorization") != "RemoteAuth registration" {
		reply(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
		return
	}
	target := strings.TrimPrefix(in.URL, s.URL+"/")
	claims := fmt.Sprintf(`{"exp":%d,"target":%q}`, time.Now().Add(time.Hour).Unix(), target)
	b64 := base64.RawURLEncoding.EncodeToString
	reply(w, http.StatusOK, map[string]string{
		"url": s.URL + "/tenant/", "token": b64([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + b64([]byte(claims)) + "." + b64([]byte("signature")),
	})
}

// target reads which organization or repository an admin token is for.
func target(r *http.Request) string {
	parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
	if len(parts) != 3 {
		return ""
	}
	b, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var c struct{ Target string }
	_ = json.Unmarshal(b, &c)
	return c.Target
}

func (s *Server) findSet(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []scaleset.RunnerScaleSet{}
	for _, v := range s.sets {
		if v.target == target(r) && (r.FormValue("name") == "" || r.FormValue("name") == v.Name) && strconv.Itoa(v.RunnerGroupID) == r.FormValue("runnerGroupId") {
			out = append(out, v.RunnerScaleSet)
		}
	}
	reply(w, http.StatusOK, map[string]any{"count": len(out), "value": out})
}

func (s *Server) createSet(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := &set{target: target(r)}
	if err := json.NewDecoder(r.Body).Decode(&v.RunnerScaleSet); err != nil || v.target == "" {
		reply(w, http.StatusBadRequest, exception("bad request"))
		return
	}
	for _, other := range s.sets {
		if other.target == v.target && other.Name == v.Name && other.RunnerGroupID == v.RunnerGroupID {
			reply(w, http.StatusConflict, exception("a scale set with this name exists already"))
			return
		}
	}
	s.nextID++
	v.ID, v.CreatedOn = s.nextID, time.Now()
	s.sets[v.ID] = v
	s.offer()
	reply(w, http.StatusOK, v.RunnerScaleSet)
}

func (s *Server) updateSet(w http.ResponseWriter, r *http.Request, v *set) {
	id := v.ID
	if err := json.NewDecoder(r.Body).Decode(&v.RunnerScaleSet); err != nil {
		reply(w, http.StatusBadRequest, exception("bad request"))
		return
	}
	v.ID = id
	reply(w, http.StatusOK, v.RunnerScaleSet)
}

func (s *Server) withSet(fn func(http.ResponseWriter, *http.Request, *set)) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		n, _ := strconv.Atoi(r.PathValue("id"))
		v := s.sets[n]
		if v == nil {
			reply(w, http.StatusNotFound, exception("scale set not found"))
			return
		}
		fn(w, r, v)
	}
}

func (s *Server) openSession(w http.ResponseWriter, r *http.Request, v *set) {
	if v.session != nil && time.Since(v.polled) < s.SessionTime {
		reply(w, http.StatusConflict, exception("The runner scale set "+v.Name+" already has an active session for owner "+v.session.OwnerName+"."))
		return
	}
	var in scaleset.RunnerScaleSetSession
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		reply(w, http.StatusBadRequest, exception("bad request"))
		return
	}
	v.polled = time.Now()
	v.session = &scaleset.RunnerScaleSetSession{
		SessionID: uuid.New(), OwnerName: in.OwnerName, RunnerScaleSet: &v.RunnerScaleSet,
		MessageQueueURL: fmt.Sprintf("%s/queue/%d", s.URL, v.ID), MessageQueueAccessToken: uuid.NewString(),
		Statistics: s.statistics(v),
	}
	reply(w, http.StatusOK, v.session)
}

// queue finds the scale set of a message request and checks its token.
func (s *Server) queue(w http.ResponseWriter, r *http.Request) *set {
	n, _ := strconv.Atoi(r.PathValue("id"))
	v := s.sets[n]
	if v == nil || v.session == nil || r.Header.Get("Authorization") != "Bearer "+v.session.MessageQueueAccessToken {
		reply(w, http.StatusUnauthorized, exception("token expired"))
		return nil
	}
	return v
}

// wake lets the handlers that wait look again. Without the lock, one that is just
// about to wait would miss it.
func (s *Server) wake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cond.Broadcast()
}

func (s *Server) poll(w http.ResponseWriter, r *http.Request) {
	last, _ := strconv.Atoi(r.FormValue("lastMessageId"))
	timeout := time.AfterFunc(s.PollTime, s.wake)
	defer timeout.Stop()
	defer context.AfterFunc(r.Context(), s.wake)()
	deadline := time.Now().Add(s.PollTime)
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		v := s.queue(w, r)
		if v == nil {
			return
		}
		v.polled = time.Now()
		for _, m := range v.messages {
			if m.id > last {
				body, _ := json.Marshal(m.body)
				reply(w, http.StatusOK, map[string]any{
					"messageId": m.id, "messageType": "RunnerScaleSetJobMessages", "body": string(body), "statistics": s.statistics(v),
				})
				return
			}
		}
		if !time.Now().Before(deadline) || r.Context().Err() != nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		s.cond.Wait()
	}
}

func (s *Server) ack(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.queue(w, r)
	if v == nil {
		return
	}
	id, _ := strconv.Atoi(r.PathValue("message"))
	v.messages = slices.DeleteFunc(v.messages, func(m message) bool { return m.id == id })
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) acquire(w http.ResponseWriter, r *http.Request, v *set) {
	if v.session == nil || r.Header.Get("Authorization") != "Bearer "+v.session.MessageQueueAccessToken {
		reply(w, http.StatusUnauthorized, exception("token expired"))
		return
	}
	var ids []int64
	if err := json.NewDecoder(r.Body).Decode(&ids); err != nil {
		reply(w, http.StatusBadRequest, exception("bad request"))
		return
	}
	got := []int64{}
	for _, j := range s.jobs {
		if j.set == v && j.state == "available" && slices.Contains(ids, int64(j.id)) {
			j.state, j.assigned = "assigned", time.Now()
			got = append(got, int64(j.id))
			s.send(v, scaleset.JobAssigned{JobMessageBase: base(j, scaleset.MessageTypeJobAssigned)})
		}
	}
	s.dispatch(v)
	reply(w, http.StatusOK, map[string]any{"count": len(got), "value": got})
}

// jit is what the fake runner finds in its configuration.
type jit struct {
	URL    string `json:"url"`
	Runner int    `json:"runner"`
	Secret string `json:"secret"`
}

func (s *Server) generateJIT(w http.ResponseWriter, r *http.Request, v *set) {
	var in scaleset.RunnerScaleSetJitRunnerSetting
	// An interrupted request must not leave a runner with no name to look up.
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Name == "" {
		reply(w, http.StatusBadRequest, exception("bad request"))
		return
	}
	for _, other := range s.runners {
		if other.name == in.Name {
			reply(w, http.StatusConflict, map[string]string{"typeName": "GitHub.DistributedTask.WebApi.TaskAgentExistsException, AgentExistsException", "message": "runner exists"})
			return
		}
	}
	s.nextID++
	n := &runner{id: s.nextID, name: in.Name, set: v, secret: uuid.NewString()}
	s.runners[n.id] = n
	b, _ := json.Marshal(jit{s.URL, n.id, n.secret})
	reply(w, http.StatusOK, scaleset.RunnerScaleSetJitRunnerConfig{
		Runner:           &scaleset.RunnerReference{ID: n.id, Name: n.name, RunnerScaleSetID: v.ID},
		EncodedJITConfig: base64.StdEncoding.EncodeToString(b),
	})
}

func (s *Server) findRunner(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []scaleset.RunnerReference{}
	for _, n := range s.runners {
		if n.name == r.FormValue("agentName") {
			out = append(out, scaleset.RunnerReference{ID: n.id, Name: n.name, RunnerScaleSetID: n.set.ID})
		}
	}
	reply(w, http.StatusOK, map[string]any{"count": len(out), "value": out})
}

func (s *Server) removeRunner(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, _ := strconv.Atoi(r.PathValue("id"))
	n := s.runners[id]
	switch {
	case n == nil:
		reply(w, http.StatusNotFound, map[string]string{"typeName": "GitHub.DistributedTask.WebApi.TaskAgentNotFoundException, AgentNotFoundException", "message": "runner not found"})
	case n.job != nil:
		reply(w, http.StatusBadRequest, map[string]string{"typeName": "GitHub.DistributedTask.WebApi.TaskAgentJobStillRunningException, JobStillRunningException", "message": "job still running"})
	default:
		delete(s.runners, id)
		s.cond.Broadcast()
		w.WriteHeader(http.StatusNoContent)
	}
}

// issuerPath is where GitHub Enterprise Server says who signs the tokens of jobs.
const issuerPath = "/_services/token"

// token is what a job shows to the cache. It opens the cache of the job's own ref,
// and for reading that of the default branch, which is main everywhere.
func (s *Server) token(j *Job) string {
	access := cachetest.Access(j.Ref, 3)
	if j.Ref != "refs/heads/main" {
		access = cachetest.Access(j.Ref, 3, "refs/heads/main", 1)
	}
	return cachetest.Sign(s.t, jose.RS256, jose.JSONWebKey{Key: s.key, KeyID: "one"}, map[string]any{
		"iss": s.URL + issuerPath, "nbf": time.Now().Add(-time.Minute).Unix(), "exp": time.Now().Add(time.Hour).Unix(),
		"repository_id": strconv.Itoa(s.repoID(j.Repo)), "ac": access,
	}, nil)
}

// JobMessage is what a fake runner gets to do.
type JobMessage struct {
	ID       int               `json:"id"`
	Repo     string            `json:"repo"`
	RepoID   int               `json:"repo_id"`
	Token    string            `json:"token"`
	Head     string            `json:"head"`
	Name     string            `json:"name"`
	Event    string            `json:"event"`
	Ref      string            `json:"ref"`
	RunID    string            `json:"run_id"`
	Workflow string            `json:"workflow"`
	Script   string            `json:"script"`
	Always   string            `json:"always"`
	Env      map[string]string `json:"env"`
}

func (s *Server) auth(r *http.Request) *runner {
	id, _ := strconv.Atoi(r.Header.Get("X-Runner"))
	n := s.runners[id]
	if n == nil || n.secret != r.Header.Get("X-Secret") {
		return nil
	}
	return n
}

func (s *Server) runnerJob(w http.ResponseWriter, r *http.Request) {
	timeout := time.AfterFunc(time.Second, s.wake)
	defer timeout.Stop()
	defer context.AfterFunc(r.Context(), s.wake)()
	deadline := time.Now().Add(time.Second)
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		n := s.auth(r)
		if n == nil {
			reply(w, http.StatusUnauthorized, exception("the runner registration has been deleted"))
			return
		}
		if !n.online {
			n.online = true
			s.dispatch(n.set)
		}
		if j := n.job; j != nil {
			reply(w, http.StatusOK, JobMessage{
				ID: j.id, Repo: j.Repo, RepoID: s.repoID(j.Repo), Token: s.token(j), Head: j.Head, Name: j.Name, Event: j.Event, Ref: j.Ref, RunID: strconv.Itoa(j.id * 10),
				Workflow: "CI", Script: j.Script, Always: j.Always, Env: j.Env,
			})
			return
		}
		if !time.Now().Before(deadline) || r.Context().Err() != nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		s.cond.Wait()
	}
}

func (s *Server) runnerResult(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.auth(r)
	var in struct{ Result, Log string }
	if n == nil || n.job == nil || json.NewDecoder(r.Body).Decode(&in) != nil {
		reply(w, http.StatusUnauthorized, exception("the runner registration has been deleted"))
		return
	}
	n.job.log = in.Log
	s.complete(n.job, in.Result)
	w.WriteHeader(http.StatusNoContent)
}

// asApp lets requests through that are signed with the App's key.
func (s *Server) asApp(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		cut := strings.LastIndexByte(token, '.')
		sig, err := base64.RawURLEncoding.DecodeString(token[cut+1:])
		if cut > 0 && err == nil {
			sum := sha256.Sum256([]byte(token[:cut]))
			err = rsa.VerifyPKCS1v15(&s.key.PublicKey, crypto.SHA256, sum[:], sig)
		}
		if cut <= 0 || err != nil {
			reply(w, http.StatusUnauthorized, map[string]string{"message": "A JSON web token could not be decoded"})
			return
		}
		fn(w, r)
	}
}

// submitManifest does what GitHub does once the person has confirmed the new
// App: it sends the browser back with a code.
func (s *Server) submitManifest(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Manifest = nil
	if err := json.Unmarshal([]byte(r.PostFormValue("manifest")), &s.Manifest); err != nil {
		http.Error(w, "the manifest is not JSON", http.StatusUnprocessableEntity)
		return
	}
	back, _ := s.Manifest["redirect_url"].(string)
	s.code = uuid.NewString()
	http.Redirect(w, r, back+"?"+url.Values{"code": {s.code}, "state": {r.URL.Query().Get("state")}}.Encode(), http.StatusFound)
}

// Code returns a code for a new App, as the browser of a person brings it back.
func (s *Server) Code() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.code = uuid.NewString()
	return s.code
}

func (s *Server) convertManifest(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.code == "" || r.PathValue("code") != s.code {
		reply(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	s.code = "" // it works once
	reply(w, http.StatusCreated, map[string]any{
		"id": 4711, "slug": "runherd-test", "client_id": ClientID, "name": "Runherd test", "html_url": s.URL + "/github-apps/runherd-test",
		"pem": string(s.KeyPEM), "client_secret": "unused", "webhook_secret": nil,
	})
}
