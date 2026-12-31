package server

import (
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Aero123421/runherd/internal/config"
)

func testOutboundClient(t *testing.T, servers ...*httptest.Server) *http.Client {
	t.Helper()
	var buf strings.Builder
	for _, s := range servers {
		if err := pem.Encode(&buf, &pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}); err != nil {
			t.Fatal(err)
		}
	}
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, []byte(buf.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := outbound(config.Server{CAFile: ca})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestOutboundRedirects(t *testing.T) {
	t.Run("cross_origin_get_strips_credentials_and_allows_archive_download", func(t *testing.T) {
		var sawAuth, sawProxyAuth, sawCookie atomic.Bool
		storage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawAuth.Store(r.Header.Get("Authorization") != "")
			sawProxyAuth.Store(r.Header.Get("Proxy-Authorization") != "")
			sawCookie.Store(r.Header.Get("Cookie") != "")
			_, _ = io.WriteString(w, "archive-bytes")
		}))
		defer storage.Close()
		githubAPI := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, storage.URL+"/archive.tar.gz?sig=ok", http.StatusFound)
		}))
		defer githubAPI.Close()

		c := testOutboundClient(t, githubAPI, storage)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, githubAPI.URL+"/repos/a/b/tarball", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer top-secret")
		req.Header.Set("Proxy-Authorization", "Basic secret")
		req.Header.Set("Cookie", "session=secret")
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("authorized archive redirect failed: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if string(body) != "archive-bytes" {
			t.Fatalf("body = %q, want %q", body, "archive-bytes")
		}
		if sawAuth.Load() || sawProxyAuth.Load() || sawCookie.Load() {
			t.Fatalf("credentials leaked across origins: auth=%v proxy=%v cookie=%v", sawAuth.Load(), sawProxyAuth.Load(), sawCookie.Load())
		}
	})

	t.Run("same_origin_get_keeps_authorization", func(t *testing.T) {
		var gotAuth string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/start" {
				http.Redirect(w, r, "/final", http.StatusFound)
				return
			}
			gotAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		c := testOutboundClient(t, srv)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/start", nil)
		req.Header.Set("Authorization", "Bearer keep-me")
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("same-origin redirect failed: %v", err)
		}
		resp.Body.Close()
		if gotAuth != "Bearer keep-me" {
			t.Fatalf("Authorization = %q, want %q", gotAuth, "Bearer keep-me")
		}
	})

	t.Run("bounce_cross_origin_and_back_strips_credentials", func(t *testing.T) {
		var gotFinalAuth atomic.Bool
		var originURL string
		other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, originURL+"/final", http.StatusFound)
		}))
		defer other.Close()
		origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/start" {
				http.Redirect(w, r, other.URL+"/hop", http.StatusFound)
				return
			}
			gotFinalAuth.Store(r.Header.Get("Authorization") != "")
			w.WriteHeader(http.StatusOK)
		}))
		defer origin.Close()
		originURL = origin.URL

		c := testOutboundClient(t, origin, other)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, origin.URL+"/start", nil)
		req.Header.Set("Authorization", "Bearer secret")
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		resp.Body.Close()
		if gotFinalAuth.Load() {
			t.Fatal("Authorization reattached after bouncing through another origin")
		}
	})

	t.Run("https_downgrade_refused", func(t *testing.T) {
		var hits atomic.Int32
		plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer plain.Close()
		secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, plain.URL+"/downgraded", http.StatusFound)
		}))
		defer secure.Close()

		c := testOutboundClient(t, secure)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, secure.URL+"/start", nil)
		req.Header.Set("Authorization", "Bearer secret")
		if _, err := c.Do(req); err == nil || hits.Load() != 0 {
			t.Fatalf("HTTPS downgrade allowed: hits=%d err=%v", hits.Load(), err)
		}
	})

	t.Run("cross_origin_post_refused", func(t *testing.T) {
		var hits atomic.Int32
		target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()
		origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/final", http.StatusTemporaryRedirect)
		}))
		defer origin.Close()

		c := testOutboundClient(t, origin, target)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, origin.URL+"/start", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer secret")
		if _, err := c.Do(req); err == nil || hits.Load() != 0 {
			t.Fatalf("cross-origin POST redirect allowed: hits=%d err=%v", hits.Load(), err)
		}
	})

	t.Run("userinfo_redirect_refused", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "https://user:pass@example.invalid/x")
			w.WriteHeader(http.StatusFound)
		}))
		defer srv.Close()

		c := testOutboundClient(t, srv)
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/start", nil)
		if _, err := c.Do(req); err == nil {
			t.Fatal("expected userinfo redirect to be refused")
		}
	})
}
