package cli

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/agent"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/client"
	"github.com/Aero123421/runherd/internal/client/clienttest"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/github"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/httpjson"
	"github.com/Aero123421/runherd/internal/service"
)

func writeTestIdentity(t *testing.T, dir, agentID string, servers []string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: agentID},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	b, err := json.Marshal(agent.Identity{
		AgentID:     agentID,
		Key:         keyPEM,
		Certificate: certPEM,
		CA:          certPEM,
		Servers:     servers,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "identity.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRemoveRoleOrderAndRetry(t *testing.T) {
	t.Run("stops then cleans then removes agent", func(t *testing.T) {
		var steps []string
		var out strings.Builder
		c := &cli{out: &out}
		dataDir := t.TempDir()
		vmDir := filepath.Join(t.TempDir(), "vms")
		ops := serviceOps{
			status: func(context.Context, service.Role) (service.State, error) {
				steps = append(steps, "status")
				return service.State{Installed: true, Running: true}, nil
			},
			stop: func(context.Context, service.Role) error {
				steps = append(steps, "stop")
				return nil
			},
			loadAgent: func(string) (config.Agent, error) {
				steps = append(steps, "load")
				return config.Agent{DataDir: dataDir, VMDir: vmDir}, nil
			},
			cleanAgent: func(_ context.Context, cfg config.Agent, forGood bool) (int, error) {
				steps = append(steps, fmt.Sprintf("clean:%s:%t", cfg.VMDir, forGood))
				return 2, nil
			},
			remove: func(context.Context, service.Role) error {
				steps = append(steps, "remove")
				return nil
			},
		}
		if err := c.removeRole(t.Context(), service.Agent, ops); err != nil {
			t.Fatal(err)
		}
		want := []string{"status", "stop", "load", "clean:" + vmDir + ":true", "remove"}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("steps = %v, want %v", steps, want)
		}
		if !strings.Contains(out.String(), "2 virtual machines ended.") {
			t.Fatalf("unexpected output: %q", out.String())
		}
	})

	t.Run("not installed returns ErrNotInstalled without stopping", func(t *testing.T) {
		var steps []string
		c := &cli{out: &strings.Builder{}}
		ops := serviceOps{
			status: func(context.Context, service.Role) (service.State, error) {
				steps = append(steps, "status")
				return service.State{Installed: false}, nil
			},
			stop:       func(context.Context, service.Role) error { steps = append(steps, "stop"); return nil },
			loadAgent:  func(string) (config.Agent, error) { steps = append(steps, "load"); return config.Agent{}, nil },
			cleanAgent: func(context.Context, config.Agent, bool) (int, error) { steps = append(steps, "clean"); return 0, nil },
			remove:     func(context.Context, service.Role) error { steps = append(steps, "remove"); return nil },
		}
		if err := c.removeRole(t.Context(), service.Agent, ops); !errors.Is(err, service.ErrNotInstalled) {
			t.Fatalf("err = %v, want ErrNotInstalled", err)
		}
		if !reflect.DeepEqual(steps, []string{"status"}) {
			t.Fatalf("steps = %v", steps)
		}
	})

	t.Run("stop failure skips clean and remove", func(t *testing.T) {
		stopErr := errors.New("stop failed")
		var steps []string
		c := &cli{out: &strings.Builder{}}
		ops := serviceOps{
			status:     func(context.Context, service.Role) (service.State, error) { return service.State{Installed: true}, nil },
			stop:       func(context.Context, service.Role) error { steps = append(steps, "stop"); return stopErr },
			loadAgent:  func(string) (config.Agent, error) { steps = append(steps, "load"); return config.Agent{}, nil },
			cleanAgent: func(context.Context, config.Agent, bool) (int, error) { steps = append(steps, "clean"); return 0, nil },
			remove:     func(context.Context, service.Role) error { steps = append(steps, "remove"); return nil },
		}
		if err := c.removeRole(t.Context(), service.Agent, ops); !errors.Is(err, stopErr) {
			t.Fatalf("err = %v, want %v", err, stopErr)
		}
		if !reflect.DeepEqual(steps, []string{"stop"}) {
			t.Fatalf("steps = %v", steps)
		}
	})

	t.Run("clean failure preserves registration for retry", func(t *testing.T) {
		cleanErr := errors.New("vm busy")
		failClean := true
		var removed bool
		var steps []string
		c := &cli{out: &strings.Builder{}}
		dataDir := t.TempDir()
		vmDir := filepath.Join(t.TempDir(), "vms")
		ops := serviceOps{
			status: func(context.Context, service.Role) (service.State, error) {
				return service.State{Installed: !removed}, nil
			},
			stop:      func(context.Context, service.Role) error { steps = append(steps, "stop"); return nil },
			loadAgent: func(string) (config.Agent, error) { return config.Agent{DataDir: dataDir, VMDir: vmDir}, nil },
			cleanAgent: func(context.Context, config.Agent, bool) (int, error) {
				steps = append(steps, "clean")
				if failClean {
					return 0, cleanErr
				}
				return 1, nil
			},
			remove: func(context.Context, service.Role) error {
				steps = append(steps, "remove")
				removed = true
				return nil
			},
		}
		if err := c.removeRole(t.Context(), service.Agent, ops); !errors.Is(err, cleanErr) {
			t.Fatalf("first attempt err = %v, want %v", err, cleanErr)
		}
		if removed {
			t.Fatal("service was removed despite clean failure")
		}
		failClean = false
		if err := c.removeRole(t.Context(), service.Agent, ops); err != nil {
			t.Fatalf("retry failed: %v", err)
		}
		if !removed || !reflect.DeepEqual(steps, []string{"stop", "clean", "stop", "clean", "remove"}) {
			t.Fatalf("removed=%v steps=%v", removed, steps)
		}
	})

	t.Run("loadAgent failure skips remove", func(t *testing.T) {
		loadErr := errors.New("bad yaml")
		var removed bool
		c := &cli{out: &strings.Builder{}}
		ops := serviceOps{
			status:    func(context.Context, service.Role) (service.State, error) { return service.State{Installed: true}, nil },
			stop:      func(context.Context, service.Role) error { return nil },
			loadAgent: func(string) (config.Agent, error) { return config.Agent{}, loadErr },
			remove:    func(context.Context, service.Role) error { removed = true; return nil },
		}
		if err := c.removeRole(t.Context(), service.Agent, ops); !errors.Is(err, loadErr) || removed {
			t.Fatalf("err=%v removed=%v", err, removed)
		}
	})

	t.Run("remove failure still reports ended VMs", func(t *testing.T) {
		remErr := errors.New("remove failed")
		var out strings.Builder
		c := &cli{out: &out}
		dataDir := t.TempDir()
		vmDir := filepath.Join(t.TempDir(), "vms")
		ops := serviceOps{
			status:     func(context.Context, service.Role) (service.State, error) { return service.State{Installed: true}, nil },
			stop:       func(context.Context, service.Role) error { return nil },
			loadAgent:  func(string) (config.Agent, error) { return config.Agent{DataDir: dataDir, VMDir: vmDir}, nil },
			cleanAgent: func(context.Context, config.Agent, bool) (int, error) { return 1, nil },
			remove:     func(context.Context, service.Role) error { return remErr },
		}
		if err := c.removeRole(t.Context(), service.Agent, ops); !errors.Is(err, remErr) {
			t.Fatalf("err=%v, want %v", err, remErr)
		}
		if !strings.Contains(out.String(), "1 virtual machine ended.") {
			t.Fatalf("output=%q", out.String())
		}
	})

	t.Run("stopRole skips clean on stop failure and calls clean forGood=false", func(t *testing.T) {
		c := &cli{out: &strings.Builder{}}
		dataDir := t.TempDir()
		vmDir := filepath.Join(t.TempDir(), "vms")
		var gotForGood *bool
		ops := serviceOps{
			stop:      func(context.Context, service.Role) error { return errors.New("nope") },
			loadAgent: func(string) (config.Agent, error) { t.Fatal("loadAgent should not run"); return config.Agent{}, nil },
		}
		if err := c.stopRole(t.Context(), service.Agent, ops); err == nil {
			t.Fatal("expected error")
		}
		ops.stop = func(context.Context, service.Role) error { return nil }
		ops.loadAgent = func(string) (config.Agent, error) { return config.Agent{DataDir: dataDir, VMDir: vmDir}, nil }
		ops.cleanAgent = func(_ context.Context, _ config.Agent, forGood bool) (int, error) {
			gotForGood = &forGood
			return 0, nil
		}
		if err := c.stopRole(t.Context(), service.Agent, ops); err != nil {
			t.Fatal(err)
		}
		if gotForGood == nil || *gotForGood {
			t.Fatalf("gotForGood = %v, want false", gotForGood)
		}
	})

	t.Run("server skips load and clean", func(t *testing.T) {
		c := &cli{out: &strings.Builder{}}
		var steps []string
		ops := serviceOps{
			stop:      func(context.Context, service.Role) error { steps = append(steps, "stop"); return nil },
			remove:    func(context.Context, service.Role) error { steps = append(steps, "remove"); return nil },
			loadAgent: func(string) (config.Agent, error) { t.Fatal("unexpected loadAgent"); return config.Agent{}, nil },
			cleanAgent: func(context.Context, config.Agent, bool) (int, error) {
				t.Fatal("unexpected cleanAgent")
				return 0, nil
			},
		}
		if err := c.stopRole(t.Context(), service.Server, ops); err != nil {
			t.Fatal(err)
		}
		if err := c.removeRole(t.Context(), service.Server, ops); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(steps, []string{"stop", "remove"}) {
			t.Fatalf("steps = %v", steps)
		}
	})
}

func TestValidateServiceAgentPaths(t *testing.T) {
	abs := t.TempDir()
	absLog := filepath.Join(abs, "agent.log")
	if err := validateServiceAgentPaths("agent.yaml", config.Agent{DataDir: abs, VMDir: filepath.Join(abs, "vms"), Log: config.Log{File: ""}}); err != nil {
		t.Fatalf("unexpected error for valid defaults: %v", err)
	}
	if err := validateServiceAgentPaths("agent.yaml", config.Agent{DataDir: abs, VMDir: filepath.Join(abs, "vms"), Log: config.Log{File: absLog}}); err != nil {
		t.Fatalf("unexpected error for valid absolute paths: %v", err)
	}
	for name, cfg := range map[string]config.Agent{
		"relative data_dir": {DataDir: "data", VMDir: filepath.Join(abs, "vms")},
		"relative vm_dir":   {DataDir: abs, VMDir: "vms"},
		"relative log.file": {DataDir: abs, VMDir: filepath.Join(abs, "vms"), Log: config.Log{File: "agent.log"}},
	} {
		if err := validateServiceAgentPaths("agent.yaml", cfg); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestEffectiveVMDirAndClean(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "data")
	oldVMDir := filepath.Join(t.TempDir(), "old-vms")
	newVMDir := filepath.Join(t.TempDir(), "new-vms")
	if err := os.MkdirAll(oldVMDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, nil))

	got, err := effectiveVMDir(config.Agent{DataDir: dataDir, VMDir: oldVMDir}, log)
	if err != nil || got != oldVMDir {
		t.Fatalf("first effectiveVMDir = %q, %v", got, err)
	}

	// reach.json alone should not block switching.
	if err := os.WriteFile(filepath.Join(oldVMDir, "reach.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = effectiveVMDir(config.Agent{DataDir: dataDir, VMDir: newVMDir}, log)
	if err != nil || got != newVMDir {
		t.Fatalf("switch with only reach.json: got %q, %v", got, err)
	}

	// Switch back to oldVMDir, then populate each marker type.
	for _, tc := range []struct {
		name  string
		setup func(dir string)
	}{
		{"agent record", func(dir string) { _ = os.WriteFile(filepath.Join(dir, "vm-1.json"), []byte("{}"), 0o600) }},
		{"qemu record", func(dir string) {
			_ = os.MkdirAll(filepath.Join(dir, "vm-1"), 0o700)
			_ = os.WriteFile(filepath.Join(dir, "vm-1", "vm.json"), []byte("{}"), 0o600)
		}},
		{"tart guests", func(dir string) {
			_ = os.MkdirAll(filepath.Join(dir, "guests", "vm-1"), 0o700)
		}},
		{"hyperv vms", func(dir string) {
			_ = os.MkdirAll(filepath.Join(dir, "hyperv", "vms", "vm-1"), 0o700)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dd := filepath.Join(t.TempDir(), "data")
			oldDir := filepath.Join(t.TempDir(), "old")
			newDir := filepath.Join(t.TempDir(), "new")
			if err := os.MkdirAll(oldDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := saveLastVMDir(dd, oldDir); err != nil {
				t.Fatal(err)
			}
			tc.setup(oldDir)
			var buf bytes.Buffer
			l := slog.New(slog.NewTextHandler(&buf, nil))
			got, err := effectiveVMDir(config.Agent{DataDir: dd, VMDir: newDir}, l)
			if err != nil {
				t.Fatal(err)
			}
			if got != oldDir {
				t.Fatalf("got %q, want previous %q", got, oldDir)
			}
			if !strings.Contains(buf.String(), "keeping it until they are gone") {
				t.Fatalf("expected warning, got %q", buf.String())
			}
			// Recorded state must still point to oldDir.
			last, err := readLastVMDir(dd)
			if err != nil || last != oldDir {
				t.Fatalf("recorded = %q, %v", last, err)
			}
		})
	}

	t.Run("unreadable previous vm_dir is retained", func(t *testing.T) {
		dd := filepath.Join(t.TempDir(), "data")
		notADir := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(notADir, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := saveLastVMDir(dd, notADir); err != nil {
			t.Fatal(err)
		}
		got, err := effectiveVMDir(config.Agent{DataDir: dd, VMDir: filepath.Join(t.TempDir(), "new")}, log)
		if err != nil || got != notADir {
			t.Fatalf("got %q, %v; want %q", got, err, notADir)
		}
	})

	t.Run("cleanAgentVMDirs cleans previous then current and updates state when empty", func(t *testing.T) {
		dd := filepath.Join(t.TempDir(), "data")
		oldDir := filepath.Join(t.TempDir(), "old")
		newDir := filepath.Join(t.TempDir(), "new")
		if err := os.MkdirAll(oldDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := saveLastVMDir(dd, oldDir); err != nil {
			t.Fatal(err)
		}
		var calls []string
		ran, err := cleanAgentVMDirs(t.Context(), config.Agent{DataDir: dd, VMDir: newDir}, true, func(_ context.Context, cfg config.Agent, forGood bool) (int, error) {
			calls = append(calls, fmt.Sprintf("%s:%t", cfg.VMDir, forGood))
			return 1, nil
		})
		if err != nil || ran != 2 {
			t.Fatalf("ran=%d err=%v", ran, err)
		}
		want := []string{oldDir + ":false", newDir + ":true"}
		if !reflect.DeepEqual(calls, want) {
			t.Fatalf("calls = %v, want %v", calls, want)
		}
		if last, err := readLastVMDir(dd); err != nil || last != newDir {
			t.Fatalf("last = %q, %v; want %q", last, err, newDir)
		}
	})

	t.Run("cleanAgentVMDirs preserves previous vm_dir on clean failure", func(t *testing.T) {
		dd := filepath.Join(t.TempDir(), "data")
		oldDir := filepath.Join(t.TempDir(), "old")
		newDir := filepath.Join(t.TempDir(), "new")
		if err := saveLastVMDir(dd, oldDir); err != nil {
			t.Fatal(err)
		}
		wantErr := errors.New("still running")
		_, err := cleanAgentVMDirs(t.Context(), config.Agent{DataDir: dd, VMDir: newDir}, true, func(_ context.Context, cfg config.Agent, _ bool) (int, error) {
			if cfg.VMDir == oldDir {
				return 0, wantErr
			}
			t.Fatal("should not clean new dir after old dir failure")
			return 0, nil
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		if last, err := readLastVMDir(dd); err != nil || last != oldDir {
			t.Fatalf("last = %q, %v; want %q", last, err, oldDir)
		}
	})
}

func TestSetupAgentRetainsExistingEnrollment(t *testing.T) {
	t.Run("other server or lookup failure keeps identity", func(t *testing.T) {
		socket := filepath.Join(clienttest.SocketDir(t), client.SocketName)
		l, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		var joinCalls atomic.Int32
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/join") {
				joinCalls.Add(1)
				http.Error(w, "must not join", http.StatusInternalServerError)
				return
			}
			httpjson.Handle(slog.New(slog.DiscardHandler), func(*http.Request) (any, error) {
				return nil, httpjson.Errorf(api.CodeNotFound, "no such machine")
			}).ServeHTTP(w, r)
		})}
		go srv.Serve(l)
		defer srv.Close()

		dataDir := t.TempDir()
		orig := writeTestIdentity(t, dataDir, "agent-from-a", []string{"https://server-a.example"})
		c := &cli{out: &strings.Builder{}, open: func() (*client.Client, error) { return client.Local(socket), nil }}
		err = c.setupAgent(t.Context(), config.Agent{DataDir: dataDir}, api.Facts{})
		if err == nil || !strings.Contains(err.Error(), "leaving its enrollment unchanged") {
			t.Fatalf("err = %v", err)
		}
		if joinCalls.Load() != 0 {
			t.Fatalf("expected 0 join calls, got %d", joinCalls.Load())
		}
		after, err := os.ReadFile(filepath.Join(dataDir, "identity.json"))
		if err != nil || !bytes.Equal(orig, after) {
			t.Fatalf("identity.json changed: err=%v", err)
		}
	})

	t.Run("corrupt identity is not overwritten", func(t *testing.T) {
		dataDir := t.TempDir()
		orig := []byte("{not json")
		if err := os.WriteFile(filepath.Join(dataDir, "identity.json"), orig, 0o600); err != nil {
			t.Fatal(err)
		}
		var openCalled bool
		c := &cli{out: &strings.Builder{}, open: func() (*client.Client, error) {
			openCalled = true
			return nil, errors.New("should not call server")
		}}
		err := c.setupAgent(t.Context(), config.Agent{DataDir: dataDir}, api.Facts{})
		if err == nil || !strings.Contains(err.Error(), "could not read the existing enrollment") {
			t.Fatalf("err = %v", err)
		}
		if openCalled {
			t.Fatal("should not contact server when existing enrollment cannot be read")
		}
		after, err := os.ReadFile(filepath.Join(dataDir, "identity.json"))
		if err != nil || !bytes.Equal(orig, after) {
			t.Fatalf("identity.json changed: err=%v", err)
		}
	})
}

func TestDoctorDedicatedServerAndPaths(t *testing.T) {
	t.Run("dedicated server skips agent checks", func(t *testing.T) {
		var out strings.Builder
		c := &cli{out: &out}
		dir := t.TempDir()
		customAgentDir := filepath.Join(dir, "custom-agent")
		agentYAML := filepath.Join(dir, "agent.yaml")
		if err := os.WriteFile(agentYAML, []byte("data_dir: "+customAgentDir+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		deps := doctorDeps{
			allowed: func() error { return nil },
			status: func(_ context.Context, r service.Role) (service.State, error) {
				return service.State{Installed: r == service.Server, Running: r == service.Server}, nil
			},
			define:          func(service.Role) (service.Definition, error) { return service.Definition{Role: service.Server}, nil },
			checkService:    func(context.Context, service.Definition) error { return nil },
			answers:         func(context.Context) error { return nil },
			agentConfigFile: agentYAML,
			agentDefaultDir: filepath.Join(dir, "agent"),
			loadAgent:       func(string) (config.Agent, error) { t.Fatal("loadAgent should not run"); return config.Agent{}, nil },
			checkHost: func(context.Context, config.Agent) (api.Facts, api.Resources, error) {
				t.Fatal("checkHost should not run")
				return api.Facts{}, api.Resources{}, nil
			},
			space:       func(string) (hostinfo.Disk, error) { t.Fatal("space should not run"); return hostinfo.Disk{}, nil },
			openLink:    agent.OpenLink,
			fitting:     fitting,
			serviceLogs: func(r service.Role) string { return "custom-log " + string(r) },
		}
		if err := c.runDoctor(t.Context(), deps); err != nil {
			t.Fatalf("err=%v out=%s", err, out.String())
		}
		if !strings.Contains(out.String(), "Runner machine:\n  not on this machine") {
			t.Fatalf("out = %q", out.String())
		}
	})

	t.Run("server with broken agent.yaml reports configuration problem", func(t *testing.T) {
		var out strings.Builder
		c := &cli{out: &out}
		dir := t.TempDir()
		brokenAgent := filepath.Join(dir, "agent.yaml")
		if err := os.WriteFile(brokenAgent, []byte("invalid: [yaml"), 0o600); err != nil {
			t.Fatal(err)
		}
		deps := doctorDeps{
			allowed: func() error { return nil },
			status: func(_ context.Context, r service.Role) (service.State, error) {
				return service.State{Installed: r == service.Server, Running: r == service.Server}, nil
			},
			define:          func(service.Role) (service.Definition, error) { return service.Definition{Role: service.Server}, nil },
			checkService:    func(context.Context, service.Definition) error { return nil },
			answers:         func(context.Context) error { return nil },
			agentConfigFile: brokenAgent,
			agentDefaultDir: filepath.Join(dir, "agent"),
			loadAgent:       config.LoadAgent,
			serviceLogs:     func(r service.Role) string { return "custom-log " + string(r) },
		}
		if err := c.runDoctor(t.Context(), deps); err == nil {
			t.Fatalf("expected error for broken agent.yaml, out=%s", out.String())
		}
		if !strings.Contains(out.String(), "PROBLEM  the configuration is valid:") {
			t.Fatalf("expected configuration problem in out = %q", out.String())
		}
	})

	t.Run("server with custom data_dir identity.json checks runner", func(t *testing.T) {
		var out strings.Builder
		c := &cli{out: &out}
		dir := t.TempDir()
		customAgentDir := filepath.Join(dir, "custom-agent")
		if err := os.MkdirAll(customAgentDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(customAgentDir, "identity.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		agentYAML := filepath.Join(dir, "agent.yaml")
		if err := os.WriteFile(agentYAML, []byte("data_dir: "+customAgentDir+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		hostChecked := false
		deps := doctorDeps{
			allowed: func() error { return nil },
			status: func(_ context.Context, r service.Role) (service.State, error) {
				return service.State{Installed: r == service.Server, Running: r == service.Server}, nil
			},
			define:          func(service.Role) (service.Definition, error) { return service.Definition{Role: service.Server}, nil },
			checkService:    func(context.Context, service.Definition) error { return nil },
			answers:         func(context.Context) error { return nil },
			agentConfigFile: agentYAML,
			agentDefaultDir: filepath.Join(dir, "default-agent"),
			loadAgent: func(string) (config.Agent, error) {
				return config.Agent{DataDir: customAgentDir, VMDir: filepath.Join(dir, "vms")}, nil
			},
			checkHost: func(context.Context, config.Agent) (api.Facts, api.Resources, error) {
				hostChecked = true
				return api.Facts{}, api.Resources{}, nil
			},
			space:       func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 100 << 30, Free: 80 << 30}, nil },
			openLink:    func(string) (*agent.Link, error) { return nil, agent.ErrNotJoined },
			fitting:     fitting,
			serviceLogs: func(r service.Role) string { return "custom-log " + string(r) },
		}
		if err := c.runDoctor(t.Context(), deps); err != nil {
			t.Fatalf("err=%v out=%s", err, out.String())
		}
		if !hostChecked {
			t.Fatal("expected runner host check when custom data_dir has identity.json")
		}
	})

	t.Run("doctor --json emits single valid document", func(t *testing.T) {
		var out strings.Builder
		c := &cli{out: &out, json: true}
		dir := t.TempDir()
		brokenAgent := filepath.Join(dir, "agent.yaml")
		if err := os.WriteFile(brokenAgent, []byte("invalid: [yaml"), 0o600); err != nil {
			t.Fatal(err)
		}
		deps := doctorDeps{
			allowed: func() error { return nil },
			status: func(_ context.Context, r service.Role) (service.State, error) {
				return service.State{Installed: r == service.Server, Running: r == service.Server}, nil
			},
			define:          func(service.Role) (service.Definition, error) { return service.Definition{Role: service.Server}, nil },
			checkService:    func(context.Context, service.Definition) error { return nil },
			answers:         func(context.Context) error { return nil },
			agentConfigFile: brokenAgent,
			agentDefaultDir: filepath.Join(dir, "agent"),
			loadAgent:       config.LoadAgent,
			serviceLogs:     func(r service.Role) string { return "custom-log " + string(r) },
		}
		err := c.runDoctor(t.Context(), deps)
		if err == nil {
			t.Fatal("expected non-nil error when doctor reports problems")
		}
		var rep doctorReport
		if jerr := json.Unmarshal([]byte(out.String()), &rep); jerr != nil {
			t.Fatalf("invalid JSON: %v\n%s", jerr, out.String())
		}
		if rep.OK || rep.Problems != 1 || !rep.Server || !rep.Agent || len(rep.Checks) == 0 {
			t.Fatalf("unexpected doctor report: %+v", rep)
		}
	})

	t.Run("server with existing agent identity still checks runner", func(t *testing.T) {
		var out strings.Builder
		c := &cli{out: &out}
		dir := t.TempDir()
		agentDir := filepath.Join(dir, "agent")
		if err := os.MkdirAll(agentDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(agentDir, "identity.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		hostChecked := false
		deps := doctorDeps{
			allowed: func() error { return nil },
			status: func(_ context.Context, r service.Role) (service.State, error) {
				return service.State{Installed: r == service.Server, Running: r == service.Server}, nil
			},
			define:          func(service.Role) (service.Definition, error) { return service.Definition{Role: service.Server}, nil },
			checkService:    func(context.Context, service.Definition) error { return nil },
			answers:         func(context.Context) error { return nil },
			agentConfigFile: filepath.Join(dir, "missing.yaml"),
			agentDefaultDir: agentDir,
			loadAgent: func(string) (config.Agent, error) {
				return config.Agent{DataDir: agentDir, VMDir: filepath.Join(dir, "vms")}, nil
			},
			checkHost: func(context.Context, config.Agent) (api.Facts, api.Resources, error) {
				hostChecked = true
				return api.Facts{}, api.Resources{}, nil
			},
			space:       func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 100 << 30, Free: 80 << 30}, nil },
			openLink:    func(string) (*agent.Link, error) { return nil, agent.ErrNotJoined },
			fitting:     fitting,
			serviceLogs: func(r service.Role) string { return "custom-log " + string(r) },
		}
		if err := c.runDoctor(t.Context(), deps); err != nil {
			t.Fatalf("err=%v out=%s", err, out.String())
		}
		if !hostChecked {
			t.Fatal("expected runner host check when identity.json exists")
		}
	})

	t.Run("fresh machine still checks runner", func(t *testing.T) {
		var out strings.Builder
		c := &cli{out: &out}
		dir := t.TempDir()
		hostChecked := false
		deps := doctorDeps{
			allowed:         func() error { return nil },
			status:          func(context.Context, service.Role) (service.State, error) { return service.State{}, nil },
			agentConfigFile: filepath.Join(dir, "missing.yaml"),
			agentDefaultDir: filepath.Join(dir, "agent"),
			loadAgent: func(string) (config.Agent, error) {
				return config.Agent{DataDir: filepath.Join(dir, "agent"), VMDir: filepath.Join(dir, "vms")}, nil
			},
			checkHost: func(context.Context, config.Agent) (api.Facts, api.Resources, error) {
				hostChecked = true
				return api.Facts{}, api.Resources{}, nil
			},
			space:       func(string) (hostinfo.Disk, error) { return hostinfo.Disk{Total: 100 << 30, Free: 80 << 30}, nil },
			openLink:    func(string) (*agent.Link, error) { return nil, agent.ErrNotJoined },
			fitting:     fitting,
			serviceLogs: serviceLogs,
		}
		if err := c.runDoctor(t.Context(), deps); err != nil {
			t.Fatalf("err=%v out=%s", err, out.String())
		}
		if !hostChecked {
			t.Fatal("expected host check on fresh machine")
		}
	})

	t.Run("installed agent with relative vm_dir fails validation and uses serviceLogs", func(t *testing.T) {
		var out strings.Builder
		c := &cli{out: &out}
		dir := t.TempDir()
		deps := doctorDeps{
			allowed: func() error { return nil },
			status: func(_ context.Context, r service.Role) (service.State, error) {
				return service.State{Installed: r == service.Agent, Running: false, Detail: "stopped"}, nil
			},
			agentConfigFile: filepath.Join(dir, "agent.yaml"),
			agentDefaultDir: filepath.Join(dir, "agent"),
			loadAgent:       func(string) (config.Agent, error) { return config.Agent{DataDir: dir, VMDir: "vms"}, nil },
			checkHost: func(context.Context, config.Agent) (api.Facts, api.Resources, error) {
				t.Fatal("checkHost should not run")
				return api.Facts{}, api.Resources{}, nil
			},
			serviceLogs: func(service.Role) string { return `tail -f "/var/log/custom.log"` },
		}
		err := c.runDoctor(t.Context(), deps)
		if err == nil {
			t.Fatal("expected doctor problems")
		}
		if !strings.Contains(out.String(), `tail -f "/var/log/custom.log"`) || !strings.Contains(out.String(), "must be absolute paths") {
			t.Fatalf("out = %q", out.String())
		}
	})
}

func TestCheckTimeouts(t *testing.T) {
	orig := checkTimeout
	checkTimeout = 80 * time.Millisecond
	t.Cleanup(func() { checkTimeout = orig })

	t.Run("fitting times out on hung server", func(t *testing.T) {
		release := make(chan struct{})
		caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		caTmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: "test-ca"},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(time.Hour),
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		caCert, err := x509.ParseCertificate(caDER)
		if err != nil {
			t.Fatal(err)
		}
		srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		srvTmpl := &x509.Certificate{
			SerialNumber: big.NewInt(2),
			DNSNames:     []string{"server.runherd.internal"},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}))
		srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{srvDER}, PrivateKey: srvKey}}}
		srv.StartTLS()
		defer srv.Close()
		defer close(release)

		dataDir := t.TempDir()
		cliKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		cliTmpl := &x509.Certificate{
			SerialNumber: big.NewInt(3),
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		}
		cliDER, err := x509.CreateCertificate(rand.Reader, cliTmpl, caCert, &cliKey.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		cliKeyDER, err := x509.MarshalECPrivateKey(cliKey)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(agent.Identity{
			AgentID:     "a1",
			Key:         string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: cliKeyDER})),
			Certificate: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cliDER})),
			CA:          string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})),
			Servers:     []string{srv.URL},
		})
		if err := os.WriteFile(filepath.Join(dataDir, "identity.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		l, err := agent.OpenLink(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, _, err = fitting(t.Context(), l, api.Facts{}, api.Resources{})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("fitting took too long: %v", elapsed)
		}
	})

	t.Run("setupAgent times out on hung local server and keeps identity", func(t *testing.T) {
		release := make(chan struct{})
		socket := filepath.Join(clienttest.SocketDir(t), client.SocketName)
		l, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		})}
		go srv.Serve(l)
		defer srv.Close()
		defer close(release)

		dataDir := t.TempDir()
		writeTestIdentity(t, dataDir, "a1", []string{"https://other.example"})
		c := &cli{out: &strings.Builder{}, open: func() (*client.Client, error) { return client.Local(socket), nil }}
		start := time.Now()
		err = c.setupAgent(t.Context(), config.Agent{DataDir: dataDir}, api.Facts{})
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "leaving its enrollment unchanged") {
			t.Fatalf("err = %v", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("setupAgent took too long: %v", elapsed)
		}
	})

	t.Run("next times out on hung local server", func(t *testing.T) {
		release := make(chan struct{})
		socket := filepath.Join(clienttest.SocketDir(t), client.SocketName)
		l, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			}
		})}
		go srv.Serve(l)
		defer srv.Close()
		defer close(release)

		c := &cli{out: &strings.Builder{}, open: func() (*client.Client, error) { return client.Local(socket), nil }}
		start := time.Now()
		c.next(t.Context())
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("next took too long: %v", elapsed)
		}
	})
}

func TestJoinTokenArgWarnings(t *testing.T) {
	const fakeToken = "fake-token-never-echo"

	t.Run("agent --join token warns without echoing token", func(t *testing.T) {
		var out, errOut strings.Builder
		badConfig := filepath.Join(t.TempDir(), "missing.yaml")
		_ = Run(t.Context(), []string{"agent", "--config", badConfig, "--join", fakeToken}, nil, &out, &errOut)
		got := errOut.String()
		if !strings.Contains(got, "--join -") || strings.Contains(got, fakeToken) {
			t.Fatalf("errOut = %q", got)
		}
	})

	t.Run("agent --join - does not warn", func(t *testing.T) {
		var out, errOut strings.Builder
		badConfig := filepath.Join(t.TempDir(), "missing.yaml")
		_ = Run(t.Context(), []string{"agent", "--config", badConfig, "--join", "-"}, strings.NewReader(""), &out, &errOut)
		if strings.Contains(errOut.String(), "warning: passing the join token") {
			t.Fatalf("unexpected warning: %q", errOut.String())
		}
	})

	t.Run("join token warns without echoing token", func(t *testing.T) {
		var out, errOut strings.Builder
		_ = Run(t.Context(), []string{"join", fakeToken}, nil, &out, &errOut)
		got := errOut.String()
		if !strings.Contains(got, "runherd join -") || strings.Contains(got, fakeToken) {
			t.Fatalf("errOut = %q", got)
		}
	})

	t.Run("join - does not warn", func(t *testing.T) {
		var out, errOut strings.Builder
		_ = Run(t.Context(), []string{"join", "-"}, strings.NewReader(""), &out, &errOut)
		if strings.Contains(errOut.String(), "warning: passing the join token") {
			t.Fatalf("unexpected warning: %q", errOut.String())
		}
	})
}

func TestSetupServerOnlyRejectsAgentFlags(t *testing.T) {
	c := &cli{out: &strings.Builder{}}
	cmd := c.setupCommand()
	cmd.SetArgs([]string{"--server-only", "--shared"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	err := cmd.ExecuteContext(t.Context())
	if err == nil || !strings.Contains(err.Error(), "cannot be used with --server-only") {
		t.Fatalf("err = %v, want server-only flag error", err)
	}
}

func TestServiceLogsFor(t *testing.T) {
	if got := serviceLogsFor(service.Server, ""); got != service.Logs(service.Server) {
		t.Fatalf("empty log.file: got %q, want %q", got, service.Logs(service.Server))
	}
	if def := service.LogFile(service.Agent); def != "" {
		if got := serviceLogsFor(service.Agent, def); got != service.Logs(service.Agent) {
			t.Fatalf("default log.file: got %q, want %q", got, service.Logs(service.Agent))
		}
	}
	custom := filepath.Join(t.TempDir(), "custom.log")
	got := serviceLogsFor(service.Server, custom)
	if runtime.GOOS == "windows" {
		if !strings.Contains(got, "Get-Content") || !strings.Contains(got, custom) {
			t.Fatalf("windows got %q", got)
		}
	} else {
		if got != fmt.Sprintf("tail -f %q", custom) {
			t.Fatalf("got %q", got)
		}
	}
}

func TestSetupErrorsAndJSON(t *testing.T) {
	open, _, _ := startMockAdminServer(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch r.URL.Path {
		case "/api/v1/apps":
			writeJSON(w, []api.App{})
		case "/api/v1/overview":
			writeJSON(w, api.Overview{})
		default:
			http.NotFound(w, r)
		}
	})

	t.Run("enrollment error fails setup non-zero without connecting github", func(t *testing.T) {
		var out, errOut strings.Builder
		c := &cli{out: &out, errOut: &errOut, open: open}
		enrollErr := errors.New("this machine is already joined (agent a1), but this server could not confirm it")
		deps := setupDeps{
			allowed:     func() error { return nil },
			loadAgent:   func() (config.Agent, error) { return config.Agent{Name: "box"}, nil },
			setupServer: func(context.Context) error { return nil },
			checkHost: func(context.Context, config.Agent) (api.Facts, api.Resources, error) {
				return api.Facts{}, api.Resources{}, nil
			},
			setupAgent: func(context.Context, config.Agent, api.Facts) error { return enrollErr },
			connectGitHub: func(context.Context, github.ConnectOptions) (api.App, error) {
				t.Fatal("connectGitHub must not run after enrollment failure")
				return api.App{}, nil
			},
		}
		err := c.runSetup(t.Context(), share{}, github.ConnectOptions{}, false, false, deps)
		if !errors.Is(err, enrollErr) {
			t.Fatalf("err = %v, want %v", err, enrollErr)
		}
		if strings.Contains(out.String(), "does not run jobs itself") {
			t.Fatalf("enrollment error was downgraded to host check warning: %q", out.String())
		}
	})

	t.Run("host.Check failure stays non-fatal and json stays pure", func(t *testing.T) {
		var out, errOut strings.Builder
		c := &cli{out: &out, errOut: &errOut, json: true, open: open}
		deps := setupDeps{
			allowed:     func() error { return nil },
			loadAgent:   func() (config.Agent, error) { return config.Agent{Name: "box"}, nil },
			setupServer: func(context.Context) error { c.note("The server runs."); return nil },
			checkHost: func(context.Context, config.Agent) (api.Facts, api.Resources, error) {
				return api.Facts{}, api.Resources{}, errors.New("no KVM")
			},
			setupAgent: func(context.Context, config.Agent, api.Facts) error {
				t.Fatal("setupAgent must not run when host.Check fails")
				return nil
			},
			connectGitHub: func(context.Context, github.ConnectOptions) (api.App, error) {
				return api.App{ID: "app-1", Name: "my-app"}, nil
			},
		}
		if err := c.runSetup(t.Context(), share{}, github.ConnectOptions{}, false, false, deps); err != nil {
			t.Fatalf("expected non-fatal host.Check failure, got %v", err)
		}
		var res setupResult
		if err := json.Unmarshal([]byte(out.String()), &res); err != nil {
			t.Fatalf("setup --json invalid JSON: %v\nstdout=%q", err, out.String())
		}
		if res.Server != "running" || res.AgentProblem != "no KVM" || res.GitHub == nil || res.GitHub.Name != "my-app" {
			t.Fatalf("unexpected setup --json payload: %+v", res)
		}
		if !strings.Contains(errOut.String(), "The server runs.") || !strings.Contains(errOut.String(), "no KVM") {
			t.Fatalf("expected progress notes on stderr, got %q", errOut.String())
		}
	})

	t.Run("standby emits valid json", func(t *testing.T) {
		var out, errOut strings.Builder
		c := &cli{out: &out, errOut: &errOut, json: true, open: open}
		deps := setupDeps{
			allowed:     func() error { return nil },
			setupServer: func(context.Context) error { return client.ErrStandby },
		}
		if err := c.runSetup(t.Context(), share{}, github.ConnectOptions{}, true, true, deps); err != nil {
			t.Fatalf("standby setup failed: %v", err)
		}
		var res setupResult
		if err := json.Unmarshal([]byte(out.String()), &res); err != nil {
			t.Fatalf("invalid JSON: %v\n%s", err, out.String())
		}
		if res.Server != "standby" || !res.Standby {
			t.Fatalf("unexpected standby result: %+v", res)
		}
	})
}
