package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/fleet"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/id"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store"
)

func (s *Server) agentRoutes(mux *http.ServeMux) {
	mux.Handle("POST /agent/v1/enroll", httpjson.Handle(s.log, s.enroll))
	mux.Handle("GET /agent/v1/whoami", s.forLeadAgents(func(r *http.Request, a *store.Agent) (any, error) {
		if err := s.db.CheckLead(r.Context()); err != nil {
			return nil, err
		}
		return api.WhoAmI{Name: a.Name, Sizes: s.sizes(), Room: a.State.Room}, nil
	}))
	mux.Handle("POST /agent/v1/renew", s.forLeadAgents(s.renew))
	mux.Handle("POST /agent/v1/sync", s.forLeadAgents(s.sync))
	mux.HandleFunc("GET /agent/v1/tunnels/{id}", s.tunnel)
}

// sizes tells a machine what jobs may ask for.
func (s *Server) sizes() (out []api.Size) {
	for _, name := range slices.Sorted(maps.Keys(s.cfg.Sizes)) {
		size := s.cfg.Sizes[name]
		out = append(out, api.Size{Name: name, Platform: size.Platform(), Resources: s.fleet.EffectiveResources(size), Image: size.Image})
	}
	return out
}

// forLeadAgents lets only enrolled machines through while this server leads.
// Checking leadership before and after authentication (and on handler errors
// that can come from stale state) prevents a deposed leader from returning 410
// removed, 401 unauthorized, 404 or 409 to a machine talking to a new primary.
func (s *Server) forLeadAgents(fn func(r *http.Request, a *store.Agent) (any, error)) http.Handler {
	return httpjson.Handle(s.log, func(r *http.Request) (any, error) {
		a, err := s.leadAgent(r)
		if err != nil {
			return nil, err
		}
		v, err := fn(r, a)
		if err != nil {
			return nil, s.leadError(r.Context(), err)
		}
		return v, nil
	})
}

func (s *Server) leadAgent(r *http.Request) (*store.Agent, error) {
	if err := s.db.CheckLead(r.Context()); err != nil {
		return nil, err
	}
	a, err := s.agent(r)
	if err != nil {
		return nil, s.leadError(r.Context(), err)
	}
	return a, nil
}

// leadError checks whether err may reflect stale state on a deposed leader.
// Uncertain commit outcomes and explicit ErrNotLeader pass through unchanged.
func (s *Server) leadError(ctx context.Context, err error) error {
	if errors.Is(err, store.ErrCommitUncertain) || errors.Is(err, store.ErrNotLeader) {
		return err
	}
	if errors.Is(context.Cause(ctx), api.ErrNotLeader) {
		return store.ErrNotLeader
	}
	if errors.Is(err, errRemoved) || errors.Is(err, store.ErrNotFound) || errors.Is(err, fleet.ErrStale) ||
		httpjson.IsCode(err, api.CodeUnauthorized) || httpjson.IsCode(err, api.CodeConflict) ||
		httpjson.IsCode(err, api.CodeNotFound) || httpjson.IsCode(err, api.CodeForbidden) ||
		httpjson.IsCode(err, api.CodeRemoved) {
		if leadErr := s.leadLoss(ctx, err); leadErr != nil {
			return leadErr
		}
	} else if ctx.Err() == nil {
		if leadErr := s.db.CheckLead(ctx); errors.Is(leadErr, store.ErrNotLeader) {
			return leadErr
		}
	}
	return err
}

// leadLoss checks whether an error that could trigger destructive agent action
// (such as 410 removed) or a misleading 401/404/409 raced with losing leadership.
// When ctx is already canceled, it performs a bounded detached check so a
// cancellation can never mask ErrNotLeader and turn leader loss into 410.
func (s *Server) leadLoss(ctx context.Context, err error) error {
	if errors.Is(err, store.ErrNotLeader) {
		return err
	}
	if errors.Is(context.Cause(ctx), api.ErrNotLeader) {
		return store.ErrNotLeader
	}
	checkCtx := ctx
	if ctx.Err() != nil {
		var cancel context.CancelFunc
		checkCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
	}
	if leadErr := s.db.CheckLead(checkCtx); leadErr != nil {
		if errors.Is(leadErr, store.ErrNotLeader) {
			return leadErr
		}
		if ctx.Err() == nil {
			return leadErr
		}
		return ctx.Err()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

// errRemoved makes an agent end its VMs, so it is only for machines that are not on
// record.
var errRemoved = httpjson.Errorf(api.CodeRemoved, "this server has no record of this machine; add it again with a new join token")

var errCertReplaced = httpjson.Errorf(api.CodeUnauthorized, "a newer certificate has replaced this one; a machine that was copied or restored from a backup has to be added again")

var certPromoteLocks = struct {
	mu sync.Mutex
	m  map[certLockKey]*certLock
}{m: map[certLockKey]*certLock{}}

type certLockKey struct {
	srv     *Server
	agentID string
}

type certLock struct {
	mu   sync.Mutex
	refs int
}

// lockCertPromote serializes certificate promotion per (server, agent) so
// concurrent requests presenting the same newer certificate do not emit
// duplicate warnings or audit events.
func (s *Server) lockCertPromote(agentID string) func() {
	key := certLockKey{srv: s, agentID: agentID}
	certPromoteLocks.mu.Lock()
	l := certPromoteLocks.m[key]
	if l == nil {
		l = &certLock{}
		certPromoteLocks.m[key] = l
	}
	l.refs++
	certPromoteLocks.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		certPromoteLocks.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(certPromoteLocks.m, key)
		}
		certPromoteLocks.mu.Unlock()
	}
}

// agent returns the machine behind a request. Certificates that were replaced or
// belong to a removed machine do not count.
func (s *Server) agent(r *http.Request) (*store.Agent, error) {
	agentID, serial := s.ca.Agent(r.TLS)
	if agentID == "" {
		return nil, httpjson.Errorf(api.CodeUnauthorized, "this needs a machine's certificate; a machine that was away for more than 90 days has to be removed and added again")
	}
	a := s.fleet.Agent(agentID)
	if a == nil {
		return nil, errRemoved
	}
	// A database that was restored from a copy does not know the latest one.
	latest := serial == a.CertSerial || pki.Newer(serial, a.CertSerial)
	if !latest && serial != a.PrevSerial {
		return nil, errCertReplaced
	}
	if !latest || (serial == a.CertSerial && a.PrevSerial == "") {
		return a, nil
	}
	unlock := s.lockCertPromote(agentID)
	defer unlock()
	a = s.fleet.Agent(agentID)
	if a == nil {
		return nil, errRemoved
	}
	latest = serial == a.CertSerial || pki.Newer(serial, a.CertSerial)
	if !latest && serial != a.PrevSerial {
		return nil, errCertReplaced
	}
	if !latest || (serial == a.CertSerial && a.PrevSerial == "") {
		return a, nil
	}
	if serial != a.CertSerial {
		// A signed certificate newer than the database record indicates a
		// restored snapshot or out-of-band renewal relative to DB state.
		// Promoting it is idempotent, so do not mark the enclosing request as
		// non-replayable (otherwise a later ErrNotLeader turns 503 into 500).
		s.log.Warn("agent certificate serial is newer than the database record",
			"machine", a.Name, "id", a.ID, "db_serial", a.CertSerial, "cert_serial", serial)
		if err := s.auditReplayable(r.Context(), auth.Identity{Name: "machine:" + a.Name}, "machine.cert_newer", a.Name, map[string]any{
			"id": a.ID, "db_serial": a.CertSerial, "cert_serial": serial,
		}); err != nil {
			return nil, err
		}
	}
	// The new certificate is in use, so the old one has served.
	updated, err := s.fleet.UpdateAgent(r.Context(), agentID, func(a *store.Agent) error {
		curLatest := serial == a.CertSerial || pki.Newer(serial, a.CertSerial)
		if !curLatest && serial != a.PrevSerial {
			return errCertReplaced
		}
		if !curLatest {
			return nil
		}
		a.CertSerial, a.PrevSerial = serial, ""
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, errRemoved
		}
		return nil, err
	}
	cp := *updated
	return &cp, nil
}

// JoinToken makes a token that lets machines enroll.
func (s *Server) JoinToken(ctx context.Context, by string, req api.CreateJoinRequest) (api.CreateJoinResponse, error) {
	ttl := time.Duration(req.TTLSeconds) * time.Second
	if ttl <= 0 {
		ttl = time.Hour
	}
	if ttl > 30*24*time.Hour || req.Uses < 0 || req.Uses > 10000 {
		return api.CreateJoinResponse{}, httpjson.Errorf(api.CodeBadRequest, "a join token may live for up to 30 days and serve up to 10000 machines")
	}
	secret := id.Secret()
	t := &store.JoinToken{
		ID: id.New("jt"), Hash: secrets.Hash(secret), Labels: req.Labels, Uses: max(req.Uses, 1),
		CreatedBy: by, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().Add(ttl).UTC(),
	}
	detail := map[string]any{"id": t.ID, "uses": t.Uses, "expires_at": t.ExpiresAt}
	if len(t.Labels) > 0 {
		detail["labels"] = t.Labels
	}
	if err := s.audit(ctx, auth.Identity{Name: by}, "join.create", "", detail); err != nil {
		return api.CreateJoinResponse{}, err
	}
	if err := s.db.PutJoinToken(ctx, t); err != nil {
		return api.CreateJoinResponse{}, err
	}
	j := pki.Join{Servers: s.urls(), Fingerprint: s.ca.Fingerprint(), ID: t.ID, Secret: secret}
	return api.CreateJoinResponse{Join: api.Secret(j.String()), ExpiresAt: t.ExpiresAt}, nil
}

const (
	maxEnrollNameLocks  = 256
	enrollFinishTimeout = 15 * time.Second
)

var enrollNameLocks = struct {
	mu sync.Mutex
	m  map[enrollLockKey]*enrollNameLock
}{m: map[enrollLockKey]*enrollNameLock{}}

type enrollLockKey struct {
	srv  *Server
	name string
}

type enrollNameLock struct {
	ch   chan struct{}
	refs int
}

// lockEnrollName serializes concurrent enrollment attempts for the same machine
// name on this server while remaining bounded and respecting ctx cancellation.
func (s *Server) lockEnrollName(ctx context.Context, name string) (func(), error) {
	key := enrollLockKey{srv: s, name: name}
	enrollNameLocks.mu.Lock()
	l := enrollNameLocks.m[key]
	if l == nil {
		if len(enrollNameLocks.m) >= maxEnrollNameLocks {
			enrollNameLocks.mu.Unlock()
			return nil, httpjson.Errorf(api.CodeUnavailable, "too many machines are enrolling right now; try again")
		}
		l = &enrollNameLock{ch: make(chan struct{}, 1)}
		enrollNameLocks.m[key] = l
	}
	l.refs++
	enrollNameLocks.mu.Unlock()

	releaseRef := func() {
		enrollNameLocks.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(enrollNameLocks.m, key)
		}
		enrollNameLocks.mu.Unlock()
	}
	select {
	case l.ch <- struct{}{}:
		return func() {
			<-l.ch
			releaseRef()
		}, nil
	case <-ctx.Done():
		releaseRef()
		if errors.Is(context.Cause(ctx), api.ErrNotLeader) {
			return nil, store.ErrNotLeader
		}
		return nil, ctx.Err()
	}
}

func (s *Server) enroll(r *http.Request) (any, error) {
	r.Body = http.MaxBytesReader(nil, r.Body, 64<<10) // anybody may call this
	var in api.EnrollRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 63 {
		return nil, httpjson.Errorf(api.CodeBadRequest, "a machine needs a name of up to 63 characters")
	}
	reqCtx := r.Context()
	if err := s.db.CheckLead(reqCtx); err != nil {
		return nil, err
	}
	if err := reqCtx.Err(); err != nil {
		if errors.Is(context.Cause(reqCtx), api.ErrNotLeader) {
			return nil, store.ErrNotLeader
		}
		return nil, err
	}
	tokenID, secret, _ := strings.Cut(in.Token.Reveal(), ".")
	refused := httpjson.Errorf(api.CodeUnauthorized, "the join token is wrong, used up or expired")
	exists := httpjson.Errorf(api.CodeConflict, "there is already a machine named %s; remove it first or choose another name", in.Name)
	secretHash := secrets.Hash(secret)
	checkSecret := func(t *store.JoinToken) error {
		if subtle.ConstantTimeCompare([]byte(t.Hash), []byte(secretHash)) != 1 {
			return refused
		}
		return nil
	}
	// Verify the join token before allocating a per-name lock or doing CSR work.
	if _, err := s.db.CheckJoinToken(reqCtx, tokenID, checkSecret); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, s.leadError(reqCtx, refused)
		}
		return nil, s.leadError(reqCtx, err)
	}
	unlock, err := s.lockEnrollName(reqCtx, in.Name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.db.CheckLead(reqCtx); err != nil {
		return nil, err
	}
	if err := reqCtx.Err(); err != nil {
		if errors.Is(context.Cause(reqCtx), api.ErrNotLeader) {
			return nil, store.ErrNotLeader
		}
		return nil, err
	}
	if slices.ContainsFunc(s.fleet.Machines(), func(m api.Machine) bool { return m.Name == in.Name }) {
		return nil, s.leadError(reqCtx, exists)
	}
	if _, err := s.db.AgentByName(reqCtx, in.Name); err == nil {
		return nil, s.leadError(reqCtx, exists)
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, s.leadError(reqCtx, err)
	}
	agentID := id.New("agt")
	cert, serial, err := s.ca.IssueAgent(in.CSR, agentID)
	if err != nil {
		return nil, httpjson.Errorf(api.CodeBadRequest, "the certificate request is not valid: %v", err)
	}
	if err := reqCtx.Err(); err != nil {
		if errors.Is(context.Cause(reqCtx), api.ErrNotLeader) {
			return nil, store.ErrNotLeader
		}
		return nil, err
	}
	if err := s.db.CheckLead(reqCtx); err != nil {
		return nil, err
	}
	t, err := s.db.UseJoinTokenForName(reqCtx, tokenID, in.Name, checkSecret)
	if errors.Is(err, store.ErrNotFound) {
		return nil, s.leadError(reqCtx, refused)
	}
	if errors.Is(err, store.ErrExists) {
		return nil, s.leadError(reqCtx, exists)
	}
	if err != nil {
		return nil, s.leadError(reqCtx, err)
	}
	// Once the join token has been consumed, finish auditing and saving the
	// machine even if the caller disconnects.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(reqCtx), enrollFinishTimeout)
	defer cancel()
	httpjson.Applied(ctx)
	a := &store.Agent{ID: agentID, Name: in.Name, Labels: t.Labels, Facts: in.Facts, CertSerial: serial, CreatedAt: time.Now().UTC(), LastSeen: time.Now().UTC()}
	from, _, _ := net.SplitHostPort(r.RemoteAddr)
	if err := s.audit(ctx, auth.Identity{Name: t.CreatedBy}, "machine.join", a.Name, map[string]any{"id": a.ID, "address": from, "token": t.ID}); err != nil {
		return nil, err
	}
	if err := s.fleet.AddAgent(ctx, a); errors.Is(err, store.ErrExists) {
		return nil, exists
	} else if err != nil {
		return nil, err
	}
	s.log.Info("machine joined", "machine", a.Name, "id", a.ID)
	s.github.Refresh() // it may bring a platform nobody offered so far
	return api.EnrollResponse{AgentID: a.ID, Certificate: cert, CA: s.ca.PEM(), Servers: s.urls()}, nil
}

// urls lists the addresses at which others can reach this server. Without a
// setting it is a guess, most likely ones first. Trying a wrong one does no harm,
// because the CA's fingerprint is checked.
func (s *Server) urls() []string {
	if len(s.cfg.URLs) > 0 {
		return s.cfg.URLs
	}
	host, port, err := net.SplitHostPort(s.cfg.Listen)
	if err != nil {
		return nil
	}
	if ip := net.ParseIP(host); host != "" && (ip == nil || !ip.IsUnspecified()) {
		return []string{"https://" + s.cfg.Listen}
	}
	hosts := addresses()
	if name, err := os.Hostname(); err == nil {
		name = strings.ToLower(name)
		hosts = append(hosts, name)
		if !strings.Contains(name, ".") {
			hosts = append(hosts, name+".local") // still right when the address changes
		}
	}
	for i, h := range hosts {
		hosts[i] = "https://" + net.JoinHostPort(h, port)
	}
	return hosts
}

// addresses returns the IPv4 addresses of this machine that others can reach.
func addresses() []string {
	var out []string
	// The one that leads to the internet comes first. This sends nothing.
	if c, err := net.Dial("udp4", "192.0.2.1:9"); err == nil {
		out = append(out, c.LocalAddr().(*net.UDPAddr).IP.String())
		c.Close()
	}
	all, _ := net.Interfaces()
	for _, i := range all {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 || virtual.MatchString(i.Name) {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsGlobalUnicast() && !slices.Contains(out, n.IP.String()) {
				out = append(out, n.IP.String())
			}
		}
	}
	return out
}

// virtual interfaces lead to containers and VMs on this machine.
var virtual = regexp.MustCompile(`^(docker|br-|veth|virbr|cni|flannel|cali|bridge[0-9]{3}|vEthernet \((Default Switch|WSL.*|runherd.*)\))`)

func (s *Server) renew(r *http.Request, a *store.Agent) (any, error) {
	var in api.RenewRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	unlock := s.lockCertPromote(a.ID)
	defer unlock()
	if err := r.Context().Err(); err != nil {
		if errors.Is(context.Cause(r.Context()), api.ErrNotLeader) {
			return nil, store.ErrNotLeader
		}
		return nil, err
	}
	cur := s.fleet.Agent(a.ID)
	if cur == nil {
		return nil, errRemoved
	}
	_, used := s.ca.Agent(r.TLS)
	curLatest := used == cur.CertSerial || pki.Newer(used, cur.CertSerial)
	if !curLatest && used != cur.PrevSerial {
		return nil, errCertReplaced
	}
	cert, serial, err := s.ca.RenewAgent(in.CSR, cur.ID, cur.CertSerial)
	if err != nil {
		return nil, httpjson.Errorf(api.CodeBadRequest, "the certificate request is not valid: %v", err)
	}
	if err := r.Context().Err(); err != nil {
		if errors.Is(context.Cause(r.Context()), api.ErrNotLeader) {
			return nil, store.ErrNotLeader
		}
		return nil, err
	}
	if _, err := s.fleet.UpdateAgent(r.Context(), cur.ID, func(ag *store.Agent) error {
		curLatest := used == ag.CertSerial || pki.Newer(used, ag.CertSerial)
		if !curLatest && used != ag.PrevSerial {
			return errCertReplaced
		}
		if !pki.Newer(serial, ag.CertSerial) {
			return httpjson.Errorf(api.CodeConflict, "a newer certificate replaced this one; try renewing again")
		}
		ag.PrevSerial, ag.CertSerial = used, serial
		return nil
	}); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, errRemoved
		}
		return nil, err
	}
	return api.RenewResponse{Certificate: cert, CA: s.ca.PEM(), Servers: s.urls()}, nil
}

func (s *Server) sync(r *http.Request, a *store.Agent) (any, error) {
	var in api.SyncRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	if err := s.db.CheckLead(r.Context()); err != nil {
		return nil, err
	}
	resp, err := s.fleet.Sync(r.Context(), a.ID, in)
	if err != nil {
		if err = s.leadError(r.Context(), err); errors.Is(err, store.ErrCommitUncertain) || errors.Is(err, store.ErrNotLeader) {
			return nil, err
		}
		switch {
		case errors.Is(err, store.ErrNotFound):
			return nil, errRemoved
		case errors.Is(err, fleet.ErrStale):
			return nil, httpjson.Errorf(api.CodeConflict, "%v", err)
		}
		return nil, err
	}
	if err := s.db.CheckLead(r.Context()); err != nil {
		return nil, err
	}
	return resp, nil
}

// tunnel takes over the connection and hands it to whoever wants to talk to the
// guest. Leadership and tunnel ownership are checked and reserved before
// sending 101 Switching Protocols so a deposed leader or stale tunnel ID never
// appears successful to the agent.
func (s *Server) tunnel(w http.ResponseWriter, r *http.Request) {
	a, err := s.leadAgent(r)
	if err != nil {
		httpjson.WriteError(s.log, w, r, err)
		return
	}
	if r.Header.Get("Upgrade") != api.TunnelProtocol {
		httpjson.WriteError(s.log, w, r, httpjson.Errorf(api.CodeBadRequest, "this address needs an upgrade to %s", api.TunnelProtocol))
		return
	}
	if r.ProtoMajor != 1 {
		httpjson.WriteError(s.log, w, r, httpjson.Errorf(api.CodeBadRequest, "tunnels need HTTP/1.1"))
		return
	}
	res, err := s.fleet.ReserveTunnel(a.ID, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			if leadErr := s.leadLoss(r.Context(), err); leadErr != nil {
				httpjson.WriteError(s.log, w, r, leadErr)
				return
			}
			httpjson.WriteError(s.log, w, r, httpjson.Errorf(api.CodeNotFound, "no pending tunnel with this id"))
			return
		}
		if r.Context().Err() == nil {
			if leadErr := s.db.CheckLead(r.Context()); errors.Is(leadErr, store.ErrNotLeader) {
				httpjson.WriteError(s.log, w, r, leadErr)
				return
			}
		} else if errors.Is(context.Cause(r.Context()), api.ErrNotLeader) {
			httpjson.WriteError(s.log, w, r, store.ErrNotLeader)
			return
		}
		if errors.Is(err, fleet.ErrTunnelReserved) {
			httpjson.WriteError(s.log, w, r, httpjson.Errorf(api.CodeConflict, "this tunnel is already being opened"))
			return
		}
		httpjson.WriteError(s.log, w, r, err)
		return
	}
	defer res.Release()
	if err := s.db.CheckLead(r.Context()); err != nil {
		httpjson.WriteError(s.log, w, r, err)
		return
	}
	if err := res.BeginUpgrade(); err != nil {
		httpjson.WriteError(s.log, w, r, httpjson.Errorf(api.CodeNotFound, "the tunnel is no longer pending"))
		return
	}
	conn, hijacked, err := hijack(w, r)
	if err != nil {
		if !hijacked {
			httpjson.WriteError(s.log, w, r, err)
		}
		return
	}
	if err := res.Accept(conn); err != nil {
		conn.Close()
	}
}

// hijack switches an HTTP/1.1 connection to raw bytes.
func hijack(w http.ResponseWriter, r *http.Request) (io.ReadWriteCloser, bool, error) {
	if r.Header.Get("Upgrade") != api.TunnelProtocol {
		return nil, false, httpjson.Errorf(api.CodeBadRequest, "this address needs an upgrade to %s", api.TunnelProtocol)
	}
	c, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, false, httpjson.Errorf(api.CodeBadRequest, "tunnels need HTTP/1.1")
	}
	_ = c.SetDeadline(time.Time{})
	if _, err := io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+api.TunnelProtocol+"\r\n\r\n"); err != nil {
		c.Close()
		return nil, true, err
	}
	return struct {
		io.Reader
		io.Writer
		io.Closer
	}{rw.Reader, c, c}, true, nil
}
