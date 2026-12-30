// Package githubtest is a stand-in for GitHub: the REST calls an App makes, the
// runner scale set service, and enough of the job queue to run jobs on fake
// runners. Shapes and status codes follow the tests of
// github.com/actions/scaleset.
package githubtest

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/google/uuid"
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

	t        testing.TB
	mu       sync.Mutex
	cond     *sync.Cond
	nextID   int
	installs []*install
	sets     map[int]*set
	runners  map[int]*runner
	jobs     []*Job
	fail     func(*http.Request) int
}

type install struct {
	id    int
	login string
	kind  string // Organization, User
	repos []string
}

type set struct {
	scaleset.RunnerScaleSet
	target   string // org or owner/repo
	session  *scaleset.RunnerScaleSetSession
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
	Env    map[string]string // for the script

	id      int
	set     *set
	state   string // queued, available, assigned, running, completed
	result  string
	log     string
	runner  string
	queued  time.Time
	started time.Time
}

// New starts a fake GitHub that ends with the test.
func New(t testing.TB) *Server {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{
		KeyPEM:   pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}),
		PollTime: 2 * time.Second, t: t, nextID: 100, sets: map[int]*set{}, runners: map[int]*runner{},
	}
	s.cond = sync.NewCond(&s.mu)
	s.Server = httptest.NewTLSServer(s.routes())
	t.Cleanup(func() {
		s.CloseClientConnections()
		s.Close()
	})
	return s
}

// CAPEM is the certificate clients must trust.
func (s *Server) CAPEM() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
}

// Fail makes requests fail with the status fn returns. 0 lets one through.
func (s *Server) Fail(fn func(*http.Request) int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = fn
}

// Install puts the App on an account. kind is Organization or User; repos are
// full names.
func (s *Server) Install(login, kind string, repos ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	s.installs = append(s.installs, &install{id: s.nextID, login: login, kind: kind, repos: repos})
}

// Uninstall takes the App off an account.
func (s *Server) Uninstall(login string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.installs = slices.DeleteFunc(s.installs, func(i *install) bool { return i.login == login })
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

func (s *Server) send(v *set, body any) {
	s.nextID++
	v.messages = append(v.messages, message{id: s.nextID, body: []any{body}})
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
	j.state, j.result = "completed", result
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
			fail := s.fail
			s.mu.Unlock()
			if fail != nil {
				if status := fail(r); status != 0 {
					http.Error(w, `{"message":"made to fail"}`, status)
					return
				}
			}
			fn(w, r)
		})
	}

	// The App.
	handle("GET /api/v3/app/installations", s.listInstallations)
	handle("POST /api/v3/app/installations/{id}/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ey") {
			reply(w, http.StatusUnauthorized, map[string]string{"message": "not a JWT"})
			return
		}
		reply(w, http.StatusCreated, map[string]any{"token": "ghs_" + r.PathValue("id"), "expires_at": time.Now().Add(time.Hour)})
	})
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
	handle("GET "+sets+"/{id}", s.withSet(func(w http.ResponseWriter, r *http.Request, v *set) { reply(w, http.StatusOK, v.RunnerScaleSet) }))
	handle("PATCH "+sets+"/{id}", s.withSet(s.updateSet))
	handle("DELETE "+sets+"/{id}", s.withSet(func(w http.ResponseWriter, r *http.Request, v *set) {
		delete(s.sets, v.ID)
		w.WriteHeader(http.StatusNoContent)
	}))
	handle("GET /tenant/_apis/runtime/runnergroups/", func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, scaleset.RunnerGroupList{Count: 1, RunnerGroups: []scaleset.RunnerGroup{{ID: 7, Name: r.FormValue("groupName")}}})
	})
	handle("POST "+sets+"/{id}/sessions", s.withSet(s.openSession))
	handle("PATCH "+sets+"/{id}/sessions/{session}", s.withSet(func(w http.ResponseWriter, r *http.Request, v *set) {
		if v.session == nil || v.session.SessionID.String() != r.PathValue("session") {
			reply(w, http.StatusNotFound, exception("session not found"))
			return
		}
		v.session.MessageQueueAccessToken = uuid.NewString()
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
		out = append(out, map[string]any{"id": in.id, "target_type": in.kind, "account": map[string]string{"login": in.login}})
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
		if r.Header.Get("Authorization") == fmt.Sprintf("Bearer ghs_%d", in.id) {
			repos := []any{}
			for _, name := range in.repos {
				repos = append(repos, map[string]any{"full_name": name, "pushed_at": "2026-01-01T00:00:00Z"})
			}
			reply(w, http.StatusOK, map[string]any{"total_count": len(repos), "repositories": repos})
			return
		}
	}
	reply(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
}

func (s *Server) registrationToken(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ghs_") {
		reply(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
		return
	}
	reply(w, http.StatusCreated, map[string]any{"token": "registration", "expires_at": time.Now().Add(time.Hour)})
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
	if v.session != nil {
		reply(w, http.StatusConflict, exception("the scale set already has a session for "+v.session.OwnerName))
		return
	}
	var in scaleset.RunnerScaleSetSession
	_ = json.NewDecoder(r.Body).Decode(&in)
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

func (s *Server) poll(w http.ResponseWriter, r *http.Request) {
	last, _ := strconv.Atoi(r.FormValue("lastMessageId"))
	timeout := time.AfterFunc(s.PollTime, s.cond.Broadcast)
	defer timeout.Stop()
	deadline := time.Now().Add(s.PollTime)
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		v := s.queue(w, r)
		if v == nil {
			return
		}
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
	_ = json.NewDecoder(r.Body).Decode(&ids)
	got := []int64{}
	for _, j := range s.jobs {
		if j.set == v && j.state == "available" && slices.Contains(ids, int64(j.id)) {
			j.state = "assigned"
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
	_ = json.NewDecoder(r.Body).Decode(&in)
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

// JobMessage is what a fake runner gets to do.
type JobMessage struct {
	ID       int               `json:"id"`
	Repo     string            `json:"repo"`
	Head     string            `json:"head"`
	Name     string            `json:"name"`
	Event    string            `json:"event"`
	Ref      string            `json:"ref"`
	RunID    string            `json:"run_id"`
	Workflow string            `json:"workflow"`
	Script   string            `json:"script"`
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
	stop := time.AfterFunc(time.Second, s.cond.Broadcast)
	defer stop.Stop()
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
				ID: j.id, Repo: j.Repo, Head: j.Head, Name: j.Name, Event: j.Event, Ref: j.Ref, RunID: strconv.Itoa(j.id * 10),
				Workflow: "CI", Script: j.Script, Env: j.Env,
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
