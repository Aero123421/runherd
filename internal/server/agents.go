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
	mux.Handle("GET /agent/v1/whoami", s.forAgents(func(_ *http.Request, a *store.Agent) (any, error) {
		return api.WhoAmI{Name: a.Name, Sizes: s.sizes(), Room: a.State.Room}, nil
	}))
	mux.Handle("POST /agent/v1/renew", s.forAgents(s.renew))
	mux.Handle("POST /agent/v1/sync", s.forAgents(s.sync))
	mux.HandleFunc("GET /agent/v1/tunnels/{id}", s.tunnel)
}

// sizes tells a machine what jobs may ask for.
func (s *Server) sizes() (out []api.Size) {
	for _, name := range slices.Sorted(maps.Keys(s.cfg.Sizes)) {
		size := s.cfg.Sizes[name]
		out = append(out, api.Size{Name: name, Platform: size.Platform(), Resources: size.Resources(), Image: size.Image})
	}
	return out
}

// forAgents lets only enrolled machines through.
func (s *Server) forAgents(fn func(r *http.Request, a *store.Agent) (any, error)) http.Handler {
	return httpjson.Handle(s.log, func(r *http.Request) (any, error) {
		a, err := s.agent(r)
		if err != nil {
			return nil, err
		}
		return fn(r, a)
	})
}

// errRemoved makes an agent end its VMs, so it is only for machines that are not on
// record.
var errRemoved = httpjson.Errorf(api.CodeRemoved, "this server has no record of this machine; add it again with a new join token")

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
		return nil, httpjson.Errorf(api.CodeUnauthorized, "a newer certificate has replaced this one; a machine that was copied or restored from a backup has to be added again")
	}
	if latest && (serial != a.CertSerial || a.PrevSerial != "") {
		// The new certificate is in use, so the old one has served.
		if _, err := s.fleet.UpdateAgent(r.Context(), agentID, func(a *store.Agent) error {
			a.CertSerial, a.PrevSerial = serial, ""
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return a, nil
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
	tokenID, secret, _ := strings.Cut(in.Token.Reveal(), ".")
	refused := httpjson.Errorf(api.CodeUnauthorized, "the join token is wrong, used up or expired")
	exists := httpjson.Errorf(api.CodeConflict, "there is already a machine named %s; remove it first or choose another name", in.Name)
	taken := slices.ContainsFunc(s.fleet.Machines(), func(m api.Machine) bool { return m.Name == in.Name })
	t, err := s.db.UseJoinToken(r.Context(), tokenID, func(t *store.JoinToken) error {
		if subtle.ConstantTimeCompare([]byte(t.Hash), []byte(secrets.Hash(secret))) != 1 {
			return refused
		}
		if taken { // the token stays good for the next attempt
			return exists
		}
		return nil
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil, refused
	}
	if err != nil {
		return nil, err
	}
	a := &store.Agent{ID: id.New("agt"), Name: in.Name, Labels: t.Labels, Facts: in.Facts, CreatedAt: time.Now().UTC(), LastSeen: time.Now().UTC()}
	cert, serial, err := s.ca.IssueAgent(in.CSR, a.ID)
	if err != nil {
		return nil, httpjson.Errorf(api.CodeBadRequest, "the certificate request is not valid: %v", err)
	}
	a.CertSerial = serial
	from, _, _ := net.SplitHostPort(r.RemoteAddr)
	if err := s.audit(r.Context(), auth.Identity{Name: t.CreatedBy}, "machine.join", a.Name, map[string]any{"id": a.ID, "address": from, "token": t.ID}); err != nil {
		return nil, err
	}
	if err := s.fleet.AddAgent(r.Context(), a); errors.Is(err, store.ErrExists) {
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
	cert, serial, err := s.ca.RenewAgent(in.CSR, a.ID, a.CertSerial)
	if err != nil {
		return nil, httpjson.Errorf(api.CodeBadRequest, "the certificate request is not valid: %v", err)
	}
	_, used := s.ca.Agent(r.TLS)
	if _, err := s.fleet.UpdateAgent(r.Context(), a.ID, func(a *store.Agent) error {
		a.PrevSerial, a.CertSerial = used, serial
		return nil
	}); err != nil {
		return nil, err
	}
	return api.RenewResponse{Certificate: cert, CA: s.ca.PEM(), Servers: s.urls()}, nil
}

func (s *Server) sync(r *http.Request, a *store.Agent) (any, error) {
	var in api.SyncRequest
	if err := httpjson.Read(r, &in); err != nil {
		return nil, err
	}
	resp, err := s.fleet.Sync(r.Context(), a.ID, in)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, errRemoved
	case errors.Is(err, fleet.ErrStale):
		return nil, httpjson.Errorf(api.CodeConflict, "%v", err)
	}
	return resp, err
}

// tunnel takes over the connection and hands it to whoever wants to talk to the
// guest.
func (s *Server) tunnel(w http.ResponseWriter, r *http.Request) {
	a, err := s.agent(r)
	if err != nil {
		httpjson.WriteError(s.log, w, r, err)
		return
	}
	conn, err := hijack(w, r)
	if err != nil {
		httpjson.WriteError(s.log, w, r, err)
		return
	}
	if err := s.fleet.Accept(a.ID, r.PathValue("id"), conn); err != nil {
		conn.Close()
	}
}

// hijack switches an HTTP/1.1 connection to raw bytes.
func hijack(w http.ResponseWriter, r *http.Request) (io.ReadWriteCloser, error) {
	if r.Header.Get("Upgrade") != api.TunnelProtocol {
		return nil, httpjson.Errorf(api.CodeBadRequest, "this address needs an upgrade to %s", api.TunnelProtocol)
	}
	c, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, httpjson.Errorf(api.CodeBadRequest, "tunnels need HTTP/1.1")
	}
	_ = c.SetDeadline(time.Time{})
	if _, err := io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+api.TunnelProtocol+"\r\n\r\n"); err != nil {
		c.Close()
		return nil, err
	}
	return struct {
		io.Reader
		io.Writer
		io.Closer
	}{rw.Reader, c, c}, nil
}
