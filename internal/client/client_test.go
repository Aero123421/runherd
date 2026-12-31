package client

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/pki"
)

func TestFailover(t *testing.T) {
	calls := 0
	leader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "Bearer t" {
			t.Errorf("wrong token: %v", r.Header)
		}
		if r.URL.Path == "/api/v1/bad" {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(api.Error{Code: api.CodeForbidden, Message: "no"})
			return
		}
		_ = json.NewEncoder(w).Encode(api.WhoAmI{Name: r.URL.Path})
	}))
	defer leader.Close()
	c := New(pki.Access{Servers: []string{"https://127.0.0.1:1", leader.URL}, Fingerprint: "x", Token: "t"})
	for range 2 {
		if who, err := Get[api.WhoAmI](t.Context(), c, "whoami"); err != nil || who.Name != "/api/v1/whoami" {
			t.Errorf("got %+v, %v", who, err)
		}
	}
	if c.servers[0] != leader.URL {
		t.Error("the server that works is not asked first")
	}
	if err := c.Do(t.Context(), http.MethodPost, "bad", nil, nil); err == nil || err.Error() != "no" {
		t.Errorf("error = %v", err)
	}
	if calls != 3 {
		t.Errorf("%d calls, want 3", calls)
	}
}

func TestOpen(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AppData", t.TempDir())
	want := pki.Access{Servers: []string{"https://a:1"}, Fingerprint: "f", Token: "t"}
	if err := Save(want); err != nil {
		t.Fatal(err)
	}
	if c, err := Open(); err != nil || c.Name != "https://a:1" {
		t.Errorf("after login: %+v, %v", c, err)
	}
	want.Servers = []string{"https://b:1"}
	t.Setenv(Env, want.String())
	if c, err := Open(); err != nil || c.Name != "https://b:1" {
		t.Errorf("the environment does not win: %+v, %v", c, err)
	}
	t.Setenv(Env, "nonsense")
	if _, err := Open(); err == nil || !strings.Contains(err.Error(), "access token") {
		t.Errorf("error = %v", err)
	}
	for range 2 {
		if err := Forget(); err != nil {
			t.Error(err)
		}
	}
}

func TestLocal(t *testing.T) {
	socket := filepath.Join(t.TempDir(), SocketName)
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(api.WhoAmI{Name: "local"})
	})}
	go srv.Serve(l)
	defer srv.Close()
	if who, err := Get[api.WhoAmI](t.Context(), Local(socket), "whoami"); err != nil || who.Name != "local" {
		t.Errorf("got %+v, %v", who, err)
	}
}

func TestNewClonesServersAndDoIsRaceFree(t *testing.T) {
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(api.WhoAmI{Name: "second"})
	}))
	defer second.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(api.Error{Code: api.CodeNotLeader, Message: "standby"})
	}))
	defer first.Close()

	input := []string{first.URL, second.URL}
	c := New(pki.Access{Servers: input, Fingerprint: "x", Token: "t"})
	// Mutating the caller's slice must not affect the client.
	input[0], input[1] = "http://127.0.0.1:1", "http://127.0.0.1:1"
	c.http = first.Client()

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 10 {
				who, err := Get[api.WhoAmI](t.Context(), c, "whoami")
				if err != nil || who.Name != "second" {
					t.Errorf("got %+v, %v", who, err)
				}
			}
		})
	}
	wg.Wait()
	if got := c.serverList()[0]; got != second.URL {
		t.Fatalf("preferred server = %q, want %q", got, second.URL)
	}
}

func TestDoPreservesAPIError(t *testing.T) {
	t.Run("decided", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(api.Error{Code: api.CodeForbidden, Message: "denied", RetryAfterSeconds: 7})
		}))
		defer srv.Close()
		c := &Client{http: srv.Client(), servers: []string{srv.URL}}
		err := c.Do(t.Context(), http.MethodPost, "x", nil, nil)
		if err == nil || err.Error() != "denied" {
			t.Fatalf("err = %v, want message %q", err, "denied")
		}
		if e, ok := errors.AsType[*api.Error](err); !ok || e.Code != api.CodeForbidden || e.RetryAfterSeconds != 7 {
			t.Fatalf("unwrapped *api.Error = %+v, ok=%v", e, ok)
		}
		if !httpjson.IsCode(err, api.CodeForbidden) {
			t.Fatalf("IsCode failed for %v", err)
		}
	})

	t.Run("non_retryable_unavailable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(api.Error{Code: api.CodeUnavailable, Message: "busy", RetryAfterSeconds: 12})
		}))
		defer srv.Close()
		c := &Client{http: srv.Client(), servers: []string{srv.URL}}
		err := c.Do(t.Context(), http.MethodPost, "x", nil, nil)
		if err == nil || err.Error() != "busy" {
			t.Fatalf("err = %v, want message %q", err, "busy")
		}
		if e, ok := errors.AsType[*api.Error](err); !ok || e.Code != api.CodeUnavailable || e.RetryAfterSeconds != 12 {
			t.Fatalf("unwrapped *api.Error = %+v, ok=%v", e, ok)
		}
	})

	t.Run("exhausted_get_unavailable", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(api.Error{Code: api.CodeUnavailable, Message: "down"})
		}))
		defer srv.Close()
		c := &Client{http: srv.Client(), servers: []string{srv.URL}}
		err := c.Do(t.Context(), http.MethodGet, "x", nil, nil)
		if err == nil || err.Error() != "down" {
			t.Fatalf("err = %v, want message %q", err, "down")
		}
		if e, ok := errors.AsType[*api.Error](err); !ok || e.Code != api.CodeUnavailable {
			t.Fatalf("unwrapped *api.Error = %+v, ok=%v", e, ok)
		}
	})
}

func TestAuthenticatedDoRefusesCrossOriginRedirect(t *testing.T) {
	var leaked atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
		_ = json.NewEncoder(w).Encode(api.WhoAmI{Name: "other"})
	}))
	defer target.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/api/v1/whoami", http.StatusFound)
	}))
	defer redir.Close()

	c := &Client{http: redir.Client(), servers: []string{redir.URL}, token: api.Secret("secret-token")}
	if _, err := Get[api.WhoAmI](t.Context(), c, "whoami"); err == nil {
		t.Fatal("expected cross-origin redirect to be refused")
	}
	if leaked.Load() {
		t.Fatal("Authorization header leaked across origins")
	}
}
