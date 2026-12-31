package client

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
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
