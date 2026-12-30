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
	"time"

	"runherd/internal/api"
	"runherd/internal/version"
)

// dialTunnel opens /agent/v1/tunnels/{id} and returns the raw connection behind
// it. It uses HTTP/1.1 on a connection of its own, because HTTP/2 cannot hand a
// connection over.
func (l *Link) dialTunnel(ctx context.Context, id string) (io.ReadWriteCloser, error) {
	var errs []error
	for _, server := range l.servers() {
		c, err := l.dialTunnelAt(ctx, server, id)
		if err == nil {
			return c, nil
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}

func (l *Link) dialTunnelAt(ctx context.Context, server, id string) (io.ReadWriteCloser, error) {
	u, err := url.Parse(server)
	if err != nil {
		return nil, err
	}
	conf := l.http.Transport.(*http.Transport).TLSClientConfig.Clone()
	conf.NextProtos = []string{"http/1.1"}
	d := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}, Config: conf}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "443")
	}
	c, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/agent/v1/tunnels/"+url.PathEscape(id), nil)
	if err != nil {
		c.Close()
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", api.TunnelProtocol)
	req.Header.Set("User-Agent", version.UserAgent)
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	if err := req.Write(c); err != nil {
		c.Close()
		return nil, err
	}
	r := bufio.NewReader(c)
	resp, err := http.ReadResponse(r, req)
	if err != nil {
		c.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		c.Close()
		return nil, fmt.Errorf("the server answered %s", resp.Status)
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
