package cli

import (
	"bytes"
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
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"runherd/internal/agent"
	"runherd/internal/api"
	"runherd/internal/client"
	"runherd/internal/config"
	"runherd/internal/github"
	"runherd/internal/host"
	"runherd/internal/logging"
	"runherd/internal/private"
	"runherd/internal/server"
	"runherd/internal/service"
)

// --- running

// asService marks a process that a service manager has started.
const asService = "service"

func (c *cli) serverCommand() *cobra.Command {
	var file string
	var managed bool
	cmd := command("server", "Run the server in the foreground", cobra.NoArgs, func(context.Context, []string) error {
		cfg, err := config.LoadServer(file)
		if err != nil {
			return refuse(service.Server, managed, err)
		}
		return run(service.Server, cfg.Log, managed, func(ctx context.Context, log *slog.Logger) error {
			s, err := server.New(ctx, cfg, log)
			if err != nil {
				return err
			}
			return s.Run(ctx)
		})
	})
	runFlags(cmd, service.Server, &file, &managed)
	return cmd
}

func (c *cli) agentCommand() *cobra.Command {
	var file, token string
	var managed bool
	cmd := command("agent", "Run this machine's agent in the foreground", cobra.NoArgs, func(context.Context, []string) error {
		cfg, err := config.LoadAgent(file)
		if err != nil {
			return refuse(service.Agent, managed, err)
		}
		return run(service.Agent, cfg.Log, managed, func(ctx context.Context, log *slog.Logger) error {
			if _, err := agent.OpenLink(cfg.DataDir); token != "" && errors.Is(err, agent.ErrNotJoined) {
				facts, err := host.Check(ctx, cfg)
				if err != nil {
					return err
				}
				token, err := c.secret(token)
				if err != nil {
					return err
				}
				if err := agent.Join(ctx, cfg.DataDir, token, cfg.Name, facts); err != nil {
					return err
				}
			}
			return host.Run(ctx, cfg, log)
		})
	})
	runFlags(cmd, service.Agent, &file, &managed)
	cmd.Flags().StringVar(&token, "join", "", "join a server with this token first, unless that has happened already; - reads it from the standard input")
	return cmd
}

// refuse ends a part whose configuration does not work. Nobody sees what a service
// prints on Windows, so it says why in its usual log.
func refuse(role service.Role, managed bool, err error) error {
	if !managed || service.LogFile(role) == "" {
		return err
	}
	return run(role, config.Log{Level: "info"}, managed, func(context.Context, *slog.Logger) error { return err })
}

func runFlags(cmd *cobra.Command, role service.Role, file *string, managed *bool) {
	cmd.Flags().StringVar(file, "config", config.DefaultFile(string(role)), "configuration file")
	cmd.Flags().BoolVar(managed, asService, false, "")
	_ = cmd.Flags().MarkHidden(asService)
}

func run(role service.Role, l config.Log, managed bool, fn func(context.Context, *slog.Logger) error) error {
	if managed && l.File == "" {
		l.File = service.LogFile(role)
	}
	log, err := logging.Open(l)
	if err != nil {
		return err
	}
	return service.Run(role, func(ctx context.Context) error {
		err := fn(ctx, log)
		if err != nil {
			log.Error("ended", "error", err)
		}
		if managed && (errors.Is(err, agent.ErrRemoved) || errors.Is(err, agent.ErrNotJoined)) {
			<-ctx.Done() // starting again would not help; joining restarts the service
			return nil
		}
		return err
	})
}

// define returns how a role runs in the background with its present settings.
func define(role service.Role) (service.Definition, error) {
	file := config.DefaultFile(string(role))
	d := service.Definition{Role: role, Args: []string{"--" + asService, "--config", file}}
	if role == service.Agent {
		_, err := config.LoadAgent(file)
		return d, err
	}
	cfg, err := config.LoadServer(file)
	if err != nil {
		return d, err
	}
	d.Files = append(cfg.Files(), file)
	for _, dir := range []string{cfg.DataDir, filepath.Dir(cfg.Audit.File), filepath.Dir(cfg.Log.File)} {
		if filepath.IsAbs(dir) && dir != config.DefaultDir(string(role)) {
			d.Writable = append(d.Writable, dir)
		}
	}
	return d, nil
}

// install makes a role run in the background from now on.
func install(ctx context.Context, role service.Role) error {
	d, err := define(role)
	if err != nil {
		return err
	}
	return service.Install(ctx, d)
}

func restart(ctx context.Context, role service.Role) error {
	d, err := define(role)
	if err != nil {
		return err
	}
	return service.Restart(ctx, d)
}

func remove(ctx context.Context, role service.Role) error {
	if err := service.Remove(ctx, role); err != nil || role == service.Server {
		return err
	}
	cfg, err := config.LoadAgent(config.DefaultFile(string(role)))
	if err == nil {
		err = host.Clean(ctx, cfg)
	}
	if err != nil {
		return fmt.Errorf("the service is gone, but something is left: %w", err)
	}
	return nil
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
			c.line("The %s %s.", r, done)
			return nil
		})
	}
	status := command("status", "Show which parts run on this machine", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		for _, r := range service.Roles {
			s, err := service.Status(ctx, r)
			switch {
			case err != nil:
				return err
			case !s.Installed:
				c.line("%s: not installed", r)
			default:
				c.line("%s: %s (log: %s)", r, s.Detail, service.Logs(r))
			}
		}
		return nil
	})
	return group("service", "The background services on this machine", status,
		do("install", "Run it in the background, now and after every start of the machine", "runs in the background", install),
		do("remove", "Stop it for good; its data stays", "is removed, its data stays", remove),
		do("start", "Start it", "runs", service.Start),
		do("stop", "Stop it until the next start of the machine", "is stopped", service.Stop),
		do("restart", "Restart it, for example after a change of its configuration", "runs again", restart))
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
	cmd := command("join TOKEN", "Add this machine to a server", cobra.ExactArgs(1), func(ctx context.Context, args []string) error {
		if err := service.Allowed(); err != nil {
			return err
		}
		cfg, err := s.config()
		if err != nil {
			return err
		}
		facts, err := host.Check(ctx, cfg)
		if err != nil {
			return fmt.Errorf("this machine cannot run virtual machines yet: %w", err)
		}
		token, err := c.secret(args[0])
		if err != nil {
			return err
		}
		if err := c.join(ctx, cfg, facts, token); err != nil {
			return err
		}
		c.line("Nothing else to do: it takes jobs as soon as it has the images. `runherd status` on the server shows it.")
		return nil
	})
	cmd.Long = "Adds this machine to a server and keeps it running in the background. `runherd machine add` on the\n" +
		"server prints the whole command. With - instead of the token, it is read from the standard input, where\n" +
		"other users of this machine cannot see it."
	s.flags(cmd)
	return cmd
}

func (c *cli) join(ctx context.Context, cfg config.Agent, facts api.Facts, token string) error {
	if err := agent.Join(ctx, cfg.DataDir, token, cfg.Name, facts); err != nil {
		return err
	}
	if err := install(ctx, service.Agent); err != nil {
		return err
	}
	c.line("This machine has joined as %s.", cfg.Name)
	if runtime.GOOS == "darwin" {
		c.line("If macOS asks whether runherd may find devices on your local network, allow it: that is how it reaches\nthe server and its virtual machines.")
	}
	return nil
}

// --- setup

func (c *cli) setupCommand() *cobra.Command {
	var s share
	var o github.ConnectOptions
	var serverOnly, noGitHub bool
	cmd := command("setup", "Set up everything on this machine in one go", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		if err := service.Allowed(); err != nil {
			return err
		}
		cfg, err := s.config()
		if err != nil {
			return err
		}
		if err := c.setupServer(ctx); err != nil {
			return err
		}
		if !serverOnly {
			facts, err := host.Check(ctx, cfg)
			if err == nil {
				err = c.setupAgent(ctx, cfg, facts)
			}
			if err != nil {
				c.line("This machine does not run jobs itself: %v", err)
				c.line("Run `runherd setup` again when that is solved, or add other machines with `runherd machine add`.\n")
			}
		}
		if !noGitHub {
			var apps []api.App
			if err := c.call(ctx, http.MethodGet, "apps", nil, &apps); err != nil {
				return err
			}
			if len(apps) == 0 {
				if err := c.connectGitHub(ctx, o); err != nil {
					return err
				}
			}
		}
		c.next(ctx)
		return nil
	})
	cmd.Long = "Runs the server on this machine, lets the machine run jobs as well, and connects GitHub. What is\n" +
		"done already is left alone, so it can be called again at any time."
	s.flags(cmd)
	connectFlags(cmd, &o)
	cmd.Flags().BoolVar(&serverOnly, "server-only", false, "do not run jobs on this machine")
	cmd.Flags().BoolVar(&noGitHub, "no-github", false, "do not connect GitHub now")
	return cmd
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
	var who api.WhoAmI
	if c.call(ctx, http.MethodGet, "whoami", nil, &who) == nil {
		c.line("The server runs already.")
		return nil
	}
	if err := install(ctx, service.Server); err != nil {
		return err
	}
	for deadline := time.Now().Add(30 * time.Second); ; {
		err := c.call(ctx, http.MethodGet, "whoami", nil, &who)
		if err == nil {
			c.line("The server runs.")
			return nil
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
	if l, err := agent.OpenLink(cfg.DataDir); err == nil {
		var m api.Machine
		if c.call(ctx, http.MethodGet, "machines/"+seg(l.AgentID()), nil, &m) == nil {
			c.line("This machine has joined already as %s.", m.Name)
			return install(ctx, service.Agent)
		}
	}
	var j api.CreateJoinResponse
	if err := c.call(ctx, http.MethodPost, "join", api.CreateJoinRequest{TTLSeconds: 600, Uses: 1}, &j); err != nil {
		return err
	}
	return c.join(ctx, cfg, facts, j.Join.Reveal())
}

// next tells what is left to do.
func (c *cli) next(ctx context.Context) {
	var o api.Overview
	var apps []api.App
	var sizes []api.Size
	for path, out := range map[string]any{"overview": &o, "apps": &apps, "sizes": &sizes} {
		if err := c.call(ctx, http.MethodGet, path, nil, out); err != nil {
			return
		}
	}
	if len(o.Machines) == 0 {
		c.line("\nNo machine runs jobs yet. `runherd machine add` shows how to add one.")
	}
	if len(apps) == 0 {
		c.line("\nNothing sends jobs yet. `runherd github connect` connects GitHub, `runherd gitlab config` GitLab.")
	}
	sizes = slices.DeleteFunc(sizes, func(s api.Size) bool { return s.Machines == 0 })
	if len(sizes) == 0 {
		return
	}
	if len(apps) > 0 {
		c.line("\nWrite one of these into a workflow of a connected repository:\n")
		for _, s := range sizes {
			c.line("    runs-on: %-24s # %s, %d CPUs, %d GiB", s.Name, s.Platform, s.Resources.CPU, s.Resources.MemoryMiB>>10)
		}
	}
	c.line("\nThe first image is being built now, so the first job waits a few minutes. `runherd status` shows")
	c.line("how it goes, and `runherd machine add` adds another machine.")
	if slices.ContainsFunc(sizes, func(s api.Size) bool { return s.Platform.OS == api.Windows }) {
		c.line("Windows jobs need an image that you make once; the documentation about images explains how.")
	}
}
