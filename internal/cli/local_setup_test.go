package cli

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/client"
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
	got, _, err := agentServicePaths(cfg)
	if err != nil {
		t.Fatalf("agentServicePaths: %v", err)
	}
	want := []string{dataDir, vmDir, lastDir, cacheSSD, cacheHDD, logDir}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}

	// Same last vm_dir is deduplicated.
	if err := saveLastVMDir(dataDir, vmDir); err != nil {
		t.Fatal(err)
	}
	got, _, err = agentServicePaths(cfg)
	if err != nil {
		t.Fatalf("agentServicePaths dedup: %v", err)
	}
	want = []string{dataDir, vmDir, cacheSSD, cacheHDD, logDir}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("dedup got %v, want %v", got, want)
	}

	// Corrupt/relative recorded vm_dir fails clearly.
	if err := os.WriteFile(vmDirStateFile(dataDir), []byte("relative/vms\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := agentServicePaths(cfg); err == nil || !strings.Contains(err.Error(), "previous vm_dir state") {
		t.Fatalf("relative last vm_dir: err = %v", err)
	}
	_ = os.Remove(vmDirStateFile(dataDir))

	// log.file directly inside a parent system dir must be rejected rather than granting that dir.
	for _, badLog := range []string{"/var/log/runherd-agent.log", "/var/agent.log", "/agent.log"} {
		badCfg := cfg
		badCfg.Log.File = badLog
		if _, _, err := agentServicePaths(badCfg); err == nil || !strings.Contains(err.Error(), "system directory") {
			t.Errorf("agentServicePaths(log.file=%q) = %v, want system directory refusal", badLog, err)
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

	t.Run("linux_agent_creates_active_dirs_before_install", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		vmDir := filepath.Join(base, "vms")
		cacheDir := filepath.Join(base, "cache")
		logDir := filepath.Join(base, "agent-logs")
		lastDir := filepath.Join(base, "old-vms")
		if err := saveLastVMDir(dataDir, lastDir); err != nil {
			t.Fatal(err)
		}
		var steps []string
		var ensured []string
		ops := installOps{
			allowed: func() error { steps = append(steps, "allowed"); return nil },
			define: func(service.Role) (service.Definition, error) {
				t.Fatal("linux agent install should load config once via loadAgent")
				return service.Definition{}, nil
			},
			loadAgent: func(string) (config.Agent, error) {
				steps = append(steps, "load")
				return config.Agent{
					DataDir: dataDir,
					VMDir:   vmDir,
					Cache:   config.AgentCache{Tiers: []config.Tier{{Path: cacheDir}}},
					Log:     config.Log{File: filepath.Join(logDir, "agent.log")},
				}, nil
			},
			ensureDir: func(dir string) error {
				steps = append(steps, "ensureDir")
				ensured = append(ensured, dir)
				return nil
			},
			installSvc: func(_ context.Context, d service.Definition) error {
				steps = append(steps, "install")
				wantW := []string{dataDir, vmDir, lastDir, cacheDir, logDir}
				if !reflect.DeepEqual(d.Writable, wantW) {
					t.Fatalf("d.Writable = %v, want %v", d.Writable, wantW)
				}
				return nil
			},
			goos: "linux",
		}
		if err := installRole(ctx, service.Agent, ops); err != nil {
			t.Fatalf("err = %v", err)
		}
		wantEnsured := []string{dataDir, vmDir, cacheDir, logDir}
		if !reflect.DeepEqual(ensured, wantEnsured) {
			t.Fatalf("ensured = %v, want %v", ensured, wantEnsured)
		}
		wantSteps := []string{"allowed", "load", "ensureDir", "ensureDir", "ensureDir", "ensureDir", "install"}
		if !reflect.DeepEqual(steps, wantSteps) {
			t.Fatalf("steps = %v, want %v", steps, wantSteps)
		}
	})

	t.Run("non_linux_agent_preserves_define_only_flow", func(t *testing.T) {
		var steps []string
		ops := installOps{
			allowed: func() error { steps = append(steps, "allowed"); return nil },
			define: func(r service.Role) (service.Definition, error) {
				steps = append(steps, "define")
				return service.Definition{Role: r}, nil
			},
			loadAgent: func(string) (config.Agent, error) {
				t.Fatal("loadAgent should not run on non-linux")
				return config.Agent{}, nil
			},
			ensureDir: func(string) error {
				t.Fatal("ensureDir should not run on non-linux")
				return nil
			},
			installSvc: func(context.Context, service.Definition) error {
				steps = append(steps, "install")
				return nil
			},
			goos: "darwin",
		}
		if err := installRole(ctx, service.Agent, ops); err != nil {
			t.Fatalf("err = %v", err)
		}
		if want := []string{"allowed", "define", "install"}; !reflect.DeepEqual(steps, want) {
			t.Fatalf("steps = %v, want %v", steps, want)
		}
	})
}

func TestLinuxAgentServiceDirsPrecreateAndGuards(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-only ProtectSystem=strict agent directory handling")
	}
	ctx := t.Context()

	t.Run("restart_precreates_active_dirs_only_and_keeps_existing_mode", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		vmDir := filepath.Join(base, "vms")
		lastDir := filepath.Join(base, "old-vms")
		cacheSSD := filepath.Join(base, "cache-ssd")
		cacheHDD := filepath.Join(base, "cache-hdd")
		logDir := filepath.Join(base, "logs")
		if err := saveLastVMDir(dataDir, lastDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dataDir, 0o750); err != nil {
			t.Fatal(err)
		}
		unrelated := filepath.Join(base, "unrelated")
		if err := os.Mkdir(unrelated, 0o755); err != nil {
			t.Fatal(err)
		}
		beforeData, err := os.Stat(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		beforeUnrelated, err := os.Stat(unrelated)
		if err != nil {
			t.Fatal(err)
		}
		cfg := config.Agent{
			DataDir: dataDir,
			VMDir:   vmDir,
			Cache:   config.AgentCache{Tiers: []config.Tier{{Path: cacheSSD}, {Path: cacheHDD}}},
			Log:     config.Log{File: filepath.Join(logDir, "agent.log")},
		}
		var restarted service.Definition
		ops := startOps{
			allowed: func() error { return nil },
			status:  func(context.Context, service.Role) (service.State, error) { return service.State{Installed: true}, nil },
			define: func(service.Role) (service.Definition, error) {
				t.Fatal("unexpected define")
				return service.Definition{}, nil
			},
			loadAgent: func(string) (config.Agent, error) {
				return cfg, nil
			},
			ensureDir: defaultStartOps().ensureDir,
			restartSvc: func(_ context.Context, d service.Definition) error {
				restarted = d
				return nil
			},
			goos: "linux",
		}
		if err := restartRole(ctx, service.Agent, ops); err != nil {
			t.Fatalf("restartRole: %v", err)
		}
		for _, dir := range []string{dataDir, vmDir, cacheSSD, cacheHDD, logDir} {
			st, err := os.Stat(dir)
			if err != nil || !st.IsDir() {
				t.Errorf("expected active dir %s to exist as directory: st=%v err=%v", dir, st, err)
			}
		}
		if _, err := os.Lstat(lastDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("historical last vm_dir %s was recreated: %v", lastDir, err)
		}
		wantW := []string{dataDir, vmDir, lastDir, cacheSSD, cacheHDD, logDir}
		if !reflect.DeepEqual(restarted.Writable, wantW) {
			t.Fatalf("restarted.Writable = %v, want %v", restarted.Writable, wantW)
		}
		afterData, err := os.Stat(dataDir)
		if err != nil || afterData.Mode().Perm() != beforeData.Mode().Perm() {
			t.Fatalf("existing dataDir mode changed: before=%v after=%v err=%v", beforeData.Mode().Perm(), afterData.Mode().Perm(), err)
		}
		afterUnrelated, err := os.Stat(unrelated)
		if err != nil || afterUnrelated.Mode().Perm() != beforeUnrelated.Mode().Perm() {
			t.Fatalf("unrelated dir mode changed: before=%v after=%v err=%v", beforeUnrelated.Mode().Perm(), afterUnrelated.Mode().Perm(), err)
		}
	})

	t.Run("restart_not_installed_or_disallowed_creates_nothing", func(t *testing.T) {
		base := t.TempDir()
		vmDir := filepath.Join(base, "vms")
		ops := startOps{
			allowed: func() error { return errors.New("needs sudo") },
			status: func(context.Context, service.Role) (service.State, error) {
				t.Fatal("status called")
				return service.State{}, nil
			},
			loadAgent: func(string) (config.Agent, error) {
				t.Fatal("loadAgent called")
				return config.Agent{}, nil
			},
			ensureDir:  defaultStartOps().ensureDir,
			restartSvc: func(context.Context, service.Definition) error { t.Fatal("restartSvc called"); return nil },
			goos:       "linux",
		}
		if err := restartRole(ctx, service.Agent, ops); err == nil {
			t.Fatal("expected allowed error")
		}
		ops.allowed = func() error { return nil }
		ops.status = func(context.Context, service.Role) (service.State, error) {
			return service.State{Installed: false}, nil
		}
		if err := restartRole(ctx, service.Agent, ops); !errors.Is(err, service.ErrNotInstalled) {
			t.Fatalf("err = %v, want ErrNotInstalled", err)
		}
		if _, err := os.Lstat(vmDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("vmDir created: %v", err)
		}
	})

	t.Run("start_precreates_active_dirs_only_and_preserves_non_linux", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		vmDir := filepath.Join(base, "vms")
		lastDir := filepath.Join(base, "old-vms")
		cacheDir := filepath.Join(base, "cache")
		logDir := filepath.Join(base, "logs")
		if err := saveLastVMDir(dataDir, lastDir); err != nil {
			t.Fatal(err)
		}
		started := false
		ops := startOps{
			allowed: func() error { return nil },
			status:  func(context.Context, service.Role) (service.State, error) { return service.State{Installed: true}, nil },
			loadAgent: func(string) (config.Agent, error) {
				return config.Agent{
					DataDir: dataDir,
					VMDir:   vmDir,
					Cache:   config.AgentCache{Tiers: []config.Tier{{Path: cacheDir}}},
					Log:     config.Log{File: filepath.Join(logDir, "agent.log")},
				}, nil
			},
			ensureDir: defaultStartOps().ensureDir,
			startSvc:  func(context.Context, service.Role) error { started = true; return nil },
			goos:      "linux",
		}
		if err := startRole(ctx, service.Agent, ops); err != nil || !started {
			t.Fatalf("startRole: err=%v started=%v", err, started)
		}
		for _, dir := range []string{dataDir, vmDir, cacheDir, logDir} {
			if st, err := os.Stat(dir); err != nil || !st.IsDir() {
				t.Errorf("expected active dir %s to exist: %v", dir, err)
			}
		}
		if _, err := os.Lstat(lastDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("historical last vm_dir %s was recreated: %v", lastDir, err)
		}

		// Non-Linux calls startSvc directly.
		nonLinuxStarted := false
		nonLinuxOps := startOps{
			allowed: func() error { t.Fatal("allowed called"); return nil },
			status: func(context.Context, service.Role) (service.State, error) {
				t.Fatal("status called")
				return service.State{}, nil
			},
			loadAgent: func(string) (config.Agent, error) { t.Fatal("loadAgent called"); return config.Agent{}, nil },
			ensureDir: func(string) error { t.Fatal("ensureDir called"); return nil },
			startSvc:  func(context.Context, service.Role) error { nonLinuxStarted = true; return nil },
			goos:      "darwin",
		}
		if err := startRole(ctx, service.Agent, nonLinuxOps); err != nil || !nonLinuxStarted {
			t.Fatalf("non-linux startRole: err=%v started=%v", err, nonLinuxStarted)
		}
	})

	t.Run("validate_all_before_creating_any_dir", func(t *testing.T) {
		base := t.TempDir()
		realTarget := filepath.Join(base, "real")
		if err := os.Mkdir(realTarget, 0o755); err != nil {
			t.Fatal(err)
		}
		sym := filepath.Join(base, "sym")
		if err := os.Symlink(realTarget, sym); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(base, "not-a-dir")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		cases := []struct {
			name string
			cfg  func(dataDir, vmDir, cacheDir, logDir string) config.Agent
			want string
		}{
			{
				name: "symlink_cache_tier",
				cfg: func(dataDir, vmDir, _, logDir string) config.Agent {
					return config.Agent{
						DataDir: dataDir,
						VMDir:   vmDir,
						Cache:   config.AgentCache{Tiers: []config.Tier{{Path: sym}}},
						Log:     config.Log{File: filepath.Join(logDir, "agent.log")},
					}
				},
				want: "symlink is not allowed",
			},
			{
				name: "file_log_parent",
				cfg: func(dataDir, vmDir, cacheDir, _ string) config.Agent {
					return config.Agent{
						DataDir: dataDir,
						VMDir:   vmDir,
						Cache:   config.AgentCache{Tiers: []config.Tier{{Path: cacheDir}}},
						Log:     config.Log{File: filepath.Join(file, "agent.log")},
					}
				},
				want: "not a directory",
			},
			{
				name: "system_cache_tier",
				cfg: func(dataDir, vmDir, _, logDir string) config.Agent {
					return config.Agent{
						DataDir: dataDir,
						VMDir:   vmDir,
						Cache:   config.AgentCache{Tiers: []config.Tier{{Path: "/var/cache"}}},
						Log:     config.Log{File: filepath.Join(logDir, "agent.log")},
					}
				},
				want: "system directory",
			},
			{
				name: "dotdot_through_missing_dir",
				cfg: func(dataDir, _, cacheDir, logDir string) config.Agent {
					return config.Agent{
						DataDir: dataDir,
						VMDir:   base + "/missing/../vms",
						Cache:   config.AgentCache{Tiers: []config.Tier{{Path: cacheDir}}},
						Log:     config.Log{File: filepath.Join(logDir, "agent.log")},
					}
				},
				want: "parent directory traversal",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				caseBase := t.TempDir()
				dataDir := filepath.Join(caseBase, "data")
				vmDir := filepath.Join(caseBase, "vms")
				cacheDir := filepath.Join(caseBase, "cache")
				logDir := filepath.Join(caseBase, "logs")
				cfg := tc.cfg(dataDir, vmDir, cacheDir, logDir)
				ensured := false
				ops := installOps{
					allowed:   func() error { return nil },
					loadAgent: func(string) (config.Agent, error) { return cfg, nil },
					ensureDir: func(string) error { ensured = true; return nil },
					installSvc: func(context.Context, service.Definition) error {
						t.Fatal("installSvc should not run")
						return nil
					},
					goos: "linux",
				}
				err := installRole(ctx, service.Agent, ops)
				if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
					t.Fatalf("err = %v, want %q", err, tc.want)
				}
				if ensured {
					t.Fatal("ensureDir ran despite validation failure")
				}
				for _, p := range []string{dataDir, vmDir, cacheDir, logDir} {
					if _, statErr := os.Lstat(p); !errors.Is(statErr, os.ErrNotExist) {
						t.Errorf("dir %s was created despite validation failure: %v", p, statErr)
					}
				}
			})
		}
	})

	t.Run("historical_vm_dir_reused_as_active_cache_tier_is_created", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		vmDir := filepath.Join(base, "vms")
		reused := filepath.Join(base, "reused-cache")
		if err := saveLastVMDir(dataDir, reused); err != nil {
			t.Fatal(err)
		}
		cfg := config.Agent{
			DataDir: dataDir,
			VMDir:   vmDir,
			Cache:   config.AgentCache{Tiers: []config.Tier{{Path: reused}}},
		}
		writable, active, err := agentServicePaths(cfg)
		if err != nil {
			t.Fatalf("agentServicePaths: %v", err)
		}
		wantW := []string{dataDir, vmDir, reused}
		if !reflect.DeepEqual(writable, wantW) {
			t.Fatalf("writable = %v, want %v", writable, wantW)
		}
		if !reflect.DeepEqual(active, wantW) {
			t.Fatalf("active = %v, want %v", active, wantW)
		}
	})

	t.Run("setup_and_join_preflight_reject_bad_paths_before_effects", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		cfg := config.Agent{
			Name:    "box",
			DataDir: dataDir,
			VMDir:   "/mnt",
			Cache:   config.AgentCache{Tiers: []config.Tier{{Path: filepath.Join(base, "cache")}}},
		}
		c := &cli{out: &strings.Builder{}, open: func() (*client.Client, error) {
			t.Fatal("setupAgent should not call server on invalid agent path")
			return nil, nil
		}}
		if err := c.setupAgent(ctx, cfg, api.Facts{}); err == nil || !strings.Contains(err.Error(), "system directory") {
			t.Fatalf("setupAgent err = %v, want system directory refusal", err)
		}
		if err := c.join(ctx, cfg, api.Facts{}, "rhj1.invalid"); err == nil || !strings.Contains(err.Error(), "system directory") {
			t.Fatalf("join err = %v, want system directory refusal", err)
		}
		if _, err := os.Lstat(dataDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("dataDir %s was created despite invalid vm_dir: %v", dataDir, err)
		}
	})
}

func TestRunWithManagedConnectsBeforePrepareAndLog(t *testing.T) {
	const usualLog = "/var/log/runherd/server.log"

	t.Run("managed_calls_runSvc_before_prepare_and_openLog", func(t *testing.T) {
		var steps []string
		ops := runOps{
			runSvc: func(ctx context.Context, r service.Role, fn func(context.Context) error) error {
				if r != service.Server {
					t.Fatalf("role = %q, want %q", r, service.Server)
				}
				steps = append(steps, "runSvc")
				return fn(ctx)
			},
			openLog: func(l config.Log) (*slog.Logger, error) {
				if l.File != usualLog {
					t.Fatalf("log file = %q, want %q", l.File, usualLog)
				}
				steps = append(steps, "openLog")
				return slog.New(slog.NewTextHandler(&strings.Builder{}, nil)), nil
			},
			logFile: func(service.Role) string { return usualLog },
		}
		err := runWith(t.Context(), service.Server, true, func() (config.Log, error) {
			steps = append(steps, "prepare")
			return config.Log{Level: "info"}, nil
		}, func(context.Context, *slog.Logger) error {
			steps = append(steps, "fn")
			return nil
		}, ops)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"runSvc", "prepare", "openLog", "fn"}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("steps = %v, want %v", steps, want)
		}
	})

	t.Run("managed_prepare_failure_logs_to_usual_and_returns_original", func(t *testing.T) {
		cfgErr := errors.New("bad server.yaml")
		var logBuf strings.Builder
		var steps []string
		ops := runOps{
			runSvc: func(ctx context.Context, _ service.Role, fn func(context.Context) error) error {
				steps = append(steps, "runSvc")
				return fn(ctx)
			},
			openLog: func(l config.Log) (*slog.Logger, error) {
				if l.File != usualLog {
					t.Fatalf("fallback log file = %q, want %q", l.File, usualLog)
				}
				steps = append(steps, "openLog")
				return slog.New(slog.NewTextHandler(&logBuf, nil)), nil
			},
			logFile: func(service.Role) string { return usualLog },
		}
		err := runWith(t.Context(), service.Server, true, func() (config.Log, error) {
			steps = append(steps, "prepare")
			return config.Log{}, cfgErr
		}, func(context.Context, *slog.Logger) error {
			t.Fatal("fn must not run when prepare fails")
			return nil
		}, ops)
		if !errors.Is(err, cfgErr) {
			t.Fatalf("err = %v, want %v", err, cfgErr)
		}
		if want := []string{"runSvc", "prepare", "openLog"}; !reflect.DeepEqual(steps, want) {
			t.Fatalf("steps = %v, want %v", steps, want)
		}
		if !strings.Contains(logBuf.String(), "bad server.yaml") {
			t.Fatalf("usual log missing config error: %q", logBuf.String())
		}
	})

	t.Run("managed_prepare_and_log_failure_preserves_both_errors", func(t *testing.T) {
		cfgErr := errors.New("bad server.yaml")
		logErr := errors.New("access denied")
		var steps []string
		ops := runOps{
			runSvc: func(ctx context.Context, _ service.Role, fn func(context.Context) error) error {
				steps = append(steps, "runSvc")
				return fn(ctx)
			},
			openLog: func(config.Log) (*slog.Logger, error) {
				steps = append(steps, "openLog")
				return nil, logErr
			},
			logFile: func(service.Role) string { return usualLog },
		}
		err := runWith(t.Context(), service.Server, true, func() (config.Log, error) {
			steps = append(steps, "prepare")
			return config.Log{}, cfgErr
		}, func(context.Context, *slog.Logger) error {
			t.Fatal("fn must not run when prepare fails")
			return nil
		}, ops)
		if !errors.Is(err, cfgErr) || !strings.Contains(err.Error(), usualLog) || !strings.Contains(err.Error(), "access denied") {
			t.Fatalf("err = %v, want both config and log errors with path", err)
		}
		if want := []string{"runSvc", "prepare", "openLog"}; !reflect.DeepEqual(steps, want) {
			t.Fatalf("steps = %v, want %v", steps, want)
		}
	})

	t.Run("managed_log_open_failure_happens_inside_runSvc_with_context", func(t *testing.T) {
		customErr := errors.New("custom missing")
		usualErr := errors.New("permission denied")
		var steps []string
		ops := runOps{
			runSvc: func(ctx context.Context, _ service.Role, fn func(context.Context) error) error {
				steps = append(steps, "runSvc")
				return fn(ctx)
			},
			openLog: func(l config.Log) (*slog.Logger, error) {
				steps = append(steps, "openLog:"+l.File)
				if l.File == usualLog {
					return nil, usualErr
				}
				return nil, customErr
			},
			logFile: func(service.Role) string { return usualLog },
		}
		err := runWith(t.Context(), service.Server, true, func() (config.Log, error) {
			steps = append(steps, "prepare")
			return config.Log{Level: "info", File: "/custom/server.log"}, nil
		}, func(context.Context, *slog.Logger) error {
			t.Fatal("fn must not run when log open fails")
			return nil
		}, ops)
		if !errors.Is(err, usualErr) || !strings.Contains(err.Error(), usualLog) || !strings.Contains(err.Error(), "/custom/server.log") || !strings.Contains(err.Error(), "custom missing") {
			t.Fatalf("err = %v, want wrapped usual and custom log errors", err)
		}
		want := []string{"runSvc", "prepare", "openLog:/custom/server.log", "openLog:" + usualLog}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("steps = %v, want %v", steps, want)
		}
	})

	t.Run("foreground_prepares_and_opens_log_before_runSvc", func(t *testing.T) {
		var steps []string
		ops := runOps{
			runSvc: func(ctx context.Context, _ service.Role, fn func(context.Context) error) error {
				steps = append(steps, "runSvc")
				return fn(ctx)
			},
			openLog: func(l config.Log) (*slog.Logger, error) {
				if l.File != "" {
					t.Fatalf("foreground log file = %q, want empty", l.File)
				}
				steps = append(steps, "openLog")
				return slog.New(slog.NewTextHandler(&strings.Builder{}, nil)), nil
			},
			logFile: func(service.Role) string { t.Fatal("logFile called in foreground"); return "" },
		}
		err := runWith(t.Context(), service.Server, false, func() (config.Log, error) {
			steps = append(steps, "prepare")
			return config.Log{Level: "info"}, nil
		}, func(context.Context, *slog.Logger) error {
			steps = append(steps, "fn")
			return nil
		}, ops)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"prepare", "openLog", "runSvc", "fn"}
		if !reflect.DeepEqual(steps, want) {
			t.Fatalf("steps = %v, want %v", steps, want)
		}

		// Foreground prepare failure returns immediately without runSvc or openLog.
		wantErr := errors.New("bad config")
		fgErr := runWith(t.Context(), service.Server, false, func() (config.Log, error) {
			return config.Log{}, wantErr
		}, func(context.Context, *slog.Logger) error {
			t.Fatal("fn called")
			return nil
		}, runOps{
			runSvc: func(context.Context, service.Role, func(context.Context) error) error {
				t.Fatal("runSvc called")
				return nil
			},
			openLog: func(config.Log) (*slog.Logger, error) { t.Fatal("openLog called"); return nil, nil },
			logFile: func(service.Role) string { t.Fatal("logFile called"); return "" },
		})
		if !errors.Is(fgErr, wantErr) {
			t.Fatalf("fgErr = %v, want %v", fgErr, wantErr)
		}
	})
}

func run(ctx context.Context, role service.Role, l config.Log, managed bool, fn func(context.Context, *slog.Logger) error) error {
	return runWith(ctx, role, managed, func() (config.Log, error) { return l, nil }, fn, defaultRunOps())
}
