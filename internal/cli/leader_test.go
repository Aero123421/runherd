package cli

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/client"
	"github.com/Aero123421/runherd/internal/client/clienttest"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/github"
	"github.com/Aero123421/runherd/internal/httpjson"
)

func startMockSocket(t *testing.T, handler http.Handler) string {
	t.Helper()
	socket := filepath.Join(clienttest.SocketDir(t), client.SocketName)
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return socket
}

func TestLeaderCommandAndStatusHint(t *testing.T) {
	since := time.Date(2027, 1, 1, 2, 3, 4, 0, time.UTC)

	t.Run("leader_and_standby_reporting", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			st       api.LeaderStatus
			wantText []string
			hideText []string
		}{
			{
				name: "leader",
				st: api.LeaderStatus{
					Role: "leader",
					Leader: &api.LeaderInfo{
						Hostname: "rh1",
						APIURL:   "https://rh1.example.com:7443",
						UIURL:    "https://runherd.example.com",
						Mode:     "normal",
						Since:    since,
					},
				},
				wantText: []string{"This server leads.", "rh1", "https://rh1.example.com:7443", "https://runherd.example.com"},
			},
			{
				name: "standby_fresh",
				st: api.LeaderStatus{
					Role: "standby",
					Leader: &api.LeaderInfo{
						Hostname: "rh1",
						APIURL:   "https://rh1.example.com:7443",
						UIURL:    "https://rh1.example.com",
						Mode:     "normal",
						Since:    since,
					},
				},
				wantText: []string{"stands by", "Leader: rh1", "https://rh1.example.com:7443", "runherd login"},
			},
			{
				name: "standby_stale",
				st: api.LeaderStatus{
					Role: "standby",
					Leader: &api.LeaderInfo{
						Hostname: "rh1",
						Mode:     "normal",
						Since:    since,
						Stale:    true,
					},
					ProbeFallback: "The recorded leader hint does not match the current database fencing token",
				},
				wantText: []string{"Last recorded leader (stale): rh1", "does not match the current database fencing token"},
			},
			{
				name: "standby_recovery_hides_ui",
				st: api.LeaderStatus{
					Role: "standby",
					Leader: &api.LeaderInfo{
						Hostname: "rh-rec",
						UIURL:    "https://should-not-print.example.com",
						Mode:     "recovery",
						Since:    since,
					},
					ProbeFallback: "recovery mode after a database restore",
				},
				wantText: []string{"rh-rec recovery mode", "recovery mode after a database restore"},
				hideText: []string{"should-not-print.example.com"},
			},
			{
				name: "standby_missing_hint",
				st: api.LeaderStatus{
					Role:          "standby",
					ProbeFallback: "No leader hint is recorded in the database",
				},
				wantText: []string{"stands by", "No leader hint is recorded in the database"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				socket := startMockSocket(t, httpjson.Handle(slog.New(slog.DiscardHandler), func(r *http.Request) (any, error) {
					if r.URL.Path == "/api/v1/leader" {
						return tc.st, nil
					}
					return nil, httpjson.Errorf(api.CodeNotLeader, "standby")
				}))
				var out strings.Builder
				c := &cli{out: &out, open: func() (*client.Client, error) { return client.Local(socket), nil }}
				cmd := c.leaderCommand()
				cmd.SetContext(t.Context())
				if err := cmd.RunE(cmd, nil); err != nil {
					t.Fatalf("leader command failed: %v", err)
				}
				for _, want := range tc.wantText {
					if !strings.Contains(out.String(), want) {
						t.Errorf("output missing %q:\n%s", want, out.String())
					}
				}
				for _, hide := range tc.hideText {
					if strings.Contains(out.String(), hide) {
						t.Errorf("output unexpectedly contained %q:\n%s", hide, out.String())
					}
				}

				// --json returns structured LeaderStatus.
				out.Reset()
				c.json = true
				if err := cmd.RunE(cmd, nil); err != nil {
					t.Fatalf("leader --json failed: %v", err)
				}
				var got api.LeaderStatus
				if err := json.Unmarshal([]byte(out.String()), &got); err != nil {
					t.Fatalf("invalid JSON: %v\n%s", err, out.String())
				}
				if got.Role != tc.st.Role {
					t.Fatalf("role = %q, want %q", got.Role, tc.st.Role)
				}
			})
		}
	})

	t.Run("status_shows_hint_in_human_and_preserves_json_standby_error", func(t *testing.T) {
		socket := startMockSocket(t, httpjson.Handle(slog.New(slog.DiscardHandler), func(r *http.Request) (any, error) {
			if r.URL.Path == "/api/v1/leader" {
				return api.LeaderStatus{
					Role:   "standby",
					Leader: &api.LeaderInfo{Hostname: "rh1", APIURL: "https://rh1.example.com:7443", Mode: "normal", Since: since},
				}, nil
			}
			return nil, httpjson.Errorf(api.CodeNotLeader, "standby")
		}))
		var out strings.Builder
		c := &cli{out: &out, open: func() (*client.Client, error) { return client.Local(socket), nil }}
		cmd := c.statusCommand()
		cmd.SetContext(t.Context())
		if err := cmd.RunE(cmd, nil); err != nil {
			t.Fatalf("status failed: %v", err)
		}
		if !strings.Contains(out.String(), "stands by") || !strings.Contains(out.String(), "Leader: rh1") {
			t.Fatalf("unexpected human status output:\n%s", out.String())
		}
		c.json = true
		if err := cmd.RunE(cmd, nil); err != client.ErrStandby {
			t.Fatalf("status --json err = %v, want client.ErrStandby", err)
		}
	})

	t.Run("older_peers_fallback_cleanly", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			code string
			want string
		}{
			{"older_standby", api.CodeNotLeader, "older release"},
			{"older_leader", api.CodeNotFound, "does not expose leader status"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				socket := startMockSocket(t, httpjson.Handle(slog.New(slog.DiscardHandler), func(*http.Request) (any, error) {
					return nil, httpjson.Errorf(tc.code, "")
				}))
				var out strings.Builder
				c := &cli{out: &out, open: func() (*client.Client, error) { return client.Local(socket), nil }}
				cmd := c.leaderCommand()
				cmd.SetContext(t.Context())
				if err := cmd.RunE(cmd, nil); err != nil || !strings.Contains(out.String(), tc.want) {
					t.Fatalf("err=%v out=%q want %q", err, out.String(), tc.want)
				}
			})
		}
	})
}

func TestConfigCheckWarnsOnLoopbackWithPostgresHA(t *testing.T) {
	file := filepath.Join(t.TempDir(), "server.yaml")
	cfg := "database: 'postgres://runherd@db.example.com/runherd'\n" +
		"urls: ['https://127.0.0.1:7443']\n" +
		"sizes: {}\n"
	if err := os.WriteFile(file, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	if Run(t.Context(), []string{"config", "check", "server", "--file", file}, nil, &out, &errOut) != 0 {
		t.Fatalf("config check failed: %s", errOut.String())
	}
	if !strings.Contains(out.String(), "loopback") || !strings.Contains(out.String(), "7444") {
		t.Fatalf("expected loopback peer cache warning, got %q", out.String())
	}

	out.Reset()
	errOut.Reset()
	if Run(t.Context(), []string{"config", "check", "server", "--file", file, "--json"}, nil, &out, &errOut) != 0 {
		t.Fatalf("config check --json failed: %s", errOut.String())
	}
	var res struct {
		Valid    bool     `json:"valid"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(out.String()), &res); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}
	if !res.Valid || len(res.Warnings) != 1 {
		t.Fatalf("unexpected warnings: %+v", res)
	}

	// Non-loopback URLs produce no warning.
	cfgOK := "database: 'postgres://runherd@db.example.com/runherd'\n" +
		"urls: ['https://rh1.example.com:7443', 'https://rh2.example.com:7443']\n" +
		"sizes: {}\n"
	if err := os.WriteFile(file, []byte(cfgOK), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if Run(t.Context(), []string{"config", "check", "server", "--file", file, "--json"}, nil, &out, &errOut) != 0 {
		t.Fatalf("config check --json failed: %s", errOut.String())
	}
	res = struct {
		Valid    bool     `json:"valid"`
		Warnings []string `json:"warnings"`
	}{}
	if err := json.Unmarshal([]byte(out.String()), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("unexpected warnings for non-loopback HA config: %+v", res.Warnings)
	}
}

func TestSetupStandbyColocatedGuidance(t *testing.T) {
	socket := startMockSocket(t, httpjson.Handle(slog.New(slog.DiscardHandler), func(r *http.Request) (any, error) {
		if r.URL.Path == "/api/v1/leader" {
			return api.LeaderStatus{Role: "standby", Leader: &api.LeaderInfo{Hostname: "rh1", Mode: "normal"}}, nil
		}
		return nil, httpjson.Errorf(api.CodeNotLeader, "standby")
	}))
	var out, errOut strings.Builder
	c := &cli{out: &out, errOut: &errOut, open: func() (*client.Client, error) { t.Fatal("setup used remote access"); return nil, nil }}
	deps := setupDeps{
		localAdmin:  func() *client.Client { return client.Local(socket) },
		allowed:     func() error { return nil },
		loadAgent:   func() (config.Agent, error) { return config.Agent{}, nil },
		setupServer: func(context.Context) error { return client.ErrStandby },
	}
	if err := c.runSetup(t.Context(), share{}, github.ConnectOptions{}, false, true, deps); err != nil {
		t.Fatalf("standby setup failed: %v", err)
	}
	if !strings.Contains(out.String(), "Leader: rh1") || !strings.Contains(out.String(), "runherd join -") {
		t.Fatalf("expected leader hint and co-located agent guidance, got:\n%s", out.String())
	}
}
