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
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/vm"
)

// A job may do what it likes in its VM, so what it can ask of this machine has
// limits.
const (
	guestConnections  = 512 // at a time, for each VM
	guestMessage      = 64 << 10
	guestRPCTimeout   = 30 * time.Second
	guestPollWrite    = api.MaxPoll + 30*time.Second
	guestAttachWrite  = 10*time.Minute + 30*time.Second
	guestStreamIdle   = 2 * time.Minute
	guestProbeTimeout = 10 * time.Second
	guestProbeBackoff = 5 * time.Second
	guestProbeTTL     = time.Minute
)

type connKey struct{}

// crowd counts the connections of each VM and closes those that are too many.
type crowd struct {
	mu      sync.Mutex
	open    map[string]int // by address
	tracker *guestConns    // optional; removes closed/hijacked conns from per-VM tracking
}

func (c *crowd) watch(conn net.Conn, state http.ConnState) {
	from, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
	c.mu.Lock()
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
	c.mu.Unlock()
	if (state == http.StateClosed || state == http.StateHijacked) && c.tracker != nil {
		c.tracker.untrack(conn)
	}
}

type vmConnSet struct {
	conns map[net.Conn]struct{}
	stop  chan struct{}
}

// guestConns tracks active HTTP connections per VM and closes them as soon as
// the VM ends or is cancelled.
type guestConns struct {
	mu       sync.Mutex
	byVM     map[string]*vmConnSet
	byConn   map[net.Conn]string
	stop     chan struct{}
	stopOnce sync.Once
}

func newGuestConns() *guestConns {
	return &guestConns{
		byVM:   map[string]*vmConnSet{},
		byConn: map[net.Conn]string{},
		stop:   make(chan struct{}),
	}
}

func (g *guestConns) shutdown() {
	g.stopOnce.Do(func() { close(g.stop) })
}

func (g *guestConns) track(id string, done <-chan struct{}, conn net.Conn) {
	if conn == nil {
		return
	}
	select {
	case <-done:
		_ = conn.Close()
		return
	default:
	}
	g.mu.Lock()
	if old, ok := g.byConn[conn]; ok && old != id {
		g.removeLocked(conn, old)
	}
	set := g.byVM[id]
	if set == nil {
		set = &vmConnSet{conns: map[net.Conn]struct{}{}, stop: make(chan struct{})}
		g.byVM[id] = set
		go func(id string, done <-chan struct{}, stop <-chan struct{}) {
			select {
			case <-done:
				g.closeVM(id)
			case <-stop:
			case <-g.stop:
			}
		}(id, done, set.stop)
	}
	set.conns[conn] = struct{}{}
	g.byConn[conn] = id
	g.mu.Unlock()
}

func (g *guestConns) untrack(conn net.Conn) {
	if conn == nil {
		return
	}
	g.mu.Lock()
	if id, ok := g.byConn[conn]; ok {
		g.removeLocked(conn, id)
	}
	g.mu.Unlock()
}

func (g *guestConns) removeLocked(conn net.Conn, id string) {
	delete(g.byConn, conn)
	set := g.byVM[id]
	if set == nil {
		return
	}
	delete(set.conns, conn)
	if len(set.conns) == 0 {
		delete(g.byVM, id)
		close(set.stop)
	}
}

func (g *guestConns) closeVM(id string) {
	g.mu.Lock()
	set := g.byVM[id]
	if set == nil {
		g.mu.Unlock()
		return
	}
	delete(g.byVM, id)
	close(set.stop)
	toClose := make([]net.Conn, 0, len(set.conns))
	for conn := range set.conns {
		delete(g.byConn, conn)
		toClose = append(toClose, conn)
	}
	g.mu.Unlock()
	for _, conn := range toClose {
		_ = conn.Close()
	}
}

// attachCap caches whether the backend can attach disks to running guests.
// Concurrent callers share one in-flight probe without holding mu during Probe.
// A single fast transient error stays retryable immediately, while a timed-out
// probe or repeated consecutive failures back off briefly so one stall cannot
// block all VMs. Negative results expire after guestProbeTTL so a repaired or
// upgraded hypervisor can re-enable volume caching without restarting the agent.
type attachCap struct {
	mu          sync.Mutex
	known       bool
	supported   bool
	failures    int
	retryAt     time.Time
	probing     chan struct{}
	backend     vm.Backend
	now         func() time.Time
	waitTimeout time.Duration
}

func (c *attachCap) supports(probeCtx, waitCtx context.Context) bool {
	if c.backend == nil {
		return true
	}
	now := c.now
	if now == nil {
		now = time.Now
	}
	c.mu.Lock()
	if c.known && (c.supported || now().Before(c.retryAt)) {
		ok := c.supported
		c.mu.Unlock()
		return ok
	}
	if !c.known && !c.retryAt.IsZero() && now().Before(c.retryAt) {
		c.mu.Unlock()
		return false
	}
	ch := c.probing
	if ch == nil {
		if c.known && !c.supported {
			c.known = false
			c.retryAt = time.Time{}
		}
		ch = make(chan struct{})
		c.probing = ch
		go func() {
			defer func() {
				c.mu.Lock()
				c.probing = nil
				close(ch)
				c.mu.Unlock()
			}()
			pctx, cancel := context.WithTimeout(probeCtx, guestProbeTimeout)
			defer cancel()
			facts, err := c.backend.Probe(pctx)
			c.mu.Lock()
			if err != nil {
				c.failures++
				if c.failures >= 2 || errors.Is(err, context.DeadlineExceeded) {
					c.retryAt = now().Add(guestProbeBackoff)
				}
			} else {
				c.known = true
				c.supported = facts.AttachDisk
				c.failures = 0
				if facts.AttachDisk {
					c.retryAt = time.Time{}
				} else {
					c.retryAt = now().Add(guestProbeTTL)
				}
			}
			c.mu.Unlock()
		}()
	}
	c.mu.Unlock()
	waitTimeout := c.waitTimeout
	if waitTimeout <= 0 {
		waitTimeout = guestProbeTimeout
	}
	timer := time.NewTimer(waitTimeout)
	defer timer.Stop()
	select {
	case <-ch:
		c.mu.Lock()
		ok := c.known && c.supported
		c.mu.Unlock()
		return ok
	case <-timer.C:
		return false
	case <-waitCtx.Done():
		return false
	case <-probeCtx.Done():
		return false
	}
}

// streamDeadline enforces an idle deadline across streaming reads and writes
// without capping total transfer duration for valid large cache entries.
type streamDeadline struct {
	rc          *http.ResponseController
	idle        time.Duration
	nextRefresh atomic.Int64
}

func newStreamDeadline(w http.ResponseWriter, idle time.Duration) *streamDeadline {
	d := &streamDeadline{rc: http.NewResponseController(w), idle: idle}
	d.bump()
	return d
}

func (d *streamDeadline) bump() {
	now := time.Now()
	if now.UnixNano() < d.nextRefresh.Load() {
		return
	}
	deadline := now.Add(d.idle)
	d.nextRefresh.Store(now.Add(d.idle / 4).UnixNano())
	_ = d.rc.SetReadDeadline(deadline)
	_ = d.rc.SetWriteDeadline(deadline)
}

func (d *streamDeadline) clear() {
	_ = d.rc.SetReadDeadline(time.Time{})
	_ = d.rc.SetWriteDeadline(time.Time{})
}

type deadlineReadCloser struct {
	io.ReadCloser
	d *streamDeadline
}

func (r *deadlineReadCloser) Read(p []byte) (int, error) {
	r.d.bump()
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.d.bump()
	}
	return n, err
}

type deadlineResponseWriter struct {
	http.ResponseWriter
	d *streamDeadline
}

func (w *deadlineResponseWriter) WriteHeader(code int) {
	w.d.bump()
	w.ResponseWriter.WriteHeader(code)
}

func (w *deadlineResponseWriter) Write(p []byte) (int, error) {
	w.d.bump()
	n, err := w.ResponseWriter.Write(p)
	if n > 0 {
		w.d.bump()
	}
	return n, err
}

func (w *deadlineResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func withStreamIdle(next http.Handler, idle time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := newStreamDeadline(w, idle)
		defer d.clear()
		if r.Body != nil {
			r.Body = &deadlineReadCloser{ReadCloser: r.Body, d: d}
		}
		next.ServeHTTP(&deadlineResponseWriter{ResponseWriter: w, d: d}, r)
	})
}

func isVolumeCachePath(path string) bool {
	return path == "/guest/v1/cache/volume" || strings.HasPrefix(path, "/guest/v1/cache/volume/")
}

func remoteIP(r *http.Request) (netip.Addr, bool) {
	if r == nil || r.RemoteAddr == "" {
		return netip.Addr{}, false
	}
	if ap, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		return ap.Addr().Unmap(), true
	}
	if addr, err := netip.ParseAddr(r.RemoteAddr); err == nil {
		return addr.Unmap(), true
	}
	return netip.Addr{}, false
}

// serveGuests answers the VMs on this machine.
func (a *Agent) serveGuests(ctx context.Context, l net.Listener) error {
	tracker := newGuestConns()
	defer tracker.shutdown()
	attach := &attachCap{backend: a.Backend}
	mux := http.NewServeMux()
	handle := func(pattern string, readTimeout, writeTimeout time.Duration, trackConn bool, fn func(r *http.Request, i *instance) (any, error)) {
		mux.Handle(pattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			_ = rc.SetReadDeadline(time.Now().Add(readTimeout))
			_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
			defer func() {
				_ = rc.SetReadDeadline(time.Time{})
				_ = rc.SetWriteDeadline(time.Time{})
			}()
			i, err := a.caller(r)
			if err != nil {
				httpjson.WriteError(a.Log, w, r, err)
				return
			}
			conn, _ := r.Context().Value(connKey{}).(net.Conn)
			var trackedDone <-chan struct{}
			if trackConn {
				a.mu.Lock()
				done, ending := i.done, i.doneClosed
				id := i.Spec.ID
				a.mu.Unlock()
				if ending {
					w.Header().Set("Connection", "close")
				} else {
					trackedDone = done
					tracker.track(id, done, conn)
				}
			} else {
				tracker.untrack(conn)
				w.Header().Set("Connection", "close")
			}
			http.MaxBytesHandler(httpjson.Handle(a.Log, func(r *http.Request) (any, error) {
				v, err := fn(r, i)
				// An ending VM wakes both the long poll and the connection
				// watcher. Never send the poll response ahead of the close.
				select {
				case <-trackedDone:
					panic(http.ErrAbortHandler)
				default:
					return v, err
				}
			}), guestMessage).ServeHTTP(w, r)
		}))
	}
	handle("POST /guest/v1/hello", guestRPCTimeout, guestRPCTimeout, true, a.hello)
	handle("GET /guest/v1/assignment", guestRPCTimeout, guestPollWrite, true, a.handOut)
	handle("POST /guest/v1/listening", guestRPCTimeout, guestRPCTimeout, true, a.listening)
	handle("POST /guest/v1/job-started", guestRPCTimeout, guestRPCTimeout, true, a.jobStarted)
	handle("POST /guest/v1/job-completed", guestRPCTimeout, guestRPCTimeout, true, a.jobCompleted)
	handle("POST /guest/v1/exited", guestRPCTimeout, guestRPCTimeout, false, a.exited)
	handle("POST /guest/v1/attach", guestRPCTimeout, guestAttachWrite, true, func(r *http.Request, i *instance) (any, error) {
		if a.Cache != nil && !attach.supports(ctx, r.Context()) {
			if err := r.Context().Err(); err != nil {
				return nil, err
			}
			return nil, httpjson.Errorf(api.CodeUnsupported, "this machine cannot attach cache volumes")
		}
		return a.attach(r, i)
	})
	mux.Handle("/guest/v1/cache/", withStreamIdle(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i, err := a.caller(r)
		var trackedDone <-chan struct{}
		if err == nil {
			conn, _ := r.Context().Value(connKey{}).(net.Conn)
			a.mu.Lock()
			done, ending := i.done, i.doneClosed || i.Unwanted || a.unwanted(i.Spec.ID) || i.Status.Phase.Ended() || i.destroyPending
			id := i.Spec.ID
			a.mu.Unlock()
			if ending {
				w.Header().Set("Connection", "close")
				err = httpjson.Errorf(api.CodeConflict, "the VM is ending")
			} else {
				trackedDone = done
				tracker.track(id, done, conn)
			}
		}
		if err == nil && a.Cache == nil {
			err = httpjson.Errorf(api.CodeNotFound, "this machine has no cache")
		}
		if err == nil && isVolumeCachePath(r.URL.Path) && !attach.supports(ctx, r.Context()) {
			if rerr := r.Context().Err(); rerr != nil {
				err = rerr
			} else {
				err = httpjson.Errorf(api.CodeNotFound, "this machine has no cache for volumes")
			}
		}
		if err == nil {
			select {
			case <-trackedDone:
				w.Header().Set("Connection", "close")
				err = httpjson.Errorf(api.CodeConflict, "the VM is ending")
			default:
			}
		}
		if err != nil {
			httpjson.WriteError(a.Log, w, r, err)
			return
		}
		r.Header.Del("X-Runherd-Token")
		a.Cache.ServeGuest(w, r, i.Spec.ID)
	}), guestStreamIdle))
	if a.Cache != nil {
		mux.Handle("/", withStreamIdle(a.Cache, guestStreamIdle))
	}
	s := &http.Server{
		Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 5 * time.Minute, MaxHeaderBytes: guestMessage,
		ConnContext: func(cctx context.Context, c net.Conn) context.Context {
			return context.WithValue(cctx, connKey{}, c)
		},
		ConnState:   (&crowd{open: map[string]int{}, tracker: tracker}).watch,
		ErrorLog:    slog.NewLogLogger(a.Log.Handler(), slog.LevelDebug),
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		tracker.shutdown()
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
	if token == "" {
		return nil, httpjson.Errorf(api.CodeUnauthorized, "unknown VM")
	}
	hash := []byte(secrets.Hash(token))
	src, hasSrc := remoteIP(r)
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, i := range a.instances {
		if !i.gone && subtle.ConstantTimeCompare(hash, []byte(i.TokenHash)) == 1 {
			if i.GuestIP != "" && (!hasSrc || src.String() != i.GuestIP) {
				return nil, httpjson.Errorf(api.CodeUnauthorized, "unknown VM")
			}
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
	src, hasSrc := remoteIP(r)
	i.saveMu.Lock()
	defer i.saveMu.Unlock()
	a.mu.Lock()
	if i.Status.Phase != api.PhaseBooting || i.gone || i.Unwanted || a.unwanted(i.Spec.ID) {
		a.mu.Unlock()
		return nil, nil
	}
	bindIP := ""
	if i.GuestIP == "" && hasSrc && !i.Status.AssignmentReceived && i.HandedAt.IsZero() && i.Status.Job == nil {
		bindIP = src.String()
	}
	now := time.Now()
	readyAt := now.UTC()
	if i.save == nil {
		if bindIP != "" {
			i.GuestIP = bindIP
		}
		i.Status.ReadyAt, i.Status.Runner, i.lastPoll = readyAt, in.RunnerVersion, now
		i.set(api.PhaseReady, "")
		a.poke()
		a.mu.Unlock()
		return nil, nil
	}
	if i.initPending {
		a.mu.Unlock()
		return nil, httpjson.Errorf(api.CodeUnavailable, "could not save the state of the VM")
	}
	cand := i.record
	if bindIP != "" {
		cand.GuestIP = bindIP
	}
	cand.Status.ReadyAt, cand.Status.Runner = readyAt, in.RunnerVersion
	cand.Status.Phase, cand.Status.Message = api.PhaseReady, ""
	snapSeq := i.seq
	save := i.save
	a.mu.Unlock()

	if err := save(cand); err != nil {
		return nil, httpjson.Errorf(api.CodeUnavailable, "could not save the state of the VM")
	}

	a.mu.Lock()
	if i.Status.Phase == api.PhaseBooting && !i.gone && !i.Unwanted && !a.unwanted(i.Spec.ID) {
		if i.GuestIP == "" && bindIP != "" && !i.Status.AssignmentReceived && i.HandedAt.IsZero() && i.Status.Job == nil {
			i.GuestIP = bindIP
		}
		i.Status.ReadyAt, i.Status.Runner, i.lastPoll = readyAt, in.RunnerVersion, now
		i.set(api.PhaseReady, "")
		if i.seq == snapSeq+1 {
			i.savedSeq = i.seq
		} else {
			if snapSeq > i.savedSeq {
				i.savedSeq = snapSeq
			}
			a.schedulePersist(i)
		}
		a.poke()
	}
	a.mu.Unlock()
	return nil, nil
}

// handOut gives the guest its assignment. It may ask again until the job starts,
// in case the answer got lost.
func (a *Agent) handOut(r *http.Request, i *instance) (any, error) {
	a.mu.Lock()
	trackPoll := !i.gone && !i.Unwanted && !a.unwanted(i.Spec.ID) && !i.Status.Phase.Ended()
	if trackPoll {
		i.lastPoll = time.Now()
		i.pollsInFlight++
	}
	assigned, done := i.assigned, i.done
	lost := i.Status.AssignmentReceived && i.assignment == nil && i.AssignmentID == ""
	a.mu.Unlock()
	if trackPoll {
		defer func() {
			a.mu.Lock()
			i.pollsInFlight--
			a.mu.Unlock()
		}()
	}
	if lost {
		return nil, httpjson.Errorf(api.CodeConflict, "the assignment is used up")
	}
	select {
	case <-assigned:
	case <-done:
		return nil, httpjson.Errorf(api.CodeConflict, "the assignment is used up")
	case <-time.After(api.MaxPoll):
		return nil, nil
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	i.saveMu.Lock()
	defer i.saveMu.Unlock()
	a.mu.Lock()
	if i.Status.Job != nil || i.Status.Phase.Ended() || i.gone || i.Unwanted || a.unwanted(i.Spec.ID) || i.assignment == nil {
		a.mu.Unlock()
		return nil, httpjson.Errorf(api.CodeConflict, "the assignment is used up")
	}
	resp := api.GuestAssignment{Assignment: *i.assignment, Proxy: a.proxy}
	if !i.HandedAt.IsZero() {
		a.mu.Unlock()
		return resp, nil
	}
	if i.save == nil {
		i.HandedAt = time.Now()
		if !i.set(api.PhaseRunning, "") {
			i.seq++
		}
		a.poke()
		a.mu.Unlock()
		return resp, nil
	}
	if i.initPending {
		a.mu.Unlock()
		return nil, httpjson.Errorf(api.CodeUnavailable, "could not save the state of the VM")
	}
	handedAt := time.Now()
	cand := i.record
	cand.HandedAt = handedAt
	if !cand.Status.Phase.Ended() && cand.Status.Phase != api.PhaseRunning {
		cand.Status.Phase, cand.Status.Message = api.PhaseRunning, ""
	}
	snapSeq := i.seq
	save := i.save
	a.mu.Unlock()

	if err := save(cand); err != nil {
		return nil, httpjson.Errorf(api.CodeUnavailable, "could not save the state of the VM")
	}

	a.mu.Lock()
	if i.Status.Job != nil || i.Status.Phase.Ended() || i.gone || i.Unwanted || a.unwanted(i.Spec.ID) || i.assignment == nil {
		a.mu.Unlock()
		return nil, httpjson.Errorf(api.CodeConflict, "the assignment is used up")
	}
	if i.HandedAt.IsZero() {
		i.HandedAt = handedAt
		if !i.set(api.PhaseRunning, "") {
			i.seq++
		}
		if i.seq == snapSeq+1 {
			i.savedSeq = i.seq
		} else {
			if snapSeq > i.savedSeq {
				i.savedSeq = snapSeq
			}
			a.schedulePersist(i)
		}
		a.poke()
	}
	resp = api.GuestAssignment{Assignment: *i.assignment, Proxy: a.proxy}
	a.mu.Unlock()
	return resp, nil
}

// listening is called once a job could come.
func (a *Agent) listening(r *http.Request, i *instance) (any, error) {
	a.mu.Lock()
	// A job may say it again and again. Every poke makes the agent start over with
	// its question to the server, so it would never get an answer.
	changed := !i.Status.Listening && !i.gone && !i.Unwanted && !a.unwanted(i.Spec.ID) && !i.Status.Phase.Ended()
	if changed {
		i.Status.Listening = true
		i.seq++
		a.poke()
	}
	a.mu.Unlock()
	if changed {
		_ = a.persist(i, false)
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
	i.saveMu.Lock()
	defer i.saveMu.Unlock()
	a.mu.Lock()
	if i.gone || i.Unwanted || a.unwanted(i.Spec.ID) || i.Status.Phase.Ended() {
		a.mu.Unlock()
		return nil, httpjson.Errorf(api.CodeConflict, "the VM is ending")
	}
	if i.HandedAt.IsZero() || i.GitLab {
		a.mu.Unlock()
		return nil, httpjson.Errorf(api.CodeConflict, "no job was assigned")
	}
	if was := i.Status.Job; was != nil {
		if !was.StartedAt.Equal(in.StartedAt) {
			a.mu.Unlock()
			return nil, httpjson.Errorf(api.CodeConflict, "a job has started already")
		}
		resp := api.JobStartedResponse{Allow: was.Refused == "", Message: was.Refused, Lines: a.banner(i)}
		a.mu.Unlock()
		return resp, nil
	}
	in.Refused = ""
	var refusedAt time.Time
	if in.Fork() && !i.AllowForks {
		in.Refused = "This pull request comes from a fork. Runherd does not run code from forks unless allow_forks is set for this GitHub App, because anyone could send some."
		refusedAt = time.Now()
	}
	resp := api.JobStartedResponse{Allow: in.Refused == "", Message: in.Refused, Lines: a.banner(i)}
	if i.save == nil {
		if !refusedAt.IsZero() {
			i.RefusedAt = refusedAt
		}
		i.Status.Job = &in
		i.seq++
		a.poke()
		a.mu.Unlock()
		return resp, nil
	}
	if i.initPending {
		a.mu.Unlock()
		return nil, httpjson.Errorf(api.CodeUnavailable, "could not save the state of the VM")
	}
	cand := i.record
	cand.Status.Job = &in
	if !refusedAt.IsZero() {
		cand.RefusedAt = refusedAt
	}
	snapSeq := i.seq
	save := i.save
	a.mu.Unlock()

	if err := save(cand); err != nil {
		return nil, httpjson.Errorf(api.CodeUnavailable, "could not save the state of the VM")
	}

	a.mu.Lock()
	if i.gone || i.Unwanted || a.unwanted(i.Spec.ID) || i.Status.Phase.Ended() {
		a.mu.Unlock()
		return nil, httpjson.Errorf(api.CodeConflict, "the VM is ending")
	}
	if i.HandedAt.IsZero() || i.GitLab {
		a.mu.Unlock()
		return nil, httpjson.Errorf(api.CodeConflict, "no job was assigned")
	}
	if was := i.Status.Job; was != nil {
		if !was.StartedAt.Equal(in.StartedAt) {
			a.mu.Unlock()
			return nil, httpjson.Errorf(api.CodeConflict, "a job has started already")
		}
		resp = api.JobStartedResponse{Allow: was.Refused == "", Message: was.Refused, Lines: a.banner(i)}
		a.mu.Unlock()
		return resp, nil
	}
	if !refusedAt.IsZero() {
		i.RefusedAt = refusedAt
	}
	i.Status.Job = &in
	i.seq++
	if i.seq == snapSeq+1 {
		i.savedSeq = i.seq
	} else {
		if snapSeq > i.savedSeq {
			i.savedSeq = snapSeq
		}
		a.schedulePersist(i)
	}
	a.poke()
	a.mu.Unlock()
	return resp, nil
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
	if in.AvgCPUMilli > 0 {
		res := i.Spec.Resources
		if res.CPUReserveMilli > 0 {
			resp.Lines = append(resp.Lines, fmt.Sprintf("Runherd: the job used %.1f CPUs on average (%d allocated, %s reserved).",
				float64(in.AvgCPUMilli)/1000, res.CPU, formatCores(res.CPUReserveMilli)))
		} else {
			resp.Lines = append(resp.Lines, fmt.Sprintf("Runherd: the job used %.1f CPUs on average (%d allocated).",
				float64(in.AvgCPUMilli)/1000, res.CPU))
		}
	}
	if a.Cache != nil {
		resp.Lines = append(resp.Lines, a.Cache.Lines(i.Spec.ID)...)
	}
	return resp, nil
}

// formatCores formats a millicore value cleanly (1000 -> "1.0", 250 -> "0.25").
func formatCores(milli int) string {
	s := strconv.FormatFloat(float64(milli)/1000, 'f', -1, 64)
	if !strings.ContainsRune(s, '.') {
		s += ".0"
	}
	return s
}

func (a *Agent) exited(r *http.Request, i *instance) (any, error) {
	var in api.RunnerExitedRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	avgCPU := max(in.AvgCPUMilli, 0)
	a.mu.Lock()
	defer a.mu.Unlock()
	if i.Status.Phase.Ended() || i.gone || i.Unwanted || a.unwanted(i.Spec.ID) {
		return nil, nil
	}
	i.Status.Result = &api.RunResult{
		ExitCode:      in.ExitCode,
		EndedAt:       time.Now().UTC(),
		PeakMemoryMiB: in.PeakMemoryMiB,
		AvgCPUMilli:   avgCPU,
	}
	i.set(api.PhaseExited, "")
	a.schedulePersist(i)
	if i.Status.Job == nil {
		a.Log.Warn("a runner has ended without a job", "instance", i.Spec.ID, "exit_code", in.ExitCode, "output", in.Output[max(0, len(in.Output)-1000):])
	}
	a.poke()
	return nil, nil
}

// lockAttach serializes Backend.Attach calls with each other and with Start and
// Destroy for one VM while remaining cancellable by ctx and i.done.
func (a *Agent) lockAttach(ctx context.Context, i *instance) (func(), error) {
	for {
		a.mu.Lock()
		if i.gone || i.Unwanted || a.unwanted(i.Spec.ID) || i.Status.Phase.Ended() || i.destroyPending {
			a.mu.Unlock()
			return nil, httpjson.Errorf(api.CodeConflict, "the VM is ending")
		}
		if err := ctx.Err(); err != nil {
			a.mu.Unlock()
			return nil, err
		}
		if !i.attaching && !i.busy {
			i.attaching = true
			a.mu.Unlock()
			return func() {
				a.mu.Lock()
				i.attaching = false
				wait := i.attachWait
				i.attachWait = nil
				if i.destroyPending && !i.busy {
					dctx := i.destroyCtx
					if dctx == nil {
						dctx = context.Background()
					}
					a.destroy(dctx, i)
				}
				a.mu.Unlock()
				if wait != nil {
					close(wait)
				}
			}, nil
		}
		if i.attachWait == nil {
			i.attachWait = make(chan struct{})
		}
		wait, done := i.attachWait, i.done
		a.mu.Unlock()
		select {
		case <-wait:
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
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
	a.mu.Lock()
	ending := i.gone || i.Unwanted || a.unwanted(i.Spec.ID) || i.Status.Phase.Ended() || i.destroyPending
	a.mu.Unlock()
	if ending {
		return nil, httpjson.Errorf(api.CodeConflict, "the VM is ending")
	}
	// A VM can be cancelled while its guest is still connected and waiting
	// for a download. Do not keep a transfer or a hotplug alive until Destroy.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		select {
		case <-i.done:
			cancel()
		case <-ctx.Done():
		}
	}()
	resp, path, finish, err := a.Cache.PrepareVolume(ctx, i.Spec.ID, in)
	if err != nil || !resp.Hit {
		return api.AttachResponse{}, err
	}
	attached := false
	unlock, err := a.lockAttach(ctx, i)
	defer func() {
		if finish != nil {
			finish(attached)
		}
		if unlock != nil {
			unlock()
		}
	}()
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	already := i.attached[resp.Serial]
	a.mu.Unlock()
	if already {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Return this caller's MatchedKey rather than the first caller's.
		return resp, nil
	}
	if err := a.Backend.Attach(ctx, i.Spec.ID, vm.Disk{Serial: resp.Serial, Path: path}); err != nil {
		if errors.Is(err, vm.ErrAttached) {
			attached = true
			a.mu.Lock()
			ending = i.gone || i.Unwanted || a.unwanted(i.Spec.ID) || i.Status.Phase.Ended()
			if i.attached == nil {
				i.attached = map[string]bool{}
			}
			i.attached[resp.Serial] = true
			a.mu.Unlock()
			if ending {
				return nil, httpjson.Errorf(api.CodeConflict, "the VM is ending")
			}
			return nil, err
		}
		if errors.Is(err, vm.ErrAttachUncertain) {
			attached = true
			a.mu.Lock()
			ending = i.gone || i.Unwanted || a.unwanted(i.Spec.ID) || i.Status.Phase.Ended()
			a.mu.Unlock()
			if ending {
				return nil, httpjson.Errorf(api.CodeConflict, "the VM is ending")
			}
			return nil, err
		}
		if errors.Is(err, vm.ErrUnsupported) {
			return nil, httpjson.Errorf(api.CodeUnsupported, "this VM cannot get another volume")
		}
		return nil, err
	}
	attached = true
	a.mu.Lock()
	ending = i.gone || i.Unwanted || a.unwanted(i.Spec.ID) || i.Status.Phase.Ended()
	ctxErr := ctx.Err()
	if i.attached == nil {
		i.attached = map[string]bool{}
	}
	i.attached[resp.Serial] = true
	a.mu.Unlock()
	if ending {
		return nil, httpjson.Errorf(api.CodeConflict, "the VM is ending")
	}
	if ctxErr != nil {
		return nil, ctxErr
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
	a.mu.Lock()
	i := a.instances[t.Instance]
	if i == nil || i.gone || i.Unwanted || a.unwanted(t.Instance) || i.Status.Phase.Ended() {
		a.mu.Unlock()
		a.Log.Warn("ignoring tunnel for missing or ending guest", "instance", t.Instance, "port", t.Port)
		return
	}
	done := i.done
	a.mu.Unlock()

	tunCtx, tunCancel := context.WithCancel(ctx)
	defer tunCancel()
	if done != nil {
		select {
		case <-done:
			return
		default:
		}
		go func() {
			select {
			case <-done:
				tunCancel()
			case <-tunCtx.Done():
			}
		}()
	}

	openCtx, openCancel := context.WithTimeout(tunCtx, tunnelDialBudget)
	guestCtx, guestCancel := context.WithTimeout(openCtx, tunnelGuestDialMax)
	guest, err := a.Backend.Dial(guestCtx, t.Instance, t.Port)
	guestCancel()
	if err != nil {
		openCancel()
		a.Log.Warn("could not connect to a guest", "instance", t.Instance, "port", t.Port, "error", err)
		return
	}
	defer guest.Close()
	server, err := a.Link.dialTunnel(openCtx, t.ID)
	openCancel()
	if err != nil {
		a.Log.Warn("could not open a tunnel", "instance", t.Instance, "error", err)
		return
	}
	defer server.Close()
	splice(tunCtx, guest, server)
}

func spliceHalfClose(dst, src io.ReadWriteCloser, hangUp func()) {
	_, err := io.Copy(dst, src)
	if err != nil {
		hangUp()
		return
	}
	if cw, ok := dst.(interface{ CloseWrite() error }); ok {
		if err := cw.CloseWrite(); err == nil {
			return
		}
	}
	hangUp()
}

// splice copies both ways, preserving half-close when supported, until both
// sides finish, an error occurs, or ctx does, and closes both.
func splice(ctx context.Context, x, y io.ReadWriteCloser) {
	hangUp := sync.OnceFunc(func() { x.Close(); y.Close() })
	defer context.AfterFunc(ctx, hangUp)()
	other := make(chan struct{})
	go func() {
		defer close(other)
		spliceHalfClose(x, y, hangUp)
	}()
	spliceHalfClose(y, x, hangUp)
	<-other
	hangUp()
}
