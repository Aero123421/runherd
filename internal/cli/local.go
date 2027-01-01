package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/Aero123421/runherd/internal/agent"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/client"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/github"
	"github.com/Aero123421/runherd/internal/host"
	"github.com/Aero123421/runherd/internal/logging"
	"github.com/Aero123421/runherd/internal/private"
	"github.com/Aero123421/runherd/internal/scheduler"
	"github.com/Aero123421/runherd/internal/server"
	"github.com/Aero123421/runherd/internal/service"
)

// --- running

// asService marks a process that a service manager has started.
const asService = "service"

func (c *cli) serverCommand() *cobra.Command {
	var file string
	var managed, recovery bool
	cmd := command("server", "Run the server in the foreground", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		var cfg config.Server
		return runWith(ctx, service.Server, managed, func() (config.Log, error) {
			var err error
			cfg, err = config.LoadServer(file)
			if err != nil {
				return config.Log{}, err
			}
			if recovery && managed {
				return config.Log{}, errors.New("--recovery is for foreground recovery only and cannot be used with --service")
			}
			if recovery {
				// The inventory and recovery instructions are the output of this command.
				var level slog.Level
				if level.UnmarshalText([]byte(cfg.Log.Level)) == nil && level > slog.LevelInfo {
					cfg.Log.Level = "info"
				}
			}
			return cfg.Log, nil
		}, func(ctx context.Context, log *slog.Logger) error {
			var (
				s   *server.Server
				err error
			)
			switch {
			case recovery:
				s, err = server.NewRecovery(ctx, cfg, log)
			case managed:
				s, err = server.NewManaged(ctx, cfg, log)
			default:
				s, err = server.New(ctx, cfg, log)
			}
			if err != nil {
				return err
			}
			return s.Run(ctx)
		}, defaultRunOps())
	})
	runFlags(cmd, service.Server, &file, &managed)
	cmd.Flags().BoolVar(&recovery, "recovery", false, "observe agent inventories without scheduling or removing VMs after a restore")
	return cmd
}

func (c *cli) agentCommand() *cobra.Command {
	var file, token string
	var managed bool
	var cmd *cobra.Command
	cmd = command("agent", "Run this machine's agent in the foreground", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		if token != "" && token != "-" {
			warnJoinTokenArg(cmd, "--join -")
		}
		var cfg config.Agent
		return runWith(ctx, service.Agent, managed, func() (config.Log, error) {
			var err error
			cfg, err = config.LoadAgent(file)
			if err != nil {
				return config.Log{}, err
			}
			return cfg.Log, nil
		}, func(ctx context.Context, log *slog.Logger) error {
			if _, err := agent.OpenLink(cfg.DataDir); token != "" && errors.Is(err, agent.ErrNotJoined) {
				facts, _, err := host.Check(ctx, cfg)
				if err != nil {
					return err
				}
				token, err := c.secret(ctx, token)
				if err != nil {
					return err
				}
				if err := agent.Join(ctx, cfg.DataDir, token, cfg.Name, facts); err != nil {
					return err
				}
			}
			if _, err := agent.OpenLink(cfg.DataDir); err == nil {
				vmDir, err := effectiveVMDir(cfg, log)
				if err != nil {
					return err
				}
				cfg.VMDir = vmDir
			}
			return host.Run(ctx, cfg, log)
		}, defaultRunOps())
	})
	runFlags(cmd, service.Agent, &file, &managed)
	cmd.Flags().StringVar(&token, "join", "", "join a server with this token first, unless that has happened already; prefer - to read it from the standard input (passing a token as an argument exposes it to other users)")
	return cmd
}

func warnJoinTokenArg(cmd *cobra.Command, preferred string) {
	if cmd == nil {
		return
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "warning: passing the join token as an argument exposes it to other users on this machine; use %s to read it from standard input\n", preferred)
}

func runFlags(cmd *cobra.Command, role service.Role, file *string, managed *bool) {
	cmd.Flags().StringVar(file, "config", config.DefaultFile(string(role)), "configuration file")
	cmd.Flags().BoolVar(managed, asService, false, "")
	_ = cmd.Flags().MarkHidden(asService)
}

type runOps struct {
	runSvc  func(context.Context, service.Role, func(context.Context) error) error
	openLog func(config.Log) (*slog.Logger, error)
	logFile func(service.Role) string
}

func defaultRunOps() runOps {
	return runOps{
		runSvc:  service.Run,
		openLog: logging.Open,
		logFile: service.LogFile,
	}
}

func openRunLog(l config.Log, usual string, openLog func(config.Log) (*slog.Logger, error)) (*slog.Logger, error) {
	l.File = cmp.Or(l.File, usual)
	log, err := openLog(l)
	if err != nil && l.File != usual { // no reason not to run at all
		bad := err
		badFile := l.File
		l.File = usual
		if log, err = openLog(l); err == nil {
			log.Error("log.file does not work, so the log is here", "error", bad)
		} else if usual != "" {
			return nil, fmt.Errorf("open service log %s (after %s failed: %v): %w", usual, badFile, bad, err)
		}
	}
	if err != nil && usual != "" {
		return nil, fmt.Errorf("open service log %s: %w", usual, err)
	}
	return log, err
}

// runWith connects to the service manager before loading configuration or
// opening logs when managed is true, so Windows SCM receives a prompt status
// report instead of timing out with error 1053 on startup failures.
func runWith(
	ctx context.Context,
	role service.Role,
	managed bool,
	prepare func() (config.Log, error),
	fn func(context.Context, *slog.Logger) error,
	ops runOps,
) error {
	usual := ""
	if managed {
		usual = ops.logFile(role)
	}
	runBody := func(ctx context.Context, log *slog.Logger) error {
		err := fn(ctx, log)
		if ctx.Err() != nil {
			return nil // it was told to end, perhaps before it had really begun
		}
		if err != nil {
			log.Error("ended", "error", err)
		}
		if managed && (errors.Is(err, agent.ErrRemoved) || errors.Is(err, agent.ErrNotJoined)) {
			<-ctx.Done() // starting again would not help; joining restarts the service
			return nil
		}
		return err
	}
	if !managed {
		l, err := prepare()
		if err != nil {
			return err
		}
		log, err := openRunLog(l, usual, ops.openLog)
		if err != nil {
			return err
		}
		return ops.runSvc(ctx, role, func(ctx context.Context) error {
			return runBody(ctx, log)
		})
	}
	return ops.runSvc(ctx, role, func(ctx context.Context) error {
		l, err := prepare()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if usual != "" {
				if log, logErr := ops.openLog(config.Log{Level: "info", File: usual}); logErr == nil {
					log.Error("ended", "error", err)
				} else if ctx.Err() == nil {
					return fmt.Errorf("%w (also could not open service log %s: %v)", err, usual, logErr)
				} else {
					return nil
				}
			}
			return err
		}
		log, err := openRunLog(l, usual, ops.openLog)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		return runBody(ctx, log)
	})
}

// agentServicePaths returns deduplicated absolute paths for a Linux agent
// service: writable contains every directory needed in ReadWritePaths
// (including any previously recorded vm_dir), and active contains only the
// currently configured directories that must exist before systemd starts the
// unit under ProtectSystem=strict.
func agentServicePaths(cfg config.Agent) (writable, active []string, err error) {
	last, err := readLastVMDir(cfg.DataDir)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot read previous vm_dir state: %w", err)
	}
	seenW, seenA := map[string]bool{}, map[string]bool{}
	add := func(dir string, isActive bool) error {
		clean := filepath.Clean(dir)
		if err := service.ValidateWritableDir(clean); err != nil {
			return err
		}
		if !seenW[clean] {
			seenW[clean] = true
			writable = append(writable, clean)
		}
		// Preserve traversal components for the same checks as private.Dir.
		if isActive && !seenA[dir] {
			seenA[dir] = true
			active = append(active, dir)
		}
		return nil
	}
	if err := add(cfg.DataDir, true); err != nil {
		return nil, nil, err
	}
	if err := add(cfg.VMDir, true); err != nil {
		return nil, nil, err
	}
	if last != "" {
		if err := add(last, false); err != nil {
			return nil, nil, err
		}
	}
	for _, t := range cfg.Cache.Tiers {
		if err := add(t.Path, true); err != nil {
			return nil, nil, err
		}
	}
	if cfg.Log.File != "" {
		logDir := filepath.Dir(cfg.Log.File)
		if err := add(logDir, true); err != nil {
			return nil, nil, fmt.Errorf("log.file %s: %w", cfg.Log.File, err)
		}
	}
	return writable, active, nil
}

func defineAgent(file string, cfg config.Agent, goos string) (service.Definition, []string, error) {
	d := service.Definition{Role: service.Agent, Args: []string{"--" + asService, "--config", file}}
	if err := validateServiceAgentPaths(file, cfg); err != nil {
		return d, nil, err
	}
	if goos == "linux" {
		writable, active, err := agentServicePaths(cfg)
		if err != nil {
			return d, nil, fmt.Errorf("%s: %w", file, err)
		}
		if err := validateAgentDirs(active); err != nil {
			return d, nil, fmt.Errorf("%s: %w", file, err)
		}
		d.Writable = writable
		d.GPU = len(cfg.GPUs) > 0
		return d, active, nil
	}
	return d, nil, nil
}

func preflightLinuxAgentService(file string, cfg config.Agent) error {
	_, _, err := defineAgent(file, cfg, "linux")
	return err
}

func prepareLinuxAgent(file string, loadAgent func(string) (config.Agent, error), ensureDir func(string) error) (service.Definition, error) {
	cfg, err := loadAgent(file)
	if err != nil {
		return service.Definition{}, err
	}
	d, active, err := defineAgent(file, cfg, "linux")
	if err != nil {
		return d, err
	}
	// systemd ignores absent ReadWritePaths entries when setting up the
	// mount namespace. Create them while their parents are still writable.
	for _, dir := range active {
		if err := ensureDir(dir); err != nil {
			return d, err
		}
	}
	return d, nil
}

// define returns how a role runs in the background with its present settings.
func define(role service.Role) (service.Definition, error) {
	file := config.DefaultFile(string(role))
	d := service.Definition{Role: role, Args: []string{"--" + asService, "--config", file}}
	if role == service.Agent {
		cfg, err := config.LoadAgent(file)
		if err != nil {
			return d, err
		}
		d, _, err = defineAgent(file, cfg, runtime.GOOS)
		return d, err
	}
	cfg, err := config.LoadServer(file)
	if err != nil {
		return d, err
	}
	d.Files = append(cfg.Files(), file)
	d.Writable = []string{cfg.DataDir}
	for _, f := range []string{cfg.Audit.File, cfg.Log.File} {
		if f != "" {
			d.Writable = append(d.Writable, filepath.Dir(f))
		}
	}
	for _, dir := range d.Writable {
		if !filepath.IsAbs(dir) {
			return d, fmt.Errorf("%s: data_dir, audit.file and log.file must be absolute paths for a service", file)
		}
	}
	return d, nil
}

type installOps struct {
	allowed     func() error
	define      func(service.Role) (service.Definition, error)
	loadServer  func(string) (config.Server, error)
	checkServer func(config.Server) error
	loadAgent   func(string) (config.Agent, error)
	ensureDir   func(string) error
	installSvc  func(context.Context, service.Definition) error
	goos        string
}

func defaultInstallOps() installOps {
	return installOps{
		allowed:     service.Allowed,
		define:      define,
		loadServer:  config.LoadServer,
		checkServer: server.CheckManagedState,
		loadAgent:   config.LoadAgent,
		ensureDir:   private.Dir,
		installSvc:  service.Install,
		goos:        runtime.GOOS,
	}
}

// install makes a role run in the background from now on.
func install(ctx context.Context, role service.Role) error {
	return installRole(ctx, role, defaultInstallOps())
}

func installRole(ctx context.Context, role service.Role, ops installOps) error {
	if err := ops.allowed(); err != nil {
		return err
	}
	if role == service.Agent && ops.goos == "linux" {
		d, err := prepareLinuxAgent(config.DefaultFile(string(service.Agent)), ops.loadAgent, ops.ensureDir)
		if err != nil {
			return err
		}
		return ops.installSvc(ctx, d)
	}
	d, err := ops.define(role)
	if err != nil {
		return err
	}
	if role == service.Server {
		cfg, err := ops.loadServer(config.DefaultFile(string(service.Server)))
		if err != nil {
			return err
		}
		if err := ops.checkServer(cfg); err != nil {
			return err
		}
	}
	return ops.installSvc(ctx, d)
}

type startOps struct {
	allowed    func() error
	status     func(context.Context, service.Role) (service.State, error)
	define     func(service.Role) (service.Definition, error)
	loadAgent  func(string) (config.Agent, error)
	ensureDir  func(string) error
	startSvc   func(context.Context, service.Role) error
	restartSvc func(context.Context, service.Definition) error
	goos       string
}

func defaultStartOps() startOps {
	return startOps{
		allowed:    service.Allowed,
		status:     service.Status,
		define:     define,
		loadAgent:  config.LoadAgent,
		ensureDir:  private.Dir,
		startSvc:   service.Start,
		restartSvc: service.Restart,
		goos:       runtime.GOOS,
	}
}

func (ops startOps) installedAgent(ctx context.Context) (service.Definition, error) {
	if err := ops.allowed(); err != nil {
		return service.Definition{}, err
	}
	st, err := ops.status(ctx, service.Agent)
	if err != nil {
		return service.Definition{}, err
	}
	if !st.Installed {
		return service.Definition{}, service.ErrNotInstalled
	}
	return prepareLinuxAgent(config.DefaultFile(string(service.Agent)), ops.loadAgent, ops.ensureDir)
}

func restart(ctx context.Context, role service.Role) error {
	return restartRole(ctx, role, defaultStartOps())
}

func restartRole(ctx context.Context, role service.Role, ops startOps) error {
	var d service.Definition
	var err error
	if role == service.Agent && ops.goos == "linux" {
		d, err = ops.installedAgent(ctx)
	} else {
		d, err = ops.define(role)
	}
	if err != nil {
		return err
	}
	return ops.restartSvc(ctx, d)
}

func start(ctx context.Context, role service.Role) error {
	return startRole(ctx, role, defaultStartOps())
}

func startRole(ctx context.Context, role service.Role, ops startOps) error {
	if role == service.Agent && ops.goos == "linux" {
		if _, err := ops.installedAgent(ctx); err != nil {
			return err
		}
	}
	return ops.startSvc(ctx, role)
}

// checkTimeout bounds read-only status/doctor/post-join HTTP calls so a hung
// server cannot stall the CLI indefinitely.
var checkTimeout = 15 * time.Second

func withCheckTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, checkTimeout)
}

type serviceOps struct {
	status     func(context.Context, service.Role) (service.State, error)
	stop       func(context.Context, service.Role) error
	remove     func(context.Context, service.Role) error
	loadAgent  func(string) (config.Agent, error)
	cleanAgent func(context.Context, config.Agent, bool) (int, error)
}

func defaultServiceOps() serviceOps {
	return serviceOps{
		status:     service.Status,
		stop:       service.Stop,
		remove:     service.Remove,
		loadAgent:  config.LoadAgent,
		cleanAgent: host.Clean,
	}
}

func (c *cli) stopRole(ctx context.Context, role service.Role, ops serviceOps) error {
	if err := ops.stop(ctx, role); err != nil || role == service.Server {
		return err
	}
	return c.cleanAgent(ctx, role, false, ops)
}

// removeRole stops an agent, cleans its virtual machines (and network), and
// only then removes the service registration so failures remain retryable.
func (c *cli) removeRole(ctx context.Context, role service.Role, ops serviceOps) error {
	if role == service.Server {
		return ops.remove(ctx, role)
	}
	st, err := ops.status(ctx, role)
	if err != nil {
		return err
	}
	if !st.Installed {
		return service.ErrNotInstalled
	}
	if err := ops.stop(ctx, role); err != nil {
		return err
	}
	if err := c.cleanAgent(ctx, role, true, ops); err != nil {
		return err
	}
	return ops.remove(ctx, role)
}

func (c *cli) cleanAgent(ctx context.Context, role service.Role, forGood bool, ops serviceOps) error {
	cfg, err := ops.loadAgent(config.DefaultFile(string(role)))
	if err != nil {
		return fmt.Errorf("the agent does not run any more, but its virtual machines may: %w", err)
	}
	ran, err := cleanAgentVMDirs(ctx, cfg, forGood, ops.cleanAgent)
	if ran > 0 {
		c.note("%s ended.", count(ran, "virtual machine", "virtual machines"))
	}
	if err != nil {
		// Whoever stopped this command has to hear of it as well.
		return fmt.Errorf("the agent does not run any more, but something of it is left: %w", err)
	}
	return nil
}

// serviceLogs returns how to view the log for role, preferring a configured
// log.file over the platform default.
func serviceLogs(r service.Role) string {
	return serviceLogsFor(r, configuredLogFile(r))
}

func serviceLogsFor(r service.Role, file string) string {
	if file == "" || file == service.LogFile(r) {
		return service.Logs(r)
	}
	if runtime.GOOS == "windows" {
		return "Get-Content -Encoding UTF8 -Wait -Tail 50 '" + strings.ReplaceAll(file, "'", "''") + "'"
	}
	return fmt.Sprintf("tail -f %q", file)
}

func configuredLogFile(r service.Role) string {
	file := config.DefaultFile(string(r))
	switch r {
	case service.Server:
		if cfg, err := config.LoadServer(file); err == nil {
			return cfg.Log.File
		}
	case service.Agent:
		if cfg, err := config.LoadAgent(file); err == nil {
			return cfg.Log.File
		}
	}
	return ""
}

// answers asks the server on this machine whether it works. One that stands by
// says client.ErrStandby.
func answers(ctx context.Context) error {
	checkCtx, cancel := withCheckTimeout(ctx)
	defer cancel()
	return client.Local(filepath.Join(client.ServerDir(), client.SocketName)).Do(checkCtx, http.MethodGet, "whoami", nil, nil)
}

func (c *cli) serviceCommand() *cobra.Command {
	role := func(args []string) (service.Role, error) {
		if r := service.Role(args[0]); r == service.Server || r == service.Agent {
			return r, nil
		}
		return "", fmt.Errorf("%q is neither server nor agent", args[0])
	}
	do := func(name, short, done string, fn func(context.Context, service.Role) error) *cobra.Command {
		return command(name+" server|agent", short, cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
			r, err := role(args)
			if err != nil {
				return err
			}
			if err := fn(ctx, r); err != nil {
				return err
			}
			return c.print(struct {
				Role   service.Role `json:"role"`
				Action string       `json:"action"`
				OK     bool         `json:"ok"`
			}{r, name, true}, func() {
				c.line("The %s %s.", r, done)
			})
		})
	}
	type serviceStatus struct {
		Role      service.Role `json:"role"`
		Installed bool         `json:"installed"`
		Running   bool         `json:"running"`
		Detail    string       `json:"detail,omitempty"`
		Standby   bool         `json:"standby,omitempty"`
		Log       string       `json:"log,omitempty"`
	}
	status := command("status", "Show which parts run on this machine", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		entries := make([]serviceStatus, 0, len(service.Roles))
		for _, r := range service.Roles {
			s, err := service.Status(ctx, r)
			if err != nil {
				return err
			}
			e := serviceStatus{Role: r, Installed: s.Installed, Running: s.Running, Detail: s.Detail}
			if s.Installed {
				if r == service.Server && errors.Is(answers(ctx), client.ErrStandby) {
					e.Standby = true
					if summary, ok := standbyLeaderSummary(ctx); ok {
						e.Detail += ", stands by (" + summary + ")"
					} else {
						e.Detail += ", stands by because another server leads"
					}
				}
				e.Log = serviceLogs(r)
			}
			entries = append(entries, e)
		}
		return c.print(entries, func() {
			for _, e := range entries {
				if !e.Installed {
					c.line("%s: not installed", e.Role)
					continue
				}
				c.line("%s: %s (log: %s)", e.Role, e.Detail, e.Log)
			}
		})
	})
	ops := defaultServiceOps()
	return group("service", "The background services on this machine", status,
		do("install", "Run it in the background, now and after every start of the machine", "runs in the background", install),
		do("remove", "Stop it for good; its data stays, but an agent's jobs end", "is removed, its data stays", func(ctx context.Context, r service.Role) error {
			return c.removeRole(ctx, r, ops)
		}),
		do("start", "Start it", "runs", start),
		do("stop", "Stop it until the next start of the machine; an agent's jobs end", "is stopped", func(ctx context.Context, r service.Role) error {
			return c.stopRole(ctx, r, ops)
		}),
		do("restart", "Restart it, for example after a change of its configuration; jobs go on", "runs again", restart))
}

// --- joining

// share is how much a machine gives. It ends up in agent.yaml.
type share struct {
	name, hours, memory string
	cpu                 int
	shared              bool
}

func (s *share) flags(cmd *cobra.Command) {
	cmd.Flags().StringVar(&s.name, "name", "", "name of this machine (default: its host name)")
	cmd.Flags().BoolVar(&s.shared, "shared", false, "only take jobs while nobody uses this machine")
	cmd.Flags().StringVar(&s.hours, "hours", "", `only take jobs at these times, such as "mon-fri 19:00-08:00"`)
	cmd.Flags().IntVar(&s.cpu, "cpu", 0, "use at most this many CPUs")
	cmd.Flags().StringVar(&s.memory, "memory", "", "use at most this much memory, such as 16GiB")
}

// config writes the options to agent.yaml, if there are any, and reads the file.
func (s *share) config() (config.Agent, error) {
	file := config.DefaultFile(string(service.Agent))
	if *s == (share{}) {
		return config.LoadAgent(file)
	}
	a := config.Agent{Name: s.name, Limits: config.Limits{CPU: s.cpu}}
	if s.shared {
		a.Mode = "shared"
	}
	var err error
	if a.Hours, err = config.ParseHours(s.hours); err != nil {
		return a, err
	}
	if s.memory != "" {
		if a.Limits.Memory, err = config.ParseBytes(s.memory); err != nil {
			return a, err
		}
	}
	text, err := yaml.Marshal(a)
	if err != nil {
		return a, err
	}
	if err := a.Finish(); err != nil {
		return a, err
	}
	have, err := os.ReadFile(file)
	switch {
	case err == nil && bytes.Equal(have, text):
		return a, nil // the same command as before, which has failed for another reason
	case err == nil:
		return a, fmt.Errorf("%s exists already, make your changes there and leave out the options", file)
	case !errors.Is(err, fs.ErrNotExist):
		return a, err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return a, err
	}
	return a, private.Write(file, text)
}

func (c *cli) joinCommand() *cobra.Command {
	var s share
	var check bool
	var cmd *cobra.Command
	cmd = command("join [TOKEN]", "Add this machine to a server", cobra.MaximumNArgs(1), func(ctx context.Context, args []string) error {
		if check {
			if len(args) > 0 {
				return errors.New("--check does not take a token; omit TOKEN")
			}
			return c.runJoinPreflight(ctx, s, c.defaultPreflightDeps(&s))
		}
		if len(args) != 1 {
			return errors.New("accepts 1 arg(s), received 0")
		}
		if args[0] != "-" {
			warnJoinTokenArg(cmd, "`runherd join -`")
		}
		if err := service.Allowed(); err != nil {
			return err
		}
		cfg, err := s.config()
		if err != nil {
			return err
		}
		if runtime.GOOS == "linux" {
			if err := preflightLinuxAgentService(config.DefaultFile(string(service.Agent)), cfg); err != nil {
				return err
			}
		}
		facts, most, err := host.Check(ctx, cfg)
		if err != nil {
			env := currentPreflightEnv()
			return formatErrorWithHintsWrapped("this machine cannot run virtual machines yet", err, hintsForError(err, env))
		}
		token, err := c.secret(ctx, args[0])
		if err != nil {
			return err
		}
		if err := c.join(ctx, cfg, facts, token); err != nil {
			return err
		}
		var offerOK bool
		var fit, others []api.Size
		if c.json {
			offerOK, fit, others = c.loadOfferSizes(ctx, cfg, facts, most)
		} else {
			offerOK = c.offer(ctx, cfg, facts, most)
		}
		return c.print(struct {
			Name   string     `json:"name"`
			Joined bool       `json:"joined"`
			Fit    []api.Size `json:"fit,omitempty"`
			Others []api.Size `json:"others,omitempty"`
		}{Name: cfg.Name, Joined: true, Fit: fit, Others: others}, func() {
			if offerOK {
				c.line("\nNothing else to do: it takes jobs as soon as it has the images. `runherd status` on the server shows it.")
			}
		})
	})
	cmd.Long = "Adds this machine to a server and keeps it running in the background. `runherd machine add` on the\n" +
		"server prints the command. Prefer - instead of the token so it is read from the standard input, where\n" +
		"other users of this machine cannot see it in process listings.\n\n" +
		"With --check, checks virtualization dependencies, disk and memory without changing this machine or\n" +
		"requiring a join token."
	s.flags(cmd)
	cmd.Flags().BoolVar(&check, "check", false, "check prerequisites without changing this machine or requiring a token")
	return cmd
}

func (c *cli) join(ctx context.Context, cfg config.Agent, facts api.Facts, token string) error {
	if runtime.GOOS == "linux" {
		if err := preflightLinuxAgentService(config.DefaultFile(string(service.Agent)), cfg); err != nil {
			return err
		}
	}
	if err := agent.Join(ctx, cfg.DataDir, token, cfg.Name, facts); err != nil {
		return err
	}
	if err := install(ctx, service.Agent); err != nil {
		return err
	}
	c.note("This machine has joined as %s.", cfg.Name)
	if runtime.GOOS == "darwin" {
		c.note("If macOS asks whether runherd may find devices on your local network, allow it: that is how it reaches\nthe server and its virtual machines.")
	}
	return nil
}

// --- setup

type setupDeps struct {
	localAdmin    func() *client.Client
	allowed       func() error
	loadAgent     func() (config.Agent, error)
	setupServer   func(context.Context) error
	checkHost     func(context.Context, config.Agent) (api.Facts, api.Resources, error)
	setupAgent    func(context.Context, config.Agent, api.Facts) error
	loadOffer     func(context.Context, config.Agent, api.Facts, api.Resources) (bool, []api.Size, []api.Size)
	connectGitHub func(context.Context, github.ConnectOptions) (api.App, error)
}

type setupResult struct {
	Server       string     `json:"server"`
	Standby      bool       `json:"standby,omitempty"`
	Agent        string     `json:"agent,omitempty"`
	AgentProblem string     `json:"agent_problem,omitempty"`
	AgentHints   []string   `json:"agent_hints,omitempty"`
	GitHub       *api.App   `json:"github,omitempty"`
	Fit          []api.Size `json:"fit,omitempty"`
	Others       []api.Size `json:"others,omitempty"`
}

func (c *cli) defaultSetupDeps(s *share) setupDeps {
	return setupDeps{
		localAdmin:    func() *client.Client { return client.Local(filepath.Join(client.ServerDir(), client.SocketName)) },
		allowed:       service.Allowed,
		loadAgent:     s.config,
		setupServer:   c.setupServer,
		checkHost:     host.Check,
		setupAgent:    c.setupAgent,
		loadOffer:     c.loadOfferSizes,
		connectGitHub: c.connectGitHubApp,
	}
}

func (c *cli) setupCommand() *cobra.Command {
	var s share
	var o github.ConnectOptions
	var serverOnly, noGitHub, check bool
	cmd := command("setup", "Set up everything on this machine in one go", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		if check {
			return c.runSetupPreflight(ctx, s, serverOnly, c.defaultPreflightDeps(&s))
		}
		return c.runSetup(ctx, s, o, serverOnly, noGitHub, c.defaultSetupDeps(&s))
	})
	cmd.Long = "Runs the server on this machine, lets the machine run jobs as well, and connects GitHub. What is\n" +
		"done already is left alone, so it can be called again at any time.\n\n" +
		"With --check, checks prerequisites (virtualization, disk and memory) without changing this machine\n" +
		"or contacting GitHub. Combine with --server-only to skip runner virtualization checks."
	s.flags(cmd)
	connectFlags(cmd, &o)
	cmd.Flags().BoolVar(&serverOnly, "server-only", false, "do not run jobs on this machine")
	cmd.Flags().BoolVar(&noGitHub, "no-github", false, "do not connect GitHub now")
	cmd.Flags().BoolVar(&check, "check", false, "check prerequisites without changing this machine or contacting GitHub")
	return cmd
}

func (c *cli) runSetup(ctx context.Context, s share, o github.ConnectOptions, serverOnly, noGitHub bool, deps setupDeps) error {
	if serverOnly && s != (share{}) {
		return errors.New("--name, --shared, --hours, --cpu and --memory cannot be used with --server-only")
	}
	if err := deps.allowed(); err != nil {
		return err
	}
	var cfg config.Agent
	if !serverOnly {
		var err error
		cfg, err = deps.loadAgent()
		if err != nil {
			return err
		}
	}
	if err := deps.setupServer(ctx); errors.Is(err, client.ErrStandby) {
		return c.print(setupResult{Server: "standby", Standby: true}, func() {
			c.line(standsBy)
			if deps.localAdmin != nil {
				c.printStandbyLeaderHint(ctx, deps.localAdmin())
			}
			if serverOnly {
				c.line("On the one that leads, `runherd machine add` adds machines, and `runherd github connect` connects GitHub.")
			} else {
				c.line("To co-locate an agent on this standby host: run `runherd machine add` on the leader, then run `runherd join -` here (and `runherd github connect` on the leader if needed).")
			}
		})
	} else if err != nil {
		return err
	}
	res := setupResult{Server: "running"}
	offerOK := true
	var printOffer func() bool
	if !serverOnly {
		facts, most, err := deps.checkHost(ctx, cfg)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			hints := hintsForError(err, currentPreflightEnv())
			res.AgentProblem = err.Error()
			res.AgentHints = hints
			c.note("This machine does not run jobs itself: %v", err)
			for _, h := range hints {
				c.note("  hint: %s", h)
			}
			c.note("Run `runherd setup --check` to check all prerequisites, run `runherd setup` again when that is solved, or add other machines with `runherd machine add`.")
		} else {
			if err := deps.setupAgent(ctx, cfg, facts); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return err
			}
			res.Agent = cfg.Name
			if c.json {
				offerOK, res.Fit, res.Others = deps.loadOffer(ctx, cfg, facts, most)
			} else {
				printOffer = func() bool {
					ok, fit, others := deps.loadOffer(ctx, cfg, facts, most)
					c.printOffer(fit, others)
					return ok
				}
			}
		}
	}
	if !noGitHub {
		var apps []api.App
		if err := c.call(ctx, http.MethodGet, "apps", nil, &apps); err != nil {
			return err
		}
		if len(apps) == 0 {
			if !c.json {
				c.line("")
			}
			a, err := deps.connectGitHub(ctx, o)
			if err != nil {
				c.note("GitHub is not connected yet. `runherd github connect` does that later.")
				return err
			}
			res.GitHub = &a
			c.note("GitHub is connected as %s.", a.Name)
		}
	}
	if printOffer != nil {
		offerOK = printOffer()
	}
	return c.print(res, func() {
		if offerOK {
			c.next(ctx)
		}
	})
}

func (c *cli) setupServer(ctx context.Context) error {
	cfg, err := config.LoadServer(config.DefaultFile(string(service.Server)))
	if err != nil {
		return err
	}
	// From here on every command goes to this server, whatever else this person
	// is signed in to.
	c.open = func() (*client.Client, error) {
		return client.Local(filepath.Join(cfg.DataDir, client.SocketName)), nil
	}
	ask := func() error { return c.call(ctx, http.MethodGet, "whoami", nil, nil) }
	if err := ask(); err == nil {
		c.note("The server runs already.")
		return nil
	} else if errors.Is(err, client.ErrStandby) {
		return err
	}
	if cfg.Database == "" {
		st, err := service.Status(ctx, service.Server)
		if err != nil {
			return err
		}
		if !st.Installed {
			d, err := define(service.Server)
			if err != nil {
				return err
			}
			resolveOwner := func() (*server.SetupOwner, error) {
				uid, gid, name, allowAdopt, ok, err := service.ServerSetupOwner(ctx, d)
				if err != nil || !ok {
					return nil, err
				}
				return &server.SetupOwner{
					UID:                uid,
					GID:                gid,
					User:               name,
					AllowAdoptExisting: allowAdopt,
				}, nil
			}
			if err := server.PrepareSetupFor(ctx, cfg, resolveOwner); err != nil {
				return err
			}
		}
	}
	if err := install(ctx, service.Server); err != nil {
		return err
	}
	for deadline := time.Now().Add(30 * time.Second); ; {
		err := ask()
		if err == nil {
			c.note("The server runs.")
			return nil
		}
		if errors.Is(err, client.ErrStandby) {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the server does not answer, look at `%s`: %w", service.Logs(service.Server), err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (c *cli) setupAgent(ctx context.Context, cfg config.Agent, facts api.Facts) error {
	l, err := agent.OpenLink(cfg.DataDir)
	if err == nil {
		var m api.Machine
		checkCtx, cancel := withCheckTimeout(ctx)
		err := c.call(checkCtx, http.MethodGet, "machines/"+seg(l.AgentID()), nil, &m)
		cancel()
		if err != nil {
			return fmt.Errorf("this machine is already joined (agent %s), but this server could not confirm it: %w; "+
				"leaving its enrollment unchanged (to join this server instead, remove %s or use `runherd join -`)",
				l.AgentID(), err, filepath.Join(cfg.DataDir, "identity.json"))
		}
		c.note("This machine has joined already as %s.", m.Name)
		return install(ctx, service.Agent)
	}
	if !errors.Is(err, agent.ErrNotJoined) {
		return fmt.Errorf("could not read the existing enrollment in %s: %w", cfg.DataDir, err)
	}
	if runtime.GOOS == "linux" {
		if err := preflightLinuxAgentService(config.DefaultFile(string(service.Agent)), cfg); err != nil {
			return err
		}
	}
	var j api.CreateJoinResponse
	if err := c.call(ctx, http.MethodPost, "join", api.CreateJoinRequest{TTLSeconds: 600, Uses: 1}, &j); err != nil {
		return err
	}
	return c.join(ctx, cfg, facts, j.Join.Reveal())
}

// loadOfferSizes returns which sizes this machine can run and which do not fit.
func (c *cli) loadOfferSizes(ctx context.Context, cfg config.Agent, facts api.Facts, most api.Resources) (ok bool, fit, others []api.Size) {
	l, err := agent.OpenLink(cfg.DataDir)
	if err != nil {
		return true, nil, nil // `runherd size list` tells it as well
	}
	fit, others, err = fitting(ctx, l, facts, most)
	if err != nil {
		return true, nil, nil
	}
	return len(fit) > 0, fit, others
}

func (c *cli) printOffer(fit, others []api.Size) {
	if len(fit) > 0 {
		c.line("\nThis machine can run jobs of these sizes. A workflow asks for one of them like this:\n")
		for _, s := range fit {
			c.line("    runs-on: %-26s # %s, %d CPUs, %s", s.Name, s.Platform, s.Resources.CPU, api.GiB(s.Resources.MemoryMiB))
		}
	}
	if len(others) > 0 {
		if len(fit) > 0 {
			c.line("\nThese do not fit on it:\n")
		} else {
			c.line("\nIt gets no jobs, because no size fits on it. Give it more of what is missing, or add a smaller size to `sizes`\n" +
				"in the server's server.yaml. `runherd doctor` shows whether that is enough.\n")
		}
		for _, s := range others {
			c.line("    %-26s it %s", s.Name, s.Problem)
		}
	}
	if slices.ContainsFunc(fit, func(s api.Size) bool { return s.Platform.OS == api.Windows }) {
		c.line("\nWindows jobs need an image that you make once. The documentation about images explains how.")
	}
}

// offer tells which sizes this machine can run, as lines for a workflow, and what is
// in the way of the others. It returns false if none fits.
func (c *cli) offer(ctx context.Context, cfg config.Agent, facts api.Facts, most api.Resources) bool {
	ok, fit, others := c.loadOfferSizes(ctx, cfg, facts, most)
	c.printOffer(fit, others)
	return ok
}

// fitting asks the server for its sizes and returns those that this machine can run
// and, with the reason, those that do not fit on it.
func fitting(ctx context.Context, l *agent.Link, facts api.Facts, most api.Resources) (fit, others []api.Size, err error) {
	checkCtx, cancel := withCheckTimeout(ctx)
	defer cancel()
	var who api.WhoAmI
	if _, err := l.Do(checkCtx, http.MethodGet, "/agent/v1/whoami", nil, &who); err != nil {
		return nil, nil, err
	}
	most.DiskGiB = max(most.DiskGiB, who.Room.DiskGiB) // only the agent knows what its cache would give back
	fit, others = split(facts, most, who.Sizes, who.GPUs)
	return fit, others, nil
}

// split leaves out sizes for other systems, unless there are only such.
func split(facts api.Facts, most api.Resources, sizes []api.Size, gpus map[string]int) (fit, others []api.Size) {
	m := &scheduler.Machine{Room: most, GPUs: gpus}
	for _, b := range facts.Backends {
		for _, p := range b.Guests {
			m.Guests = append(m.Guests, scheduler.Guest{Platform: p})
		}
	}
	var foreign []api.Size
	for _, s := range sizes {
		never, why := scheduler.Impossible(time.Now(), []*scheduler.Machine{m}, scheduler.Request{Platform: s.Platform, Resources: s.Resources, GPU: s.GPU})
		if !never {
			fit = append(fit, s)
			continue
		}
		s.Problem = why[0].Reason
		if slices.ContainsFunc(m.Guests, func(g scheduler.Guest) bool { return g.Platform == s.Platform }) {
			others = append(others, s)
		} else {
			foreign = append(foreign, s)
		}
	}
	if len(fit)+len(others) == 0 {
		others = foreign
	}
	return fit, others
}

// next tells what is left to do.
func (c *cli) next(ctx context.Context) {
	checkCtx, cancel := withCheckTimeout(ctx)
	defer cancel()
	var o api.Overview
	var apps []api.App
	for path, out := range map[string]any{"overview": &o, "apps": &apps} {
		if err := c.call(checkCtx, http.MethodGet, path, nil, out); err != nil {
			return
		}
	}
	if len(apps) == 0 {
		c.line("\nNothing sends jobs yet. `runherd github connect` connects GitHub, `runherd gitlab config` GitLab.")
	}
	if len(o.Machines) == 0 {
		c.line("\nNo machine runs jobs yet. `runherd machine add` shows how to add one.")
		return
	}
	c.line("\nThe first image is being built now, so the first job waits a few minutes. `runherd status` shows")
	c.line("how it goes, and `runherd machine add` adds another machine.")
}
