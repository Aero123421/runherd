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
	b, err := json.Marshal(id)
	if err != nil {
		return err
	}
	if err := private.Dir(dir); err != nil {
		return err
	}
	return private.Write(filepath.Join(dir, identityFile), b)
}

// Join trades a join token for an identity and stores it in dir.
func Join(ctx context.Context, dir, joinToken, name string, facts api.Facts) error {
	j, err := pki.ParseJoin(joinToken)
	if err != nil {
		return err
	}
	key, csr, err := pki.NewKey()
	if err != nil {
		return err
	}
	req := api.EnrollRequest{Token: api.Secret(j.ID + "." + j.Secret), CSR: csr, Name: name, Facts: facts}
	client := &http.Client{Timeout: 30 * time.Second, Transport: transport(pki.PinnedTLS(j.Fingerprint))}
	var errs []error
	for _, server := range j.Servers {
		var resp api.EnrollResponse
		c := httpjson.Client{HTTP: client, Base: server}
		if _, err := c.Do(ctx, http.MethodPost, "/agent/v1/enroll", req, &resp); httpjson.Decided(err) {
			return err
		} else if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", server, err))
			continue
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
	l.http = &http.Client{Transport: transport(l.tls)}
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

// LocalAddr is the address of this machine that faces the server.
func (l *Link) LocalAddr() (netip.Addr, error) {
	u, err := url.Parse(l.servers()[0])
	if err != nil {
		return netip.Addr{}, err
	}
	// This sends nothing, it only asks the system for the way there.
	c, err := net.Dial("udp", u.Host)
	if err != nil {
		return netip.Addr{}, err
	}
	defer c.Close()
	a, err := netip.ParseAddrPort(c.LocalAddr().String())
	return a.Addr().Unmap(), err
}

func (l *Link) servers() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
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
	for i, s := range l.id.Servers {
		if s == server {
			l.next = i
		}
	}
}

// Do calls the server that leads. Every server is tried once.
func (l *Link) Do(ctx context.Context, method, path string, in, out any) (bool, error) {
	var errs []error
	for _, server := range l.servers() {
		c := httpjson.Client{HTTP: l.client(), Base: server}
		got, err := c.Do(ctx, method, path, in, out)
		if err == nil {
			l.prefer(server)
			return got, nil
		}
		if httpjson.Decided(err) {
			l.prefer(server)
			return false, err
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if runtime.GOOS == "darwin" && errors.Is(err, syscall.EHOSTUNREACH) {
			err = fmt.Errorf("%w; if it stays like this, allow Runherd to use the local network in System Settings > Privacy & Security > Local Network", err)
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
	if _, err := l.Do(ctx, http.MethodPost, "/agent/v1/renew", api.RenewRequest{CSR: csr}, &resp); err != nil {
		return err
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
