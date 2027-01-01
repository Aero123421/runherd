package client

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/pki"
)

func TestStandbyErrorClassification(t *testing.T) {
	newStandby := func(t *testing.T) *httptest.Server {
		t.Helper()
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(api.Error{Code: api.CodeNotLeader, Message: "standby"})
		}))
		t.Cleanup(s.Close)
		return s
	}
	newUnavailable := func(t *testing.T) *httptest.Server {
		t.Helper()
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(api.Error{Code: api.CodeUnavailable, Message: "temporarily unavailable"})
		}))
		t.Cleanup(s.Close)
		return s
	}
	newTruncated := func(t *testing.T) *httptest.Server {
		t.Helper()
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"running":`)
		}))
		t.Cleanup(s.Close)
		return s
	}
	closedAddr := func(t *testing.T) string {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := "http://" + l.Addr().String()
		_ = l.Close()
		return addr
	}

	mixedCases := []struct {
		name      string
		makeURLs  func(*testing.T) []string
		wantParts []string
	}{
		{
			name: "not_leader_then_unavailable",
			makeURLs: func(t *testing.T) []string {
				return []string{newStandby(t).URL, newUnavailable(t).URL}
			},
			wantParts: []string{"standby", "temporarily unavailable"},
		},
		{
			name: "unavailable_then_not_leader",
			makeURLs: func(t *testing.T) []string {
				return []string{newUnavailable(t).URL, newStandby(t).URL}
			},
			wantParts: []string{"temporarily unavailable", "standby"},
		},
		{
			name: "not_leader_then_connection_refused",
			makeURLs: func(t *testing.T) []string {
				return []string{newStandby(t).URL, closedAddr(t)}
			},
			wantParts: []string{"standby", "connect"},
		},
		{
			name: "connection_refused_then_not_leader",
			makeURLs: func(t *testing.T) []string {
				return []string{closedAddr(t), newStandby(t).URL}
			},
			wantParts: []string{"connect", "standby"},
		},
		{
			name: "not_leader_then_truncated_200",
			makeURLs: func(t *testing.T) []string {
				return []string{newStandby(t).URL, newTruncated(t).URL}
			},
			wantParts: []string{"standby", "unexpected EOF"},
		},
		{
			name: "truncated_200_then_not_leader",
			makeURLs: func(t *testing.T) []string {
				return []string{newTruncated(t).URL, newStandby(t).URL}
			},
			wantParts: []string{"unexpected EOF", "standby"},
		},
	}

	for _, tc := range mixedCases {
		t.Run(tc.name, func(t *testing.T) {
			urls := tc.makeURLs(t)
			c := New(pki.Access{Servers: urls, Fingerprint: "x", Token: "t"})
			c.http = &http.Client{}
			if c.IsLocal() {
				t.Fatal("New client must not be local")
			}
			var got api.Overview
			err := c.Do(t.Context(), http.MethodGet, "overview", nil, &got)
			if err == nil {
				t.Fatal("expected error")
			}
			if errors.Is(err, ErrStandby) {
				t.Fatalf("mixed errors masked as ErrStandby: %v", err)
			}
			msg := err.Error()
			for _, u := range urls {
				if !strings.Contains(msg, u) {
					t.Errorf("error %q missing server URL %q", msg, u)
				}
			}
			for _, part := range tc.wantParts {
				if !strings.Contains(msg, part) {
					t.Errorf("error %q missing %q", msg, part)
				}
			}
		})
	}

	t.Run("all_not_leader_returns_standby", func(t *testing.T) {
		c := New(pki.Access{Servers: []string{newStandby(t).URL, newStandby(t).URL}, Fingerprint: "x", Token: "t"})
		c.http = &http.Client{}
		var got api.Overview
		if err := c.Do(t.Context(), http.MethodGet, "overview", nil, &got); !errors.Is(err, ErrStandby) {
			t.Fatalf("err = %v, want ErrStandby", err)
		}
	})

	t.Run("empty_servers_does_not_return_standby", func(t *testing.T) {
		c := New(pki.Access{Fingerprint: "x", Token: "t"})
		err := c.Do(t.Context(), http.MethodGet, "overview", nil, nil)
		if err == nil || errors.Is(err, ErrStandby) {
			t.Fatalf("err = %v, want non-ErrStandby error", err)
		}
	})

	t.Run("standby_then_overview_succeeds_and_prefers_leader", func(t *testing.T) {
		s1 := newStandby(t)
		var leaderHits atomic.Int32
		s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			leaderHits.Add(1)
			_ = json.NewEncoder(w).Encode(api.Overview{Running: 3, Queued: 2})
		}))
		defer s2.Close()

		c := New(pki.Access{Servers: []string{s1.URL, s2.URL}, Fingerprint: "x", Token: "t"})
		c.http = &http.Client{}
		got, err := Get[api.Overview](t.Context(), c, "overview")
		if err != nil || got.Running != 3 || got.Queued != 2 {
			t.Fatalf("got %+v, err=%v", got, err)
		}
		if c.serverList()[0] != s2.URL || leaderHits.Load() != 1 {
			t.Fatalf("preferred=%s hits=%d", c.serverList()[0], leaderHits.Load())
		}
	})

	t.Run("standby_then_forbidden_preserves_refusal", func(t *testing.T) {
		s1 := newStandby(t)
		s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(api.Error{Code: api.CodeForbidden, Message: "denied"})
		}))
		defer s2.Close()

		c := New(pki.Access{Servers: []string{s1.URL, s2.URL}, Fingerprint: "x", Token: "t"})
		c.http = &http.Client{}
		err := c.Do(t.Context(), http.MethodGet, "overview", nil, &api.Overview{})
		if err == nil || errors.Is(err, ErrStandby) || !httpjson.IsCode(err, api.CodeForbidden) || err.Error() != "denied" {
			t.Fatalf("err = %v, want forbidden", err)
		}
	})

	t.Run("post_not_leader_then_unavailable_stops_without_standby", func(t *testing.T) {
		s1 := newStandby(t)
		s2 := newUnavailable(t)
		var thirdHits atomic.Int32
		s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			thirdHits.Add(1)
			_ = json.NewEncoder(w).Encode(api.Overview{Running: 1})
		}))
		defer s3.Close()

		c := New(pki.Access{Servers: []string{s1.URL, s2.URL, s3.URL}, Fingerprint: "x", Token: "t"})
		c.http = &http.Client{}
		err := c.Do(t.Context(), http.MethodPost, "pause", nil, nil)
		if err == nil || errors.Is(err, ErrStandby) || !httpjson.IsCode(err, api.CodeUnavailable) || thirdHits.Load() != 0 {
			t.Fatalf("err=%v thirdHits=%d, want unavailable without trying third", err, thirdHits.Load())
		}
	})

	t.Run("local_is_local", func(t *testing.T) {
		if !Local("/tmp/nonexistent.sock").IsLocal() {
			t.Fatal("Local client must report IsLocal() == true")
		}
	})
}
