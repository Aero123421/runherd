// Package agent runs on every machine that lends its power. It keeps one request
// open to the server, runs the VMs the server asks for, and serves its guests.
package agent

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/private"
)

// Identity is who this machine is to the server.
type Identity struct {
	AgentID     string   `json:"agent_id"`
	Generation  uint64   `json:"generation,omitempty"`
	Key         string   `json:"key"`         // PEM
	Certificate string   `json:"certificate"` // PEM
	CA          string   `json:"ca"`          // PEM
	Servers     []string `json:"servers"`
}

const identityFile = "identity.json"

// ErrNotJoined means the machine has never been added to a server.
var ErrNotJoined = errors.New("this machine has not joined a server yet, run `runherd machine add` on the server and follow what it prints")

func loadIdentity(dir string) (*Identity, error) {
	b, err := os.ReadFile(filepath.Join(dir, identityFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotJoined
	}
	if err != nil {
		return nil, err
	}
	id := &Identity{}
	return id, json.Unmarshal(b, id)
}

func (id *Identity) save(dir string) error {
	if err := pki.ValidateServerURLs(id.Servers); err != nil {
		return fmt.Errorf("invalid agent server URL: %w", err)
	}
	b, err := json.Marshal(id)
	if err != nil {
		return err
	}
	if err := private.Dir(dir); err != nil {
		return err
	}
	return private.Write(filepath.Join(dir, identityFile), b)
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// Join trades a join token for an identity and stores it in dir.
func Join(ctx context.Context, dir, joinToken, name string, facts api.Facts) error {
	j, err := pki.ParseJoin(joinToken)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 30 * time.Second, Transport: transport(pki.PinnedTLS(j.Fingerprint)), CheckRedirect: noRedirect}
	return joinWithClient(ctx, dir, j, name, facts, client)
}

func joinWithClient(ctx context.Context, dir string, j pki.Join, name string, facts api.Facts, client *http.Client) error {
	key, csr, err := pki.NewKey()
	if err != nil {
		return err
	}
	req := api.EnrollRequest{Token: api.Secret(j.ID + "." + j.Secret), CSR: csr, Name: name, Facts: facts}
	var errs []error
	for _, server := range j.Servers {
		var resp api.EnrollResponse
		c := httpjson.Client{HTTP: client, Base: server}
		got, err := c.Do(ctx, http.MethodPost, "/agent/v1/enroll", req, &resp)
		if err != nil {
			if httpjson.Decided(err) {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !httpjson.Replayable(err) {
				return fmt.Errorf("%s: %w", server, err)
			}
			errs = append(errs, fmt.Errorf("%s: %w", server, err))
			continue
		}
		if !got || strings.TrimSpace(resp.AgentID) == "" || strings.TrimSpace(resp.Certificate) == "" || strings.TrimSpace(resp.CA) == "" {
			return fmt.Errorf("%s: the server gave an incomplete enroll response", server)
		}
		if err := j.CheckCA(resp.CA); err != nil {
			return fmt.Errorf("%s: %w", server, err)
		}
		if _, err := tls.X509KeyPair([]byte(resp.Certificate), []byte(key)); err != nil {
			return fmt.Errorf("%s: the server gave an invalid agent certificate: %w", server, err)
		}
		servers := resp.Servers
		if len(servers) == 0 {
			servers = j.Servers
		}
		id := &Identity{AgentID: resp.AgentID, Key: key, Certificate: resp.Certificate, CA: resp.CA, Servers: servers}
		return id.save(dir)
	}
	return errors.Join(errs...)
}

// Link is the authenticated way to the server. It renews its certificate and
// moves on to another server when one does not answer.
type Link struct {
	dir string
	tls *tls.Config

	mu   sync.Mutex
	http *http.Client // its connections all use cert
	id   *Identity
	cert *tls.Certificate
	next int // index of the server that worked last
}

// OpenLink loads the machine's identity from dir. It fails with ErrNotJoined when
// there is none.
func OpenLink(dir string) (*Link, error) {
	id, err := loadIdentity(dir)
	if err != nil {
		return nil, err
	}
	if err := pki.ValidateServerURLs(id.Servers); err != nil {
		return nil, fmt.Errorf("invalid agent server URL: %w", err)
	}
	l := &Link{dir: dir}
	if l.tls, err = pki.ClientTLS(id.CA, l.certificate); err != nil {
		return nil, err
	}
	return l, l.use(id)
}

// transport leads to the server, which is in the same network. It gives up on an
// address soon, because there may be others, and notices when a connection has
// died while this machine slept.
func transport(conf *tls.Config) *http.Transport {
	return &http.Transport{
		TLSClientConfig: conf, ForceAttemptHTTP2: true,
		DialContext:         (&net.Dialer{Timeout: 4 * time.Second}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 90 * time.Second, MaxIdleConnsPerHost: 8,
		HTTP2: &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 10 * time.Second},
	}
}

// BeginSync reserves the next generation before any probe or sync can be sent.
// Call it once at startup, before starting certificate renewal.
func (l *Link) BeginSync() (SyncSession, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	next := *l.id
	next.Generation++
	if next.Generation == 0 {
		return SyncSession{}, errors.New("agent generation exhausted")
	}
	if err := next.save(l.dir); err != nil {
		return SyncSession{}, fmt.Errorf("save agent generation: %w", err)
	}
	l.id = &next
	return SyncSession{generation: next.Generation}, nil
}

// AgentID is the name the server gave this machine.
func (l *Link) AgentID() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.id.AgentID
}

func (l *Link) use(id *Identity) error {
	pair, err := tls.X509KeyPair([]byte(id.Certificate), []byte(id.Key))
	if err != nil {
		return err
	}
	l.mu.Lock()
	l.id, l.cert, l.next = id, &pair, 0
	l.mu.Unlock()
	l.reconnect()
	return nil
}

// reconnect leaves the present connections to the requests that use them. A
// connection keeps the certificate it began with, and the server stops accepting
// that once it has seen its successor.
func (l *Link) reconnect() {
	l.mu.Lock()
	old := l.http
	l.http = &http.Client{Transport: transport(l.tls), CheckRedirect: noRedirect}
	l.mu.Unlock()
	if old != nil {
		old.CloseIdleConnections()
	}
}

func (l *Link) client() *http.Client {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.http
}

func (l *Link) certificate() (*tls.Certificate, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cert, nil
}

// PeerTLS is for connections between agents of the same server, both ways.
func (l *Link) PeerTLS() (*tls.Config, error) {
	l.mu.Lock()
	ca := l.id.CA
	l.mu.Unlock()
	return pki.PeerTLS(ca, l.certificate)
}

func parseServerURL(raw string) (*url.URL, string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, "", err
	}
	host := u.Hostname()
	if host == "" {
		return nil, "", fmt.Errorf("server URL %q has no host", raw)
	}
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		default:
			return nil, "", fmt.Errorf("server URL %q has no port", raw)
		}
	}
	return u, net.JoinHostPort(host, port), nil
}

// LocalAddr is the address of this machine that faces the server.
func (l *Link) LocalAddr() (netip.Addr, error) {
	servers := l.servers()
	if len(servers) == 0 {
		return netip.Addr{}, errors.New("no server addresses configured")
	}
	var errs []error
	for _, server := range servers {
		_, addr, err := parseServerURL(server)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", server, err))
			continue
		}
		// This sends nothing, it only asks the system for the way there.
		c, err := net.Dial("udp", addr)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", server, err))
			continue
		}
		a, err := netip.ParseAddrPort(c.LocalAddr().String())
		c.Close()
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", server, err))
			continue
		}
		return a.Addr().Unmap(), nil
	}
	return netip.Addr{}, errors.Join(errs...)
}

func (l *Link) servers() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.id == nil || len(l.id.Servers) == 0 {
		return nil
	}
	n := len(l.id.Servers)
	out := make([]string, 0, n)
	for i := range n {
		out = append(out, l.id.Servers[(l.next+i)%n])
	}
	return out
}

func (l *Link) prefer(server string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.id == nil {
		return
	}
	for i, s := range l.id.Servers {
		if s == server {
			l.next = i
		}
	}
}

func (l *Link) advance(server string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.id == nil || len(l.id.Servers) < 2 {
		return
	}
	n := len(l.id.Servers)
	if l.id.Servers[l.next%n] == server {
		l.next = (l.next + 1) % n
	}
}

const (
	syncAttemptGrace     = 5 * time.Second
	defaultRequestBudget = 15 * time.Second
)

// Only sync and the read-only peer check may cut a call short to try another server.
func linkAttempt(method, path string, in any, remaining time.Duration, hasDeadline bool, idx, total int) (attemptIn any, timeout time.Duration, canRotate bool) {
	uPath, _, _ := strings.Cut(path, "?")
	if method == http.MethodPost && uPath == api.PeerCheckPath {
		if left := total - idx; hasDeadline && left > 1 {
			timeout = remaining / time.Duration(left)
		} else if !hasDeadline {
			timeout = defaultRequestBudget
		}
		return in, timeout, true
	}
	if method != http.MethodPost || uPath != "/agent/v1/sync" {
		return in, 0, false
	}
	var req api.SyncRequest
	switch v := in.(type) {
	case api.SyncRequest:
		req = v
	case *api.SyncRequest:
		if v == nil {
			return in, 0, false
		}
		req = *v
	default:
		return in, 0, false
	}
	left := total - idx
	waitDur := min(max(time.Duration(req.WaitSeconds)*time.Second, 0), api.MaxPoll)
	if !hasDeadline {
		if waitDur == 0 {
			timeout = defaultRequestBudget
		} else {
			timeout = waitDur + syncAttemptGrace
		}
	} else if left > 1 {
		if waitDur == 0 {
			timeout = min(remaining/time.Duration(left), defaultRequestBudget)
		} else if remaining > waitDur+syncAttemptGrace && (idx == 0 || remaining-(waitDur+syncAttemptGrace) >= time.Duration(left-1)*syncAttemptGrace) {
			timeout = waitDur + syncAttemptGrace
		} else if idx > 0 {
			// Divide what remains so every fallback server gets a turn.
			timeout = min(remaining/time.Duration(left), waitDur+syncAttemptGrace)
		}
	}
	attemptIn = in
	if idx > 0 && hasDeadline && waitDur > 0 {
		budget := remaining
		if timeout > 0 && timeout < budget {
			budget = timeout
		}
		if budget <= waitDur+syncAttemptGrace {
			clamped := 0
			if budget > syncAttemptGrace+time.Second {
				clamped = int((budget - syncAttemptGrace) / time.Second)
			}
			if clamped < req.WaitSeconds {
				req.WaitSeconds = clamped
				attemptIn = req
			}
		}
	}
	return attemptIn, timeout, true
}

// Do calls the server that leads. Safe requests and explicitly retryable calls
// try every server once; non-idempotent requests only move to another server
// when the error proves the attempt was not executed.
func (l *Link) Do(ctx context.Context, method, path string, in, out any) (bool, error) {
	return l.do(ctx, method, path, in, out, nil)
}

// Validate each reply before preferring that server or ending a retryable call.
func (l *Link) do(ctx context.Context, method, path string, in, out any, validate func(bool) error) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	servers := l.servers()
	if len(servers) == 0 {
		return false, errors.New("no server addresses configured")
	}
	deadline, hasDeadline := ctx.Deadline()
	var errs []error
	for i, server := range servers {
		var remaining time.Duration
		if hasDeadline {
			remaining = time.Until(deadline)
			if remaining <= 0 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				return false, context.DeadlineExceeded
			}
		}
		attemptIn, timeout, canRotate := linkAttempt(method, path, in, remaining, hasDeadline, i, len(servers))
		attemptCtx, stop := ctx, func() {}
		if timeout > 0 {
			attemptCtx, stop = context.WithTimeout(ctx, timeout)
		}
		c := httpjson.Client{HTTP: l.client(), Base: server}
		got, err := c.Do(attemptCtx, method, path, attemptIn, out)
		if err == nil && validate != nil {
			err = validate(got)
		}
		attemptTimedOut := timeout > 0 && errors.Is(context.Cause(attemptCtx), context.DeadlineExceeded)
		stop()
		if err == nil {
			l.prefer(server)
			return got, nil
		}
		if httpjson.Decided(err) {
			l.prefer(server)
			return false, err
		}
		if ctx.Err() != nil {
			if canRotate && len(servers) > 1 && errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
				l.advance(server)
			}
			return false, ctx.Err()
		}
		if attemptTimedOut {
			l.advance(server)
		}
		if runtime.GOOS == "darwin" && errors.Is(err, syscall.EHOSTUNREACH) {
			err = fmt.Errorf("%w; if it stays like this, allow Runherd to use the local network in System Settings > Privacy & Security > Local Network", err)
		}
		if !canRotate && !httpjson.CanRetry(method, err) {
			return false, fmt.Errorf("%s: %w", server, err)
		}
		errs = append(errs, fmt.Errorf("%s: %w", server, err))
	}
	return false, errors.Join(errs...)
}

// renew gets a new certificate when a third of the current one's life is over.
func (l *Link) renew(ctx context.Context) error {
	cert, _ := l.certificate()
	if time.Until(cert.Leaf.NotAfter) > pki.AgentLife*2/3 {
		return nil
	}
	return l.replace(ctx)
}

func (l *Link) replace(ctx context.Context) error {
	key, csr, err := pki.NewKey()
	if err != nil {
		return err
	}
	var resp api.RenewResponse
	got, err := l.Do(ctx, http.MethodPost, "/agent/v1/renew", api.RenewRequest{CSR: csr}, &resp)
	if err != nil {
		return err
	}
	if !got || strings.TrimSpace(resp.Certificate) == "" || strings.TrimSpace(resp.CA) == "" {
		return errors.New("the server gave an incomplete renew response")
	}
	if _, err := tls.X509KeyPair([]byte(resp.Certificate), []byte(key)); err != nil {
		return fmt.Errorf("the server gave an invalid renewed certificate: %w", err)
	}
	if _, err := pki.ClientTLS(resp.CA, nil); err != nil {
		return fmt.Errorf("the server gave an invalid CA certificate: %w", err)
	}
	l.mu.Lock()
	id := *l.id
	l.mu.Unlock()
	id.Key, id.Certificate, id.CA = key, resp.Certificate, resp.CA
	if len(resp.Servers) > 0 {
		id.Servers = resp.Servers
	}
	// Store first: the server only accepts the old certificate until the new one
	// is used.
	if err := id.save(l.dir); err != nil {
		return err
	}
	return l.use(&id)
}
