package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/client"
	"github.com/Aero123421/runherd/internal/client/clienttest"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/pki"
)

func TestStatusRemoteStandbyAndMixedFailures(t *testing.T) {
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

	runStatus := func(open func() (*client.Client, error), asJSON bool) (int, string, string) {
		var out, errOut bytes.Buffer
		c := &cli{out: printable{&out}, errOut: printable{&errOut}, json: asJSON, open: open}
		root := c.root()
		args := []string{"status"}
		if asJSON {
			args = append(args, "--json")
		}
		root.SetArgs(args)
		root.SetOut(&out)
		root.SetErr(&errOut)
		err := root.ExecuteContext(t.Context())
		if err == nil {
			err = c.writeErr
		}
		if err != nil {
			errOut.WriteString("runherd: " + err.Error() + "\n")
			return 1, out.String(), errOut.String()
		}
		return 0, out.String(), errOut.String()
	}

	// Mixed failures must exit non-zero in both human and JSON modes and keep every error.
	for _, tc := range []struct {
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
			name: "not_leader_then_refused",
			makeURLs: func(t *testing.T) []string {
				return []string{newStandby(t).URL, closedAddr(t)}
			},
			wantParts: []string{"standby", "connect"},
		},
		{
			name: "refused_then_not_leader",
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			urls := tc.makeURLs(t)
			open := func() (*client.Client, error) {
				// Use http:// test servers directly via plain Access (no TLS pinning needed on http://).
				return client.New(pki.Access{Servers: urls, Fingerprint: "x", Token: "t"}), nil
			}
			for _, asJSON := range []bool{false, true} {
				code, out, errOut := runStatus(open, asJSON)
				if code != 1 {
					t.Errorf("json=%v code=%d out=%q err=%q, want exit 1", asJSON, code, out, errOut)
				}
				if strings.Contains(out, standsBy) || strings.Contains(errOut, client.ErrStandby.Error()) {
					t.Errorf("json=%v falsely reported local standby: out=%q err=%q", asJSON, out, errOut)
				}
				for _, part := range tc.wantParts {
					if !strings.Contains(errOut, part) {
						t.Errorf("json=%v stderr=%q missing %q", asJSON, errOut, part)
					}
				}
			}
		})
	}

	t.Run("all_remote_not_leader_fails_explicitly", func(t *testing.T) {
		urls := []string{newStandby(t).URL, newStandby(t).URL}
		open := func() (*client.Client, error) {
			return client.New(pki.Access{Servers: urls, Fingerprint: "x", Token: "t"}), nil
		}
		for _, asJSON := range []bool{false, true} {
			code, out, errOut := runStatus(open, asJSON)
			c := &cli{out: &bytes.Buffer{}, json: asJSON, open: open}
			cmd := c.leaderCommand()
			cmd.SetContext(t.Context())
			if err := cmd.RunE(cmd, nil); err == nil || !strings.Contains(err.Error(), "no configured server leads") {
				t.Errorf("leader json=%v err=%v", asJSON, err)
			}
			if code != 1 || out != "" || !strings.Contains(errOut, "no configured server leads") {
				t.Errorf("json=%v code=%d out=%q err=%q", asJSON, code, out, errOut)
			}
		}
	})

	t.Run("remote_standby_then_overview_succeeds", func(t *testing.T) {
		s1 := newStandby(t)
		s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(api.Overview{Running: 2, Queued: 1})
		}))
		defer s2.Close()
		open := func() (*client.Client, error) {
			return client.New(pki.Access{Servers: []string{s1.URL, s2.URL}, Fingerprint: "x", Token: "t"}), nil
		}
		if code, out, errOut := runStatus(open, false); code != 0 || !strings.Contains(out, "2 jobs running, 1 waiting") {
			t.Errorf("human: code=%d out=%q err=%q", code, out, errOut)
		}
		var got api.Overview
		if code, out, errOut := runStatus(open, true); code != 0 || json.Unmarshal([]byte(out), &got) != nil || got.Running != 2 || got.Queued != 1 {
			t.Errorf("json: code=%d out=%q err=%q", code, out, errOut)
		}
	})

	t.Run("remote_standby_then_forbidden_fails_with_refusal", func(t *testing.T) {
		s1 := newStandby(t)
		s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(api.Error{Code: api.CodeForbidden, Message: "access denied"})
		}))
		defer s2.Close()
		open := func() (*client.Client, error) {
			return client.New(pki.Access{Servers: []string{s1.URL, s2.URL}, Fingerprint: "x", Token: "t"}), nil
		}
		for _, asJSON := range []bool{false, true} {
			code, out, errOut := runStatus(open, asJSON)
			if code != 1 || out != "" || !strings.Contains(errOut, "access denied") {
				t.Errorf("json=%v code=%d out=%q err=%q", asJSON, code, out, errOut)
			}
		}
	})

	t.Run("local_socket_standby_keeps_human_success_and_json_errstandby", func(t *testing.T) {
		socket := filepath.Join(clienttest.SocketDir(t), client.SocketName)
		l, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: httpjson.Handle(slog.New(slog.DiscardHandler), func(*http.Request) (any, error) {
			return nil, httpjson.Errorf(api.CodeNotLeader, "")
		})}
		go srv.Serve(l)
		defer srv.Close()

		open := func() (*client.Client, error) { return client.Local(socket), nil }
		code, out, errOut := runStatus(open, false)
		if code != 0 || !strings.Contains(out, standsBy) || errOut != "" {
			t.Errorf("human: code=%d out=%q err=%q", code, out, errOut)
		}
		c := &cli{out: &bytes.Buffer{}, json: true, open: open}
		cmd := c.statusCommand()
		cmd.SetContext(t.Context())
		if err := cmd.RunE(cmd, nil); !errors.Is(err, client.ErrStandby) {
			t.Errorf("json err=%v, want client.ErrStandby", err)
		}
	})
}
