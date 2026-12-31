package server

import (
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/auth"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/github"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/store"
	"github.com/Aero123421/runherd/internal/store/storetest"
)

func TestAppsTradeErrorClassification(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		wantCode    string
		wantDecided bool
	}{
		{"404_bad_request", &github.Error{Status: 404, Message: "not found"}, api.CodeBadRequest, true},
		{"422_bad_request", &github.Error{Status: 422, Message: "invalid"}, api.CodeBadRequest, true},
		{"429_rate_limit", &github.Error{Status: 429, Message: "slow down", RetryAfter: time.Minute}, api.CodeUnavailable, false},
		{"403_rate_limit", &github.Error{Status: 403, Message: "rate limit", RetryAfter: time.Minute}, api.CodeUnavailable, false},
		{"500_internal", &github.Error{Status: 500, Message: "boom"}, api.CodeInternal, true},
		{"502_internal", &github.Error{Status: 502, Message: "bad gateway"}, api.CodeInternal, true},
		{"503_internal", &github.Error{Status: 503, Message: "unavailable"}, api.CodeInternal, true},
		{"dial_refused", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}, api.CodeUnavailable, false},
		{"dns_error", &net.DNSError{Err: "no such host", Name: "github.example"}, api.CodeUnavailable, false},
		{"read_error", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, api.CodeInternal, true},
		{"eof", io.EOF, api.CodeInternal, true},
		{"unexpected_eof", io.ErrUnexpectedEOF, api.CodeInternal, true},
		{"canceled", context.Canceled, api.CodeInternal, true},
		{"deadline", context.DeadlineExceeded, api.CodeInternal, true},
		{"missing_key", errors.New("its answer has no key"), api.CodeInternal, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := appsTradeError(tt.err)
			if !httpjson.IsCode(got, tt.wantCode) {
				t.Fatalf("appsTradeError(%v) = %v, want code %s", tt.err, got, tt.wantCode)
			}
			if httpjson.Decided(got) != tt.wantDecided {
				t.Fatalf("Decided(%v) = %v, want %v", got, httpjson.Decided(got), tt.wantDecided)
			}
		})
	}
}

func TestAppsConnectTradeUncertainFailures(t *testing.T) {
	s, g := appsStart(t)
	admin := s.person(api.RoleAdmin)

	t.Run("502_from_github_is_terminal", func(t *testing.T) {
		g.Fail(func(r *http.Request) int {
			if strings.Contains(r.URL.Path, "/app-manifests/") {
				return http.StatusBadGateway
			}
			return 0
		})
		defer g.Fail(nil)

		_, err := admin.Do(t.Context(), http.MethodPost, "/api/v1/apps", api.ConnectGitHubRequest{
			Name: "bad-502", URL: g.URL, Code: api.Secret(g.Code()),
		}, nil)
		if !httpjson.IsCode(err, api.CodeInternal) || !httpjson.Decided(err) {
			t.Fatalf("502 trade = %v (decided=%v), want terminal internal", err, httpjson.Decided(err))
		}
	})

	t.Run("canceled_while_waiting_on_lock_skips_trade", func(t *testing.T) {
		var traded atomic.Int32
		fake := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			traded.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer fake.Close()

		s2 := startServer(t, func(c *config.Server) {
			c.CAFile = writeTempCert(t, fake)
		})
		ctx, cancel := context.WithCancelCause(t.Context())
		req := httptest.NewRequest(http.MethodPost, "/api/v1/apps", strings.NewReader(`{"name":"waiting","url":"`+fake.URL+`","code":"once"}`)).WithContext(ctx)

		s2.apps.mu.Lock()
		done := make(chan error, 1)
		go func() {
			_, err := s2.appsConnect(req, auth.Identity{Name: "token:admin", Role: api.RoleAdmin})
			done <- err
		}()
		// Give the goroutine time to block on s2.apps.mu.
		time.Sleep(30 * time.Millisecond)
		cancel(api.ErrNotLeader)
		s2.apps.mu.Unlock()

		err := <-done
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
		if traded.Load() != 0 {
			t.Fatalf("Trade called %d times after cancel while waiting on lock", traded.Load())
		}
	})

	t.Run("trade_canceled_in_flight_is_terminal", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		fake := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
			}
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer fake.Close()
		defer close(release)

		s2 := startServer(t, func(c *config.Server) {
			c.CAFile = writeTempCert(t, fake)
		})
		ctx, cancel := context.WithCancelCause(t.Context())
		req := httptest.NewRequest(http.MethodPost, "/api/v1/apps", strings.NewReader(`{"name":"inflight","url":"`+fake.URL+`","code":"once"}`)).WithContext(ctx)

		done := make(chan error, 1)
		go func() {
			_, err := s2.appsConnect(req, auth.Identity{Name: "token:admin", Role: api.RoleAdmin})
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("trade never reached fake server")
		}
		cancel(api.ErrNotLeader)

		err := <-done
		if !httpjson.IsCode(err, api.CodeInternal) || !httpjson.Decided(err) {
			t.Fatalf("in-flight canceled trade = %v (decided=%v), want terminal internal", err, httpjson.Decided(err))
		}
	})
}

func TestAppsConnectDeposedWhileWaitingOnLock(t *testing.T) {
	dsn := storetest.PostgresURL(t)
	keyFile := filepath.Join(t.TempDir(), "master.key")
	s, _ := startPGServer(t, dsn, keyFile, nil, nil, true)
	conn := pgConnect(t, dsn)

	var traded atomic.Int32
	fake := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		traded.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer fake.Close()

	s.http = fake.Client()

	body, writer := io.Pipe()
	defer body.Close()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/apps", body)
	done := make(chan error, 1)
	func() {
		s.apps.mu.Lock()
		defer s.apps.mu.Unlock()
		go func() {
			_, err := s.appsConnect(req, auth.Identity{Name: "token:admin", Role: api.RoleAdmin})
			done <- err
		}()
		// Wait for the handler to read the request, then simulate takeover
		// while the application lock still prevents the exchange.
		if _, err := io.WriteString(writer, `{"name":"deposed","url":"`+fake.URL+`","code":"once"}`); err != nil {
			t.Fatal(err)
		}
		writer.Close()
		replaceLeadToken(t, conn, "new-leader")
	}()

	got := <-done
	if !errors.Is(got, store.ErrNotLeader) {
		t.Fatalf("appsConnect after takeover = %v, want ErrNotLeader", got)
	}
	if traded.Load() != 0 {
		t.Fatalf("deposed leader traded one-time code %d times", traded.Load())
	}
}

func writeTempCert(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	if srv.TLS == nil || len(srv.TLS.Certificates) == 0 || len(srv.TLS.Certificates[0].Certificate) == 0 {
		t.Fatal("missing TLS certificate")
	}
	b := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.TLS.Certificates[0].Certificate[0]})
	p := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}
