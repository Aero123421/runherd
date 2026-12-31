package agent

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/vm"
)

// A job may do what it likes in its VM, so what it can ask of this machine has
// limits.
const (
	guestConnections = 512 // at a time, for each VM
	guestMessage     = 64 << 10
)

// crowd counts the connections of each VM and closes those that are too many.
type crowd struct {
	mu   sync.Mutex
	open map[string]int // by address
}

func (c *crowd) watch(conn net.Conn, state http.ConnState) {
	from, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
	c.mu.Lock()
	defer c.mu.Unlock()
	switch state {
	case http.StateNew:
		if c.open[from]++; c.open[from] > guestConnections {
			_ = conn.Close()
		}
	case http.StateClosed, http.StateHijacked:
		if c.open[from]--; c.open[from] <= 0 {
			delete(c.open, from)
		}
	}
}

// serveGuests answers the VMs on this machine.
func (a *Agent) serveGuests(ctx context.Context, l net.Listener) error {
	mux := http.NewServeMux()
	handle := func(pattern string, fn func(r *http.Request, i *instance) (any, error)) {
		mux.Handle(pattern, http.MaxBytesHandler(httpjson.Handle(a.Log, func(r *http.Request) (any, error) {
			i, err := a.caller(r)
			if err != nil {
				return nil, err
			}
			return fn(r, i)
		}), guestMessage))
	}
	handle("POST /guest/v1/hello", a.hello)
	handle("GET /guest/v1/assignment", a.handOut)
	handle("POST /guest/v1/listening", a.listening)
	handle("POST /guest/v1/job-started", a.jobStarted)
	handle("POST /guest/v1/job-completed", a.jobCompleted)
	handle("POST /guest/v1/exited", a.exited)
	handle("POST /guest/v1/attach", a.attach)
	mux.HandleFunc("/guest/v1/cache/", func(w http.ResponseWriter, r *http.Request) {
		i, err := a.caller(r)
		if err == nil && a.Cache == nil {
			err = httpjson.Errorf(api.CodeNotFound, "this machine has no cache")
		}
		if err != nil {
			httpjson.WriteError(a.Log, w, r, err)
			return
		}
		r.Header.Del("X-Runherd-Token")
		a.Cache.ServeGuest(w, r, i.Spec.ID)
	})
	if a.Cache != nil {
		mux.Handle("/", a.Cache)
	}
	s := &http.Server{
		Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 5 * time.Minute, MaxHeaderBytes: guestMessage,
		ConnState:   (&crowd{open: map[string]int{}}).watch,
		ErrorLog:    slog.NewLogLogger(a.Log.Handler(), slog.LevelDebug),
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		stop, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = s.Shutdown(stop)
		_ = s.Close()
	}()
	if err := s.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-stopped
	return nil
}

// caller finds out which VM sent a request. Cache clients need the Authorization
// header for themselves, so the token may come in one of its own. It ends with the
// VM, because a job may have told it to another one.
func (a *Agent) caller(r *http.Request) (*instance, error) {
	token := r.Header.Get("X-Runherd-Token")
	if token == "" {
		token, _ = strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	hash := []byte(secrets.Hash(token))
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, i := range a.instances {
		if !i.gone && subtle.ConstantTimeCompare(hash, []byte(i.TokenHash)) == 1 {
			return i, nil
		}
	}
	return nil, httpjson.Errorf(api.CodeUnauthorized, "unknown VM")
}

// hello marks the guest as up.
func (a *Agent) hello(r *http.Request, i *instance) (any, error) {
	var in api.HelloRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if i.Status.Phase == api.PhaseBooting {
		i.Status.ReadyAt, i.Status.Runner = time.Now().UTC(), in.RunnerVersion
		i.set(api.PhaseReady, "")
		a.poke()
	}
	return nil, nil
}

// handOut gives the guest its assignment. It may ask again until the job starts,
// in case the answer got lost.
func (a *Agent) handOut(r *http.Request, i *instance) (any, error) {
	select {
	case <-i.assigned:
	case <-time.After(api.MaxPoll):
		return nil, nil
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if i.Status.Job != nil || i.Status.Phase.Ended() {
		return nil, httpjson.Errorf(api.CodeConflict, "the assignment is used up")
	}
	if i.HandedAt.IsZero() {
		i.HandedAt = time.Now()
		i.set(api.PhaseRunning, "")
		a.poke()
	}
	return api.GuestAssignment{Assignment: *i.assignment, Proxy: a.proxy}, nil
}

// listening is called once a job could come.
func (a *Agent) listening(r *http.Request, i *instance) (any, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	// A job may say it again and again. Every poke makes the agent start over with
	// its question to the server, so it would never get an answer.
	if !i.Status.Listening {
		i.Status.Listening = true
		i.store()
		a.poke()
	}
	return nil, nil
}

// jobStarted decides whether the job may run. The hook calls it before anything
// from the repository runs, so the first report is true; later ones may come
// from the job itself and change nothing. The hook repeats a report whose answer
// got lost.
func (a *Agent) jobStarted(r *http.Request, i *instance) (any, error) {
	var in api.JobReport
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	// Go can read times that it cannot write, and one of those would keep this
	// machine from reporting anything to the server.
	in.StartedAt = in.StartedAt.UTC()
	if _, err := in.StartedAt.MarshalJSON(); err != nil {
		return nil, httpjson.Errorf(api.CodeBadRequest, "started_at is not a time")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if i.HandedAt.IsZero() || i.GitLab {
		return nil, httpjson.Errorf(api.CodeConflict, "no job was assigned")
	}
	if was := i.Status.Job; was != nil {
		if !was.StartedAt.Equal(in.StartedAt) {
			return nil, httpjson.Errorf(api.CodeConflict, "a job has started already")
		}
		return api.JobStartedResponse{Allow: was.Refused == "", Message: was.Refused, Lines: a.banner(i)}, nil
	}
	in.Refused = ""
	if in.Fork() && !i.AllowForks {
		in.Refused = "This pull request comes from a fork. Runherd does not run code from forks unless allow_forks is set for this GitHub App, because anyone could send some."
		i.RefusedAt = time.Now()
	}
	i.Status.Job = &in
	i.store()
	a.poke()
	return api.JobStartedResponse{Allow: in.Refused == "", Message: in.Refused, Lines: a.banner(i)}, nil
}

// banner is what people see in the job's log.
func (a *Agent) banner(i *instance) []string {
	res := i.Spec.Resources
	line := fmt.Sprintf("Runherd: %s with %d CPUs and %s of memory, started for this job only", i.Spec.Size, res.CPU, api.GiB(res.MemoryMiB))
	if i.Waited > 0 {
		line += fmt.Sprintf(", after waiting %v", time.Duration(i.Waited)*time.Second)
	}
	return []string{line + "."}
}

func (a *Agent) jobCompleted(r *http.Request, i *instance) (any, error) {
	var in api.JobCompletedRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	var resp api.JobCompletedResponse
	if in.PeakMemoryMiB > 0 {
		resp.Lines = append(resp.Lines, fmt.Sprintf("Runherd: the job used up to %.1f of %s of memory.",
			float64(in.PeakMemoryMiB)/1024, api.GiB(i.Spec.Resources.MemoryMiB)))
	}
	if a.Cache != nil {
		resp.Lines = append(resp.Lines, a.Cache.Lines(i.Spec.ID)...)
	}
	return resp, nil
}

func (a *Agent) exited(r *http.Request, i *instance) (any, error) {
	var in api.RunnerExitedRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if i.Status.Phase.Ended() {
		return nil, nil
	}
	i.Status.Result = &api.RunResult{ExitCode: in.ExitCode, EndedAt: time.Now().UTC(), PeakMemoryMiB: in.PeakMemoryMiB}
	i.set(api.PhaseExited, "")
	if i.Status.Job == nil {
		a.Log.Warn("a runner has ended without a job", "instance", i.Spec.ID, "exit_code", in.ExitCode, "output", in.Output[max(0, len(in.Output)-1000):])
	}
	a.poke()
	return nil, nil
}

// attach plugs a cached volume into the VM. The code unsupported makes jobs use
// the normal cache instead.
func (a *Agent) attach(r *http.Request, i *instance) (any, error) {
	var in api.AttachRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	if a.Cache == nil {
		return nil, httpjson.Errorf(api.CodeUnsupported, "this machine has no cache")
	}
	resp, path, err := a.Cache.Volume(r.Context(), i.Spec.ID, in)
	if err != nil || !resp.Hit {
		return api.AttachResponse{}, err
	}
	a.mu.Lock()
	known, ok := i.attached[resp.Serial]
	if !ok {
		i.attached[resp.Serial] = resp
	}
	a.mu.Unlock()
	if ok {
		return known, nil
	}
	if err := a.Backend.Attach(r.Context(), i.Spec.ID, vm.Disk{Serial: resp.Serial, Path: path}); err != nil {
		a.mu.Lock()
		delete(i.attached, resp.Serial)
		a.mu.Unlock()
		if errors.Is(err, vm.ErrUnsupported) {
			return nil, httpjson.Errorf(api.CodeUnsupported, "this VM cannot get another volume")
		}
		return nil, err
	}
	return resp, nil
}

// openTunnel joins a guest's port to a request of the server.
func (a *Agent) openTunnel(ctx context.Context, t api.TunnelOffer) {
	defer func() {
		a.mu.Lock()
		delete(a.tunnels, t.ID)
		a.mu.Unlock()
	}()
	guest, err := a.Backend.Dial(ctx, t.Instance, t.Port)
	if err != nil {
		a.Log.Warn("could not connect to a guest", "instance", t.Instance, "port", t.Port, "error", err)
		return
	}
	defer guest.Close()
	server, err := a.Link.dialTunnel(ctx, t.ID)
	if err != nil {
		a.Log.Warn("could not open a tunnel", "instance", t.Instance, "error", err)
		return
	}
	defer server.Close()
	splice(ctx, guest, server)
}

// splice copies both ways until either side ends.
func splice(ctx context.Context, x, y io.ReadWriteCloser) {
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(x, y); done <- struct{}{} }()
	go func() { _, _ = io.Copy(y, x); done <- struct{}{} }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}
