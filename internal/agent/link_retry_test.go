package agent

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/secrets"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func TestSyncWithoutDeadlineTimesOutForLastServer(t *testing.T) {
	t.Run("single server zero wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := &Link{
				id: &Identity{Servers: []string{"https://one.example:7443"}},
				http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					<-r.Context().Done()
					return nil, r.Context().Err()
				})},
			}
			start := time.Now()
			_, err := l.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "ses", Seq: 1, WaitSeconds: 0}, &api.SyncResponse{})
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("got %v, want DeadlineExceeded", err)
			}
			if took := time.Since(start); took != defaultRequestBudget {
				t.Fatalf("took %s, want %s", took, defaultRequestBudget)
			}
		})
	})

	t.Run("single server long poll", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := &Link{
				id: &Identity{Servers: []string{"https://one.example:7443"}},
				http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					<-r.Context().Done()
					return nil, r.Context().Err()
				})},
			}
			start := time.Now()
			_, err := l.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "ses", Seq: 1, WaitSeconds: 25}, &api.SyncResponse{})
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("got %v, want DeadlineExceeded", err)
			}
			want := 25*time.Second + syncAttemptGrace
			if took := time.Since(start); took != want {
				t.Fatalf("took %s, want %s", took, want)
			}
		})
	})

	t.Run("two servers both hang without deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var hits atomic.Int32
			l := &Link{
				id: &Identity{Servers: []string{"https://one.example:7443", "https://two.example:7443"}},
				http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					hits.Add(1)
					<-r.Context().Done()
					return nil, r.Context().Err()
				})},
			}
			start := time.Now()
			_, err := l.Do(t.Context(), http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "ses", Seq: 1, WaitSeconds: 25}, &api.SyncResponse{})
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("got %v, want DeadlineExceeded", err)
			}
			want := 2 * (25*time.Second + syncAttemptGrace)
			if hits.Load() != 2 || time.Since(start) != want {
				t.Fatalf("hits=%d took=%s, want 2 and %s", hits.Load(), time.Since(start), want)
			}
		})
	})

	t.Run("peer check single server without deadline", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l := &Link{
				id: &Identity{Servers: []string{"https://one.example:7443"}},
				http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					<-r.Context().Done()
					return nil, r.Context().Err()
				})},
			}
			start := time.Now()
			_, err := l.Do(t.Context(), http.MethodPost, api.PeerCheckPath, api.PeerCheckRequest{AgentID: "agt"}, &api.PeerCheckResponse{})
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("got %v, want DeadlineExceeded", err)
			}
			if took := time.Since(start); took != defaultRequestBudget {
				t.Fatalf("took %s, want %s", took, defaultRequestBudget)
			}
		})
	})
}

func TestNonIdempotentPostRetryPolicy(t *testing.T) {
	const (
		s1 = "https://one.example:7443"
		s2 = "https://two.example:7443"
	)

	t.Run("does not replay on ambiguous errors", func(t *testing.T) {
		cases := []struct {
			name string
			do   func(*http.Request) (*http.Response, error)
		}{
			{"eof", func(*http.Request) (*http.Response, error) { return nil, io.EOF }},
			{"read_reset", func(*http.Request) (*http.Response, error) {
				return nil, &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")}
			}},
			{"unavailable_503", func(r *http.Request) (*http.Response, error) {
				return jsonResp(r, http.StatusServiceUnavailable, `{"code":"unavailable","message":"busy"}`), nil
			}},
			{"html_503", func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Status:     "503 Service Unavailable",
					Header:     http.Header{"Content-Type": []string{"text/html"}},
					Body:       io.NopCloser(io.LimitReader(io.NopCloser(netReader("<html>503</html>")), 1024)),
					Request:    r,
				}, nil
			}},
			{"html_502", func(r *http.Request) (*http.Response, error) {
				return jsonResp(r, http.StatusBadGateway, `<html>Bad Gateway</html>`), nil
			}},
			{"truncated_503", func(r *http.Request) (*http.Response, error) {
				return jsonResp(r, http.StatusServiceUnavailable, `{"code":"not_lea`), nil
			}},
			{"empty_500", func(r *http.Request) (*http.Response, error) {
				return jsonResp(r, http.StatusInternalServerError, ``), nil
			}},
			{"truncated_200", func(r *http.Request) (*http.Response, error) {
				return jsonResp(r, http.StatusOK, `{"certificate":`), nil
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var s1Hits, s2Hits atomic.Int32
				l := &Link{
					id: &Identity{Servers: []string{s1, s2}},
					http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.URL.Host == "one.example:7443" {
							s1Hits.Add(1)
							return tc.do(r)
						}
						s2Hits.Add(1)
						return jsonResp(r, http.StatusOK, `{}`), nil
					})},
				}
				if _, err := l.Do(t.Context(), http.MethodPost, "/agent/v1/renew", api.RenewRequest{CSR: "csr"}, &api.RenewResponse{}); err == nil {
					t.Fatal("expected error")
				}
				if s1Hits.Load() != 1 || s2Hits.Load() != 0 || l.servers()[0] != s1 {
					t.Fatalf("s1=%d s2=%d first=%s, want 1, 0, %s", s1Hits.Load(), s2Hits.Load(), l.servers()[0], s1)
				}
			})
		}
	})

	t.Run("retries on explicit not_leader and dial failures", func(t *testing.T) {
		cases := []struct {
			name string
			do   func(*http.Request) (*http.Response, error)
		}{
			{"not_leader", func(r *http.Request) (*http.Response, error) {
				return jsonResp(r, http.StatusServiceUnavailable, `{"code":"not_leader","message":"standby"}`), nil
			}},
			{"dial_refused", func(*http.Request) (*http.Response, error) {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
			}},
			{"dns_error", func(*http.Request) (*http.Response, error) {
				return nil, &net.DNSError{Err: "no such host", Name: "one.example"}
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var s1Hits, s2Hits atomic.Int32
				l := &Link{
					id: &Identity{Servers: []string{s1, s2}},
					http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.URL.Host == "one.example:7443" {
							s1Hits.Add(1)
							return tc.do(r)
						}
						s2Hits.Add(1)
						return jsonResp(r, http.StatusOK, `{"certificate":"ok"}`), nil
					})},
				}
				var resp api.RenewResponse
				if _, err := l.Do(t.Context(), http.MethodPost, "/agent/v1/renew", api.RenewRequest{CSR: "csr"}, &resp); err != nil {
					t.Fatalf("renew failed: %v", err)
				}
				if resp.Certificate != "ok" || s1Hits.Load() != 1 || s2Hits.Load() != 1 || l.servers()[0] != s2 {
					t.Fatalf("resp=%+v s1=%d s2=%d first=%s", resp, s1Hits.Load(), s2Hits.Load(), l.servers()[0])
				}
			})
		}
	})

	t.Run("not_leader preserved for caller if all servers standby", func(t *testing.T) {
		l := &Link{
			id: &Identity{Servers: []string{s1, s2}},
			http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return jsonResp(r, http.StatusServiceUnavailable, `{"code":"not_leader","message":"standby"}`), nil
			})},
		}
		_, err := l.Do(t.Context(), http.MethodPost, "/agent/v1/renew", api.RenewRequest{CSR: "csr"}, &api.RenewResponse{})
		if !httpjson.IsCode(err, api.CodeNotLeader) {
			t.Fatalf("got %v, want %s", err, api.CodeNotLeader)
		}
	})
}

type netReader string

func (s netReader) Read(p []byte) (int, error) { return copy(p, s), io.EOF }

func TestSyncAndPeerCheckFailoverOnBrokenReplies(t *testing.T) {
	const (
		s1 = "https://one.example:7443"
		s2 = "https://two.example:7443"
	)
	endpoints := []struct {
		name string
		path string
		in   any
		out  func() any
		ok   string
	}{
		{"sync", "/agent/v1/sync", api.SyncRequest{Session: "ses", Seq: 1}, func() any { return &api.SyncResponse{} }, `{"revision":"ok"}`},
		{"peer_check", api.PeerCheckPath, api.PeerCheckRequest{AgentID: "agt"}, func() any { return &api.PeerCheckResponse{} }, `{"allowed":true}`},
	}
	broken := []struct {
		name string
		do   func(*http.Request) (*http.Response, error)
	}{
		{"html_503", func(r *http.Request) (*http.Response, error) {
			return jsonResp(r, http.StatusServiceUnavailable, `<html>Service Unavailable</html>`), nil
		}},
		{"html_502", func(r *http.Request) (*http.Response, error) {
			return jsonResp(r, http.StatusBadGateway, `<html>Bad Gateway</html>`), nil
		}},
		{"truncated_503", func(r *http.Request) (*http.Response, error) {
			return jsonResp(r, http.StatusServiceUnavailable, `{"code":"not_lea`), nil
		}},
		{"truncated_200", func(r *http.Request) (*http.Response, error) {
			return jsonResp(r, http.StatusOK, `{"revision":`), nil
		}},
		{"eof", func(*http.Request) (*http.Response, error) {
			return nil, io.EOF
		}},
	}
	for _, ep := range endpoints {
		for _, bc := range broken {
			t.Run(ep.name+"/"+bc.name, func(t *testing.T) {
				var s1Hits, s2Hits atomic.Int32
				l := &Link{
					id: &Identity{Servers: []string{s1, s2}},
					http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if r.URL.Host == "one.example:7443" {
							s1Hits.Add(1)
							return bc.do(r)
						}
						s2Hits.Add(1)
						return jsonResp(r, http.StatusOK, ep.ok), nil
					})},
				}
				if _, err := l.Do(t.Context(), http.MethodPost, ep.path, ep.in, ep.out()); err != nil {
					t.Fatalf("%s/%s failed: %v", ep.name, bc.name, err)
				}
				if s1Hits.Load() != 1 || s2Hits.Load() != 1 || l.servers()[0] != s2 {
					t.Fatalf("s1=%d s2=%d first=%s, want 1, 1, %s", s1Hits.Load(), s2Hits.Load(), l.servers()[0], s2)
				}
			})
		}
		t.Run(ep.name+"/decided_error_stops", func(t *testing.T) {
			var s1Hits, s2Hits atomic.Int32
			l := &Link{
				id: &Identity{Servers: []string{s1, s2}},
				http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "one.example:7443" {
						s1Hits.Add(1)
						return jsonResp(r, http.StatusForbidden, `{"code":"forbidden","message":"no"}`), nil
					}
					s2Hits.Add(1)
					return jsonResp(r, http.StatusOK, ep.ok), nil
				})},
			}
			_, err := l.Do(t.Context(), http.MethodPost, ep.path, ep.in, ep.out())
			if !httpjson.IsCode(err, api.CodeForbidden) || s1Hits.Load() != 1 || s2Hits.Load() != 0 {
				t.Fatalf("err=%v s1=%d s2=%d, want forbidden with 1,0 hits", err, s1Hits.Load(), s2Hits.Load())
			}
		})
	}
}

func TestJoinRetryPolicy(t *testing.T) {
	const (
		s1 = "https://one.example:7443"
		s2 = "https://two.example:7443"
		s3 = "https://three.example:7443"
	)
	box, err := secrets.Open(t.Context(), config.KeySource{File: filepath.Join(t.TempDir(), "key")}, true)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := pki.Open(t.Context(), storetest.Open(t), box)
	if err != nil {
		t.Fatal(err)
	}
	baseJoin := pki.Join{ID: "j1", Secret: "sec", Fingerprint: ca.Fingerprint(), Servers: []string{s1, s2}}
	reply := func(r *http.Request, root string, servers []string) (*http.Response, error) {
		var req api.EnrollRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, err
		}
		cert, _, err := ca.IssueAgent(req.CSR, "a1")
		if err != nil {
			return nil, err
		}
		b, err := json.Marshal(api.EnrollResponse{AgentID: "a1", Certificate: cert, CA: root, Servers: servers})
		if err != nil {
			return nil, err
		}
		return jsonResp(r, http.StatusOK, string(b)), nil
	}
	for _, tc := range []struct {
		name, pin, root string
		servers         []string
	}{
		{"different CA", "different", ca.PEM(), nil},
		{"additional root", ca.Fingerprint(), ca.PEM() + ca.PEM(), nil},
		{"insecure server", ca.Fingerprint(), ca.PEM(), []string{s1, "http://two.example:7443"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits int
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				hits++
				return reply(r, tc.root, tc.servers)
			})}
			j := baseJoin
			j.Fingerprint = tc.pin
			dir := t.TempDir()
			if err := joinWithClient(t.Context(), dir, j, "host", api.Facts{}, client); err == nil || hits != 1 {
				t.Errorf("got %v after %d attempts, want refusal after one", err, hits)
			}
			if _, err := os.Stat(filepath.Join(dir, identityFile)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("saved an invalid identity")
			}
		})
	}

	t.Run("does not replay on ambiguous errors", func(t *testing.T) {
		cases := []struct {
			name string
			do   func(*http.Request) (*http.Response, error)
		}{
			{"eof", func(*http.Request) (*http.Response, error) { return nil, io.EOF }},
			{"read_reset", func(*http.Request) (*http.Response, error) {
				return nil, &net.OpError{Op: "read", Net: "tcp", Err: errors.New("connection reset")}
			}},
			{"deadline", func(*http.Request) (*http.Response, error) { return nil, context.DeadlineExceeded }},
			{"unavailable_503", func(r *http.Request) (*http.Response, error) {
				return jsonResp(r, http.StatusServiceUnavailable, `{"code":"unavailable","message":"busy"}`), nil
			}},
			{"html_502", func(r *http.Request) (*http.Response, error) {
				return jsonResp(r, http.StatusBadGateway, `<html>Bad Gateway</html>`), nil
			}},
			{"html_503", func(r *http.Request) (*http.Response, error) {
				return jsonResp(r, http.StatusServiceUnavailable, `<html>Service Unavailable</html>`), nil
			}},
			{"truncated_503", func(r *http.Request) (*http.Response, error) {
				return jsonResp(r, http.StatusServiceUnavailable, `{"code":"not_lea`), nil
			}},
			{"truncated_200", func(r *http.Request) (*http.Response, error) {
				return jsonResp(r, http.StatusOK, `{"agent_id":`), nil
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var s1Hits, s2Hits atomic.Int32
				c := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "one.example:7443" {
						s1Hits.Add(1)
						return tc.do(r)
					}
					s2Hits.Add(1)
					return jsonResp(r, http.StatusOK, `{"agent_id":"a1"}`), nil
				})}
				if err := joinWithClient(t.Context(), t.TempDir(), baseJoin, "host", api.Facts{}, c); err == nil {
					t.Fatal("expected error")
				}
				if s1Hits.Load() != 1 || s2Hits.Load() != 0 {
					t.Fatalf("s1=%d s2=%d, want 1, 0", s1Hits.Load(), s2Hits.Load())
				}
			})
		}
	})

	t.Run("not_leader followed by eof returns eof without trying third", func(t *testing.T) {
		var hits atomic.Int32
		j := pki.Join{ID: "j1", Secret: "sec", Fingerprint: "fp", Servers: []string{s1, s2, s3}}
		c := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			hits.Add(1)
			if r.URL.Host == "one.example:7443" {
				return jsonResp(r, http.StatusServiceUnavailable, `{"code":"not_leader","message":"standby"}`), nil
			}
			return nil, io.EOF
		})}
		err := joinWithClient(t.Context(), t.TempDir(), j, "host", api.Facts{}, c)
		if !errors.Is(err, io.EOF) || httpjson.IsCode(err, api.CodeNotLeader) || hits.Load() != 2 {
			t.Fatalf("err=%v hits=%d, want io.EOF (not not_leader) and 2 hits", err, hits.Load())
		}
	})

	t.Run("retries on explicit not_leader and pre-send dial failures", func(t *testing.T) {
		cases := []struct {
			name string
			do   func(*http.Request) (*http.Response, error)
		}{
			{"not_leader", func(r *http.Request) (*http.Response, error) {
				return jsonResp(r, http.StatusServiceUnavailable, `{"code":"not_leader","message":"standby"}`), nil
			}},
			{"dial_refused", func(*http.Request) (*http.Response, error) {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
			}},
			{"dns_error", func(*http.Request) (*http.Response, error) {
				return nil, &net.DNSError{Err: "no such host", Name: "one.example"}
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var s1Hits, s2Hits atomic.Int32
				c := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "one.example:7443" {
						s1Hits.Add(1)
						return tc.do(r)
					}
					s2Hits.Add(1)
					return reply(r, ca.PEM(), nil)
				})}
				dir := t.TempDir()
				if err := joinWithClient(t.Context(), dir, baseJoin, "host", api.Facts{}, c); err != nil {
					t.Fatalf("join failed: %v", err)
				}
				if s1Hits.Load() != 1 || s2Hits.Load() != 1 {
					t.Fatalf("s1=%d s2=%d, want 1, 1", s1Hits.Load(), s2Hits.Load())
				}
			})
		}
	})

	t.Run("preserves caller cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var hits atomic.Int32
		c := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			hits.Add(1)
			cancel()
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: context.Canceled}
		})}
		err := joinWithClient(ctx, t.TempDir(), baseJoin, "host", api.Facts{}, c)
		if !errors.Is(err, context.Canceled) || hits.Load() != 1 {
			t.Fatalf("err=%v hits=%d, want Canceled and 1 hit", err, hits.Load())
		}
	})
}

func TestDialTunnelSharesBudgetAcrossHangingFirstServer(t *testing.T) {
	l := join(t)

	// Server 1 accepts TCP and completes TLS, then hangs without answering HTTP.
	hangLn, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{*l.cert},
		NextProtos:   []string{"http/1.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer hangLn.Close()
	hangDone := make(chan struct{})
	stopHang := make(chan struct{})
	go func() {
		defer close(hangDone)
		conn, err := hangLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		// Read request so client waits on ReadResponse until its per-server timeout.
		_, _ = http.ReadRequest(bufio.NewReader(conn))
		<-stopHang
	}()

	// Server 2 upgrades cleanly.
	goodLn, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{*l.cert},
		NextProtos:   []string{"http/1.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer goodLn.Close()
	go func() {
		conn, err := goodLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+api.TunnelProtocol+"\r\n\r\nok")
	}()

	s1 := "https://" + hangLn.Addr().String()
	s2 := "https://" + goodLn.Addr().String()
	fake := &Link{
		tls: &tls.Config{InsecureSkipVerify: true},
		id:  &Identity{Servers: []string{s1, s2}},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
	defer cancel()
	start := time.Now()
	conn, err := fake.dialTunnel(ctx, "tun-1")
	if err != nil {
		t.Fatalf("dialTunnel failed: %v", err)
	}
	defer conn.Close()
	if took := time.Since(start); took >= 550*time.Millisecond {
		t.Fatalf("dialTunnel took %s, expected s1 to time out at ~300ms", took)
	}
	buf := make([]byte, 2)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ok" {
		t.Fatalf("payload=%q err=%v", buf, err)
	}
	if got := fake.servers()[0]; got != s2 {
		t.Fatalf("preferred=%q, want %q", got, s2)
	}
	close(stopHang)
	hangLn.Close()
	<-hangDone
}

func TestDialTunnelRawTCPHangInTLSHandshakeSplitsBudget(t *testing.T) {
	l := join(t)

	// Server 1 accepts raw TCP and never sends a TLS ServerHello.
	hangLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer hangLn.Close()
	go func() {
		conn, err := hangLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		time.Sleep(5 * time.Second)
	}()

	// Server 2 upgrades cleanly.
	goodLn, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{*l.cert},
		NextProtos:   []string{"http/1.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer goodLn.Close()
	go func() {
		conn, err := goodLn.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := http.ReadRequest(bufio.NewReader(conn)); err != nil {
			return
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+api.TunnelProtocol+"\r\n\r\nhi")
	}()

	fake := &Link{
		tls: &tls.Config{InsecureSkipVerify: true},
		id:  &Identity{Servers: []string{"https://" + hangLn.Addr().String(), "https://" + goodLn.Addr().String()}},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
	defer cancel()
	conn, err := fake.dialTunnel(ctx, "tun-2")
	if err != nil {
		t.Fatalf("dialTunnel failed: %v", err)
	}
	defer conn.Close()
	buf := make([]byte, 2)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "hi" {
		t.Fatalf("payload=%q err=%v", buf, err)
	}
}
