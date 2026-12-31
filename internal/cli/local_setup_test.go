package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/server"
	"github.com/Aero123421/runherd/internal/service"
)

func TestServerCommandServiceRefusesMissingDB(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "unmounted")
	cfgFile := filepath.Join(t.TempDir(), "server.yaml")
	if err := os.WriteFile(cfgFile, []byte("data_dir: "+dir+"\nui:\n  listen: \"off\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := (&cli{}).serverCommand()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"--service", "--config", cfgFile})
	err := cmd.ExecuteContext(t.Context())
	if err == nil || !strings.Contains(err.Error(), "database is unavailable or uninitialized") {
		t.Fatalf("server --service with missing DB: err = %v", err)
	}
	if _, statErr := os.Lstat(dir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("server --service created missing data_dir %s", dir)
	}
}

func TestAgentServiceWritable(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-only ProtectSystem=strict writable paths")
	}
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	vmDir := filepath.Join(base, "vms")
	lastDir := filepath.Join(base, "old-vms")
	cacheSSD := filepath.Join(base, "cache-ssd")
	cacheHDD := filepath.Join(base, "cache-hdd")
	logDir := filepath.Join(base, "logs")
	logFile := filepath.Join(logDir, "agent.log")

	if err := saveLastVMDir(dataDir, lastDir); err != nil {
		t.Fatal(err)
	}
	cfg := config.Agent{
		DataDir: dataDir,
		VMDir:   vmDir,
		Cache: config.AgentCache{
			Tiers: []config.Tier{{Path: cacheSSD}, {Path: cacheHDD}, {Path: vmDir}},
		},
		Log: config.Log{File: logFile},
	}
	got, err := agentServiceWritable(cfg)
	if err != nil {
		t.Fatalf("agentServiceWritable: %v", err)
	}
	want := []string{dataDir, vmDir, lastDir, cacheSSD, cacheHDD, logDir}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	// Same last vm_dir is deduplicated.
	if err := saveLastVMDir(dataDir, vmDir); err != nil {
		t.Fatal(err)
	}
	got, err = agentServiceWritable(cfg)
	if err != nil {
		t.Fatalf("agentServiceWritable dedup: %v", err)
	}
	want = []string{dataDir, vmDir, cacheSSD, cacheHDD, logDir}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("dedup got %v, want %v", got, want)
	}

	// Corrupt/relative recorded vm_dir fails clearly.
	if err := os.WriteFile(vmDirStateFile(dataDir), []byte("relative/vms\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := agentServiceWritable(cfg); err == nil || !strings.Contains(err.Error(), "previous vm_dir state") {
		t.Fatalf("relative last vm_dir: err = %v", err)
	}
	_ = os.Remove(vmDirStateFile(dataDir))

	// log.file directly inside a parent system dir must be rejected rather than granting that dir.
	for _, badLog := range []string{"/var/log/runherd-agent.log", "/var/agent.log", "/agent.log"} {
		badCfg := cfg
		badCfg.Log.File = badLog
		if _, err := agentServiceWritable(badCfg); err == nil || !strings.Contains(err.Error(), "system directory") {
			t.Errorf("agentServiceWritable(log.file=%q) = %v, want system directory refusal", badLog, err)
		}
	}
}

func TestInstallRoleServerPreflightAndAgentLogDir(t *testing.T) {
	ctx := t.Context()

	t.Run("server_empty_sqlite_fails_early", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "empty")
		cfg := config.Server{DataDir: dir, Listen: "127.0.0.1:0", UI: config.UI{Listen: "off"}}
		if err := cfg.Finish(); err != nil {
			t.Fatal(err)
		}
		installed := false
		ops := installOps{
			allowed:     func() error { return nil },
			define:      func(r service.Role) (service.Definition, error) { return service.Definition{Role: r}, nil },
			loadServer:  func(string) (config.Server, error) { return cfg, nil },
			checkServer: server.CheckManagedState,
			installSvc: func(context.Context, service.Definition) error {
				installed = true
				return nil
			},
		}
		err := installRole(ctx, service.Server, ops)
		if err == nil || !strings.Contains(err.Error(), "runherd setup") {
			t.Fatalf("err = %v, want setup guidance", err)
		}
		if installed {
			t.Fatal("service.Install should not have been called on empty SQLite state")
		}
		if _, statErr := os.Lstat(dir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("installRole created %s", dir)
		}
	})

	t.Run("server_complete_sqlite_installs", func(t *testing.T) {
		cfg := config.Server{DataDir: t.TempDir(), Listen: "127.0.0.1:0", UI: config.UI{Listen: "off"}}
		if err := cfg.Finish(); err != nil {
			t.Fatal(err)
		}
		if err := server.PrepareSetup(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		installed := false
		ops := installOps{
			allowed:     func() error { return nil },
			define:      func(r service.Role) (service.Definition, error) { return service.Definition{Role: r}, nil },
			loadServer:  func(string) (config.Server, error) { return cfg, nil },
			checkServer: server.CheckManagedState,
			installSvc: func(context.Context, service.Definition) error {
				installed = true
				return nil
			},
		}
		if err := installRole(ctx, service.Server, ops); err != nil || !installed {
			t.Fatalf("err=%v installed=%v", err, installed)
		}
	})

	t.Run("server_postgres_skips_sqlite_check", func(t *testing.T) {
		cfg := config.Server{
			DataDir:  filepath.Join(t.TempDir(), "unused"),
			Listen:   "127.0.0.1:0",
			UI:       config.UI{Listen: "off"},
			Database: "postgres://user:pass@127.0.0.1:1/runherd",
		}
		if err := cfg.Finish(); err != nil {
			t.Fatal(err)
		}
		installed := false
		ops := installOps{
			allowed:     func() error { return nil },
			define:      func(r service.Role) (service.Definition, error) { return service.Definition{Role: r}, nil },
			loadServer:  func(string) (config.Server, error) { return cfg, nil },
			checkServer: server.CheckManagedState,
			installSvc: func(context.Context, service.Definition) error {
				installed = true
				return nil
			},
		}
		if err := installRole(ctx, service.Server, ops); err != nil || !installed {
			t.Fatalf("err=%v installed=%v", err, installed)
		}
	})

	t.Run("allowed_error_precedes_define_and_check", func(t *testing.T) {
		wantErr := errors.New("needs sudo")
		ops := installOps{
			allowed: func() error { return wantErr },
			define: func(service.Role) (service.Definition, error) {
				t.Fatal("define called")
				return service.Definition{}, nil
			},
			checkServer: func(config.Server) error { t.Fatal("checkServer called"); return nil },
			installSvc:  func(context.Context, service.Definition) error { t.Fatal("installSvc called"); return nil },
		}
		if err := installRole(ctx, service.Server, ops); !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	})

	t.Run("linux_agent_creates_log_dir_before_install", func(t *testing.T) {
		logDir := filepath.Join(t.TempDir(), "agent-logs")
		var steps []string
		ops := installOps{
			allowed: func() error { steps = append(steps, "allowed"); return nil },
			define: func(r service.Role) (service.Definition, error) {
				steps = append(steps, "define")
				return service.Definition{Role: r}, nil
			},
			loadAgent: func(string) (config.Agent, error) {
				return config.Agent{Log: config.Log{File: filepath.Join(logDir, "agent.log")}}, nil
			},
			ensureDir: func(dir string) error {
				if dir != logDir {
					t.Fatalf("ensureDir(%q), want %q", dir, logDir)
				}
				steps = append(steps, "ensureDir")
				return nil
			},
			installSvc: func(context.Context, service.Definition) error {
				steps = append(steps, "install")
				return nil
			},
			goos: "linux",
		}
		if err := installRole(ctx, service.Agent, ops); err != nil {
			t.Fatalf("err = %v", err)
		}
		want := []string{"allowed", "define", "ensureDir", "install"}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("steps = %v, want %v", steps, want)
		}
	})
}
