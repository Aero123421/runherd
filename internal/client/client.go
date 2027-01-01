// Package client calls the admin API of a server.
package client

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/private"
)

// Client is a connection to one installation.
type Client struct {
	http    *http.Client
	mu      sync.Mutex
	servers []string // the one that worked last comes first
	token   api.Secret
	local   bool
	// Name says in messages where this leads.
	Name string
}

// New uses an access token.
func New(a pki.Access) *Client {
	return &Client{
		http: &http.Client{Timeout: time.Minute, Transport: &http.Transport{
			TLSClientConfig: pki.PinnedTLS(a.Fingerprint), ForceAttemptHTTP2: true, TLSHandshakeTimeout: 10 * time.Second,
			DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		}},
		servers: slices.Clone(a.Servers), token: api.Secret(a.Token), Name: strings.Join(a.Servers, " or "),
	}
}

// SocketName is the file in the server's data directory that lets whoever may
// open it in as an administrator.
const SocketName = "admin.sock"

// Local uses the socket of a server on this machine.
func Local(socket string) *Client {
	return &Client{
		http: &http.Client{Timeout: time.Minute, Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			},
		}},
		servers: []string{"http://runherd"}, local: true, Name: socket,
	}
}

// IsLocal reports whether the client talks directly to the local admin socket.
func (c *Client) IsLocal() bool {
	return c != nil && c.local
}

// wsaEACCES is what Windows says instead of fs.ErrPermission.
const wsaEACCES = syscall.Errno(10013)

// ErrStandby means that the server on this machine is well but does not lead.
var ErrStandby = errors.New("the server on this machine stands by, because another one leads; run this on that one")

// Env names the variable that may hold an access token.
const Env = "RUNHERD_ACCESS"

// Open finds the way to a server: the access token in the environment, the one
// from `runherd login`, or a server on this machine.
func Open() (*Client, error) {
	access := os.Getenv(Env)
	if access == "" {
		b, err := os.ReadFile(accessFile())
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		access = strings.TrimSpace(string(b))
	}
	if access != "" {
		a, err := pki.ParseAccess(access)
		if err != nil {
			return nil, err
		}
		return New(a), nil
	}
	dirs, how := []string{ServerDir()}, "try again with sudo"
	switch runtime.GOOS {
	case "linux":
		dirs = append(dirs, "/var/lib/runherd/server") // for those who are not root
	case "windows":
		how = "open the terminal with \"Run as administrator\""
	}
	for _, dir := range dirs {
		socket := filepath.Join(dir, SocketName)
		switch c, err := net.Dial("unix", socket); {
		case err == nil:
			c.Close()
			return Local(socket), nil
		case errors.Is(err, fs.ErrPermission), errors.Is(err, wsaEACCES):
			return nil, errors.New("there is a server on this machine, but only an administrator may use it: " + how)
		}
	}
	if runtime.GOOS == "darwin" && os.Geteuid() == 0 {
		return nil, errors.New("on a Mac, the server belongs to the person who has set it up: call this without sudo")
	}
	return nil, errors.New("no server found: run this on the server's machine, or sign in with `runherd login` and an access token that `runherd token create` printed there")
}

// ServerDir is the data directory of the server on this machine, if there is one.
func ServerDir() string {
	if c, err := config.LoadServer(config.DefaultFile("server")); err == nil {
		return c.DataDir
	}
	return config.DefaultDir("server")
}

func accessFile() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = config.DefaultDir("")
	}
	return filepath.Join(dir, "runherd", "access")
}

// Save keeps an access token for Open.
func Save(a pki.Access) error {
	if err := private.Dir(filepath.Dir(accessFile())); err != nil {
		return err
	}
	return private.Write(accessFile(), []byte(a.String()+"\n"))
}

// Forget removes what Save kept.
func Forget() error {
	if err := os.Remove(accessFile()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// serverError keeps the server's message as Error() while letting callers
// unwrap the typed *api.Error.
type serverError struct {
	err *api.Error
}

func (e serverError) Error() string { return e.err.Message }
func (e serverError) Unwrap() error { return e.err }

func (c *Client) serverList() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.servers)
}

func (c *Client) prefer(server string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i := slices.Index(c.servers, server); i > 0 {
		c.servers[0], c.servers[i] = c.servers[i], c.servers[0]
	}
}

// Do calls an endpoint below /api/v1/. With several servers it finds the one that
// leads.
func (c *Client) Do(ctx context.Context, method, path string, in, out any) error {
	var errs []error
	var firstErr error
	allStandby := true
	for _, server := range c.serverList() {
		h := httpjson.Client{HTTP: c.http, Base: server, Token: c.token}
		_, err := h.Do(ctx, method, "/api/v1/"+path, in, out)
		if err == nil || httpjson.Decided(err) {
			c.prefer(server)
			if e, ok := errors.AsType[*api.Error](err); ok {
				return serverError{e}
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !httpjson.CanRetry(method, err) {
			if e, ok := errors.AsType[*api.Error](err); ok {
				return serverError{e}
			}
			return fmt.Errorf("lost the server's answer: %w", err)
		}
		if !httpjson.IsCode(err, api.CodeNotLeader) {
			allStandby = false
		}
		if firstErr == nil {
			firstErr = err
		}
		errs = append(errs, fmt.Errorf("%s: %w", server, err))
	}
	if len(errs) == 0 {
		return errors.New("cannot reach the server: no server addresses configured")
	}
	if allStandby {
		return ErrStandby
	}
	if len(errs) == 1 {
		if e, ok := errors.AsType[*api.Error](firstErr); ok {
			return serverError{e}
		}
		return fmt.Errorf("cannot reach the server: %w", firstErr)
	}
	return fmt.Errorf("cannot reach the server: %w", errors.Join(errs...))
}

// Get fetches an answer of type T.
func Get[T any](ctx context.Context, c *Client, path string) (v T, err error) {
	err = c.Do(ctx, http.MethodGet, path, nil, &v)
	return v, err
}
