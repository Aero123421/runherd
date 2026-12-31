package agent

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/version"
)

const (
	tunnelDialBudget   = 20 * time.Second
	tunnelAttemptMax   = 20 * time.Second
	tunnelConnectMax   = 10 * time.Second
	tunnelGuestDialMax = 10 * time.Second
)

// dialTunnel opens /agent/v1/tunnels/{id} and returns the raw connection behind
// it. It uses HTTP/1.1 on a connection of its own, because HTTP/2 cannot hand a
// connection over.
func (l *Link) dialTunnel(ctx context.Context, id string) (io.ReadWriteCloser, error) {
	servers := l.servers()
	if len(servers) == 0 {
		return nil, errors.New("no server addresses configured")
	}
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		deadline = time.Now().Add(tunnelDialBudget)
	}
	var errs []error
	for i, server := range servers {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			errs = append(errs, context.DeadlineExceeded)
			break
		}
		left := len(servers) - i
		timeout := min(remaining/time.Duration(left), tunnelAttemptMax)
		attemptCtx, stop := context.WithTimeout(ctx, timeout)
		c, err := l.dialTunnelAt(attemptCtx, server, id)
		attemptTimedOut := errors.Is(context.Cause(attemptCtx), context.DeadlineExceeded)
		stop()
		if err == nil {
			l.prefer(server)
			return c, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if attemptTimedOut {
			l.advance(server)
		}
		errs = append(errs, fmt.Errorf("%s: %w", server, err))
	}
	return nil, errors.Join(errs...)
}

func tunnelURL(u *url.URL, id string) string {
	tu := *u
	tu.RawQuery, tu.Fragment, tu.RawFragment = "", "", ""
	basePath := strings.TrimRight(u.Path, "/")
	baseRaw := strings.TrimRight(u.EscapedPath(), "/")
	tu.Path = basePath + "/agent/v1/tunnels/" + id
	tu.RawPath = baseRaw + "/agent/v1/tunnels/" + url.PathEscape(id)
	return tu.String()
}

func (l *Link) dialTunnelAt(ctx context.Context, server, id string) (io.ReadWriteCloser, error) {
	u, host, err := parseServerURL(server)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return nil, fmt.Errorf("tunnel server URL %q must use https", server)
	}
	conf := l.tls.Clone()
	conf.NextProtos = []string{"http/1.1"}
	d := &tls.Dialer{NetDialer: &net.Dialer{Timeout: tunnelConnectMax, KeepAlive: 30 * time.Second}, Config: conf}
	c, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tunnelURL(u, id), nil)
	if err != nil {
		stop()
		c.Close()
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", api.TunnelProtocol)
	req.Header.Set("User-Agent", version.UserAgent)
	if deadline, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(deadline)
	} else {
		_ = c.SetDeadline(time.Now().Add(tunnelAttemptMax))
	}
	if err := req.Write(c); err != nil {
		stop()
		c.Close()
		return nil, err
	}
	r := bufio.NewReader(c)
	resp, err := http.ReadResponse(r, req)
	if err != nil {
		stop()
		c.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		stop()
		c.Close()
		return nil, fmt.Errorf("the server answered %s", resp.Status)
	}
	if !stop() {
		c.Close()
		return nil, ctx.Err()
	}
	_ = c.SetDeadline(time.Time{})
	return &bufferedConn{Conn: c, r: r}, nil
}

// bufferedConn is a connection of which some bytes were read ahead.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func (c *bufferedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errors.ErrUnsupported
}
