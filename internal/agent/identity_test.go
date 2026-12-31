package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/pki"
	"github.com/Aero123421/runherd/internal/server"
)

// join starts a server and adds a machine to it.
func join(t *testing.T) *Link {
	t.Helper()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := free.Addr().String()
	free.Close()
	cfg := config.Server{DataDir: filepath.Join(t.TempDir(), "server"), Listen: addr, UI: config.UI{Listen: "off"}}
	if err := cfg.Finish(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s, err := server.New(ctx, cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	<-s.Addr
	token, err := s.JoinToken(t.Context(), "test", api.CreateJoinRequest{})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := Join(t.Context(), dir, token.Join.Reveal(), "one", api.Facts{}); err != nil {
		t.Fatal(err)
	}
	l, err := OpenLink(dir)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func (l *Link) sync(ctx context.Context, seq uint64, resp *api.SyncResponse, wait int) error {
	_, err := l.Do(ctx, http.MethodPost, "/agent/v1/sync", api.SyncRequest{Session: "s", Seq: seq, Revision: resp.Revision, WaitSeconds: wait}, resp)
	return err
}

// TestReplacedWhileWorking gets a new certificate while a request is open, which
// is the usual case: that request, the next ones and other connections must all
// go through, or the agent would think that it was removed.
func TestReplacedWhileWorking(t *testing.T) {
	l := join(t)
	var resp api.SyncResponse
	if err := l.sync(t.Context(), 1, &resp, 0); err != nil {
		t.Fatal(err)
	}
	open := make(chan error, 1)
	held := resp
	go func() { open <- l.sync(t.Context(), 2, &held, 2) }()
	time.Sleep(200 * time.Millisecond)

	old, _ := l.certificate()
	if err := l.renew(t.Context()); err != nil {
		t.Fatal(err)
	}
	if now, _ := l.certificate(); now != old {
		t.Error("a new certificate was replaced at once")
	}
	if err := l.replace(t.Context()); err != nil {
		t.Fatal(err)
	}
	if now, _ := l.certificate(); now.Leaf.SerialNumber.Cmp(old.Leaf.SerialNumber) == 0 {
		t.Fatal("it is the same certificate")
	}
	// Another program on this machine, or a tunnel, uses the new one.
	other, err := OpenLink(l.dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Do(t.Context(), http.MethodGet, "/agent/v1/whoami", nil, &api.WhoAmI{}); err != nil {
		t.Errorf("the new certificate is refused: %v", err)
	}
	if err := l.sync(t.Context(), 3, &resp, 0); err != nil {
		t.Errorf("the next request: %v", err)
	}
	if err := <-open; err != nil && !httpjson.IsCode(err, api.CodeConflict) {
		t.Errorf("the request that was open: %v", err)
	}
	if err := l.sync(t.Context(), 4, &resp, 0); err != nil {
		t.Errorf("the request after that: %v", err)
	}
}

func TestSyncGenerationSurvivesRenewalAndRestart(t *testing.T) {
	link := join(t)
	first, err := link.BeginSync()
	if err != nil {
		t.Fatal(err)
	}
	var probe, live, next api.SyncRequest
	first.Stamp(&probe)
	first.Stamp(&live)
	if probe.Generation != 1 || probe.Seq != 1 || live.Generation != probe.Generation || live.Session != probe.Session || live.Seq != 2 {
		t.Fatalf("probe and live report out of order: %+v, %+v", probe, live)
	}
	if err := link.replace(t.Context()); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenLink(link.dir)
	if err != nil {
		t.Fatal(err)
	}
	second, err := reopened.BeginSync()
	if err != nil {
		t.Fatal(err)
	}
	second.Stamp(&next)
	if next.Generation != 2 || next.Session == live.Session || next.Seq != 1 {
		t.Fatalf("after restart: %+v", next)
	}
}

func TestSyncPollRejectsIncompleteResponses(t *testing.T) {
	cases := []struct {
		name  string
		code  int
		body  string
		valid bool
	}{
		{"204", http.StatusNoContent, "", false},
		{"empty_object", http.StatusOK, `{}`, false},
		{"null", http.StatusOK, `null`, false},
		{"missing_instances", http.StatusOK, `{"revision":"r1"}`, false},
		{"null_instances", http.StatusOK, `{"revision":"r1","instances":null}`, false},
		{"missing_revision", http.StatusOK, `{"instances":[]}`, false},
		{"blank_revision", http.StatusOK, `{"revision":"  ","instances":[]}`, false},
		{"explicit_empty", http.StatusOK, `{"revision":"r1","instances":[]}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer s.Close()
			a := &Agent{
				Options: Options{
					Link: &Link{id: &Identity{Servers: []string{s.URL}}, http: s.Client()},
					Log:  slog.New(slog.DiscardHandler),
				},
				instances: map[string]*instance{},
				wake:      make(chan struct{}, 1),
			}
			resp, err := a.poll(t.Context(), api.SyncRequest{Session: "live", Seq: 1})
			if tc.valid {
				if err != nil || resp == nil || resp.Revision != "r1" || resp.Instances == nil || len(resp.Instances) != 0 {
					t.Fatalf("valid sync rejected: resp=%+v err=%v", resp, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error for incomplete sync %s, got resp=%+v", tc.name, resp)
			}
		})
	}
}

func TestJoinAndRenewValidateBeforeSaving(t *testing.T) {
	t.Run("enroll", func(t *testing.T) {
		cases := []struct {
			name string
			code int
			body string
		}{
			{"204", http.StatusNoContent, ""},
			{"empty_object", http.StatusOK, `{}`},
			{"null", http.StatusOK, `null`},
			{"missing_agent_id", http.StatusOK, `{"certificate":"c","ca":"ca"}`},
			{"missing_certificate", http.StatusOK, `{"agent_id":"a1","ca":"ca"}`},
			{"missing_ca", http.StatusOK, `{"agent_id":"a1","certificate":"c"}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var s2Hits atomic.Int32
				s1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.code)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer s1.Close()
				s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					s2Hits.Add(1)
					w.WriteHeader(http.StatusOK)
				}))
				defer s2.Close()
				dir := t.TempDir()
				j := pki.Join{ID: "j1", Secret: "sec", Fingerprint: "fp", Servers: []string{s1.URL, s2.URL}}
				if err := joinWithClient(t.Context(), dir, j, "host", api.Facts{}, s1.Client()); err == nil {
					t.Fatal("expected error for incomplete enroll response")
				}
				if _, err := os.Stat(filepath.Join(dir, identityFile)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("identity.json must not be written on invalid enroll: %v", err)
				}
				if s2Hits.Load() != 0 {
					t.Fatal("enroll must not retry another server after 2xx incomplete response")
				}
			})
		}
	})

	t.Run("renew", func(t *testing.T) {
		l := join(t)
		before, err := os.ReadFile(filepath.Join(l.dir, identityFile))
		if err != nil {
			t.Fatal(err)
		}
		origCert, _ := l.certificate()
		cases := []struct {
			name string
			code int
			body string
		}{
			{"204", http.StatusNoContent, ""},
			{"empty_object", http.StatusOK, `{}`},
			{"null", http.StatusOK, `null`},
			{"missing_certificate", http.StatusOK, `{"ca":"` + "ca" + `"}`},
			{"missing_ca", http.StatusOK, `{"certificate":"cert"}`},
			{"invalid_cert_pem", http.StatusOK, `{"certificate":"not-a-pem","ca":"not-a-ca"}`},
			{"invalid_ca_pem", http.StatusOK, `{"certificate":"","ca":"not-a-ca"}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.code)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer s.Close()
				l.mu.Lock()
				oldServers, oldHTTP := l.id.Servers, l.http
				l.id.Servers = []string{s.URL}
				l.http = s.Client()
				l.mu.Unlock()
				defer func() {
					l.mu.Lock()
					l.id.Servers, l.http = oldServers, oldHTTP
					l.mu.Unlock()
				}()
				if err := l.replace(t.Context()); err == nil {
					t.Fatal("expected error for invalid renew response")
				}
				after, err := os.ReadFile(filepath.Join(l.dir, identityFile))
				if err != nil || string(after) != string(before) {
					t.Fatalf("identity.json changed on failed renew: err=%v", err)
				}
				if nowCert, _ := l.certificate(); nowCert != origCert {
					t.Fatal("active certificate changed on failed renew")
				}
			})
		}

		// Mismatched certificate/key pair with valid CA PEM must also be rejected before saving.
		t.Run("mismatched_cert_and_bad_ca", func(t *testing.T) {
			l.mu.Lock()
			certPEM, caPEM := l.id.Certificate, l.id.CA
			l.mu.Unlock()
			for _, tc := range []struct {
				name string
				cert string
				ca   string
			}{
				{"mismatched_key", certPEM, caPEM},
				{"bad_ca", certPEM, "not-a-ca"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						_ = writeJSONForTest(w, api.RenewResponse{Certificate: tc.cert, CA: tc.ca})
					}))
					defer s.Close()
					l.mu.Lock()
					oldServers, oldHTTP := l.id.Servers, l.http
					l.id.Servers = []string{s.URL}
					l.http = s.Client()
					l.mu.Unlock()
					defer func() {
						l.mu.Lock()
						l.id.Servers, l.http = oldServers, oldHTTP
						l.mu.Unlock()
					}()
					if err := l.replace(t.Context()); err == nil {
						t.Fatal("expected error")
					}
					after, err := os.ReadFile(filepath.Join(l.dir, identityFile))
					if err != nil || string(after) != string(before) {
						t.Fatalf("identity.json changed on failed renew: err=%v", err)
					}
				})
			}
		})
	})
}

func writeJSONForTest(w http.ResponseWriter, v any) error {
	return json.NewEncoder(w).Encode(v)
}

func TestLinkRedirectsDisabled(t *testing.T) {
	l := join(t)
	if err := l.client().CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("Link.client().CheckRedirect = %v, want http.ErrUseLastResponse", err)
	}
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	for _, code := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/agent/v1/enroll", code)
		}))
		j := pki.Join{ID: "j1", Secret: "sec", Fingerprint: "fp", Servers: []string{redir.URL, target.URL}}
		if err := joinWithClient(t.Context(), t.TempDir(), j, "host", api.Facts{}, redir.Client()); err == nil {
			t.Fatalf("expected error on %d redirect", code)
		}
		redir.Close()
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target hit %d times, want 0", targetHits.Load())
	}
}

func TestSyncPollTriesNextServerOnIncompleteReply(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"revision":"bad"}`))
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"revision":"current","instances":[]}`))
	}))
	defer good.Close()
	link := &Link{id: &Identity{Servers: []string{bad.URL, good.URL}}, http: good.Client()}
	a := &Agent{Options: Options{Link: link}, wake: make(chan struct{}, 1)}
	resp, err := a.poll(t.Context(), api.SyncRequest{Session: "live", Seq: 1})
	if err != nil || resp == nil || resp.Revision != "current" || link.servers()[0] != good.URL {
		t.Fatalf("incomplete reply stalled failover: resp=%+v err=%v", resp, err)
	}
}
