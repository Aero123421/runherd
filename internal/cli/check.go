package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/Aero123421/runherd/internal/agent"
	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/client"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/host"
	"github.com/Aero123421/runherd/internal/hostinfo"
	"github.com/Aero123421/runherd/internal/service"
)

func (c *cli) configCommand() *cobra.Command {
	load := func(what, file string) (any, error) {
		file = cmp.Or(file, config.DefaultFile(what))
		switch service.Role(what) {
		case service.Server:
			return config.LoadServer(file)
		case service.Agent:
			return config.LoadAgent(file)
		}
		return nil, fmt.Errorf("%q is neither server nor agent", what)
	}
	var file string
	check := command("check server|agent", "Look for mistakes in a configuration file", cobra.ExactArgs(1), func(_ context.Context, args []string) error {
		if _, err := load(args[0], file); err != nil {
			return err
		}
		path := cmp.Or(file, config.DefaultFile(args[0]))
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			c.line("There is no %s, so the defaults apply.", path)
			return nil
		}
		c.line("%s is fine.", path)
		return nil
	})
	all := command("show server|agent", "Print effective options with database and proxy credentials hidden", cobra.ExactArgs(1), func(_ context.Context, args []string) error {
		v, err := load(args[0], file)
		if err != nil {
			return err
		}
		switch cfg := v.(type) {
		case config.Server:
			cfg.Database = displayURL(cfg.Database)
			cfg.Proxy = displayURL(cfg.Proxy)
			cfg.Network.Proxy = displayURL(cfg.Network.Proxy)
			v = cfg
		case config.Agent:
			cfg.Proxy = displayURL(cfg.Proxy)
			v = cfg
		}
		text, err := yaml.Marshal(v)
		if err != nil {
			return err
		}
		_, err = c.out.Write(text)
		return err
	})
	for _, cmd := range []*cobra.Command{check, all} {
		cmd.Flags().StringVar(&file, "file", "", "a file somewhere else")
	}
	return group("config", "The configuration files on this machine", check, all)
}

// A database URL may contain credentials both before the host and in the query.
// Do not echo an address we cannot parse.
func displayURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "[redacted]"
	}
	if u.User != nil {
		u.User = url.User("redacted")
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "[redacted]"
	}
	for k := range q {
		switch strings.ToLower(k) {
		case "user", "password", "sslpassword":
			q.Set(k, "redacted")
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

type doctorDeps struct {
	allowed         func() error
	status          func(context.Context, service.Role) (service.State, error)
	define          func(service.Role) (service.Definition, error)
	checkService    func(context.Context, service.Definition) error
	answers         func(context.Context) error
	agentConfigFile string
	agentDefaultDir string
	loadAgent       func(string) (config.Agent, error)
	checkHost       func(context.Context, config.Agent) (api.Facts, api.Resources, error)
	space           func(string) (hostinfo.Disk, error)
	openLink        func(string) (*agent.Link, error)
	fitting         func(context.Context, *agent.Link, api.Facts, api.Resources) ([]api.Size, []api.Size, error)
	serviceLogs     func(service.Role) string
}

func defaultDoctorDeps() doctorDeps {
	return doctorDeps{
		allowed:         service.Allowed,
		status:          service.Status,
		define:          define,
		checkService:    service.Check,
		answers:         answers,
		agentConfigFile: config.DefaultFile("agent"),
		agentDefaultDir: config.DefaultDir("agent"),
		loadAgent:       config.LoadAgent,
		checkHost:       host.Check,
		space:           hostinfo.Space,
		openLink:        agent.OpenLink,
		fitting:         fitting,
		serviceLogs:     serviceLogs,
	}
}

// hasAgentEnrollment reports whether an agent identity exists (or cannot be
// inspected) so a dedicated server without an agent service is not asked for
// a hypervisor.
func hasAgentEnrollment(agentFile, defaultDataDir string) bool {
	dataDir := defaultDataDir
	if _, err := os.Stat(agentFile); err == nil {
		if cfg, err := config.LoadAgent(agentFile); err == nil {
			dataDir = cfg.DataDir
		}
	}
	_, err := os.Stat(filepath.Join(dataDir, "identity.json"))
	return !errors.Is(err, fs.ErrNotExist)
}

// doctorCommand looks for what keeps this machine from doing its work. The
// server looks after everything else, see status.
func (c *cli) doctorCommand() *cobra.Command {
	return command("doctor", "Find out what is wrong with this machine", cobra.NoArgs, func(ctx context.Context, _ []string) error {
		return c.runDoctor(ctx, defaultDoctorDeps())
	})
}

func (c *cli) runDoctor(ctx context.Context, deps doctorDeps) error {
	managed := deps.allowed()
	if managed != nil && !errors.Is(managed, service.ErrNoManager) {
		return managed // it would look in the wrong places
	}
	bad := 0
	check := func(what string, err error) {
		if err == nil {
			c.line("  ok       %s", what)
			return
		}
		bad++
		c.line("  PROBLEM  %s: %v", what, err)
	}
	runs := func(r service.Role) bool {
		if managed != nil {
			return false
		}
		s, err := deps.status(ctx, r)
		if err == nil && !s.Installed {
			return false
		}
		if err == nil && !s.Running {
			err = fmt.Errorf("%s; look at `%s`", s.Detail, deps.serviceLogs(r))
		}
		check("the service runs", err)
		return true
	}

	c.line("Server:")
	serverInstalled := runs(service.Server)
	if !serverInstalled {
		c.line("  not on this machine")
	} else {
		d, err := deps.define(service.Server)
		check("the configuration is valid", err)
		if err == nil {
			check("it can write to its directories", deps.checkService(ctx, d))
			if err := deps.answers(ctx); errors.Is(err, client.ErrStandby) {
				check("it stands by, because another server leads", nil)
			} else {
				check("it answers", err)
			}
		}
	}

	c.line("Runner machine:")
	installed := runs(service.Agent)
	if serverInstalled && !installed && !hasAgentEnrollment(deps.agentConfigFile, deps.agentDefaultDir) {
		c.line("  not on this machine")
	} else {
		cfg, err := deps.loadAgent(deps.agentConfigFile)
		if err == nil && installed {
			err = validateServiceAgentPaths(deps.agentConfigFile, cfg)
		}
		check("the configuration is valid", err)
		if err == nil {
			facts, most, able := deps.checkHost(ctx, cfg)
			check("it can run virtual machines", able)
			disk, err := deps.space(cfg.VMDir)
			if err == nil && hostinfo.LowDisk(disk) {
				err = fmt.Errorf("only %s are left on the disk of %s", config.Bytes(disk.Free), cfg.VMDir)
			}
			check("there is room on its disk", err)
			for _, t := range cfg.Cache.Tiers {
				if _, err := os.Stat(t.Path); installed {
					check("it can keep cached data in "+t.Path, err)
				}
			}
			l, err := deps.openLink(cfg.DataDir)
			switch {
			case errors.Is(err, agent.ErrNotJoined) && !installed:
				c.line("  not joined to a server yet")
			case err != nil:
				check("it has joined a server", err)
			default:
				fit, others, err := deps.fitting(ctx, l, facts, most)
				check("the server knows it", err)
				if err == nil && able == nil && len(fit) == 0 && len(others) > 0 {
					least := slices.MinFunc(others, func(a, b api.Size) int { return cmp.Compare(a.Resources.MemoryMiB, b.Resources.MemoryMiB) })
					check("one of the server's sizes fits on it", fmt.Errorf("not even %s, because it %s", least.Name, least.Problem))
				}
			}
		}
	}
	if bad > 0 {
		return errors.New(count(bad, "problem", "problems") + " found")
	}
	return nil
}
