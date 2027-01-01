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
		loaded, err := load(args[0], file)
		if err != nil {
			return err
		}
		var warnings []string
		if cfg, ok := loaded.(config.Server); ok {
			warnings = serverConfigWarnings(cfg)
		}
		path := cmp.Or(file, config.DefaultFile(args[0]))
		_, err = os.Stat(path)
		exists := !errors.Is(err, fs.ErrNotExist)
		res := struct {
			Role     string   `json:"role"`
			File     string   `json:"file"`
			Exists   bool     `json:"exists"`
			Valid    bool     `json:"valid"`
			Warnings []string `json:"warnings,omitempty"`
		}{args[0], path, exists, true, warnings}
		return c.print(res, func() {
			if !exists {
				c.line("There is no %s, so the defaults apply.", path)
			} else {
				c.line("%s is fine.", path)
			}
			for _, w := range warnings {
				c.line("Warning: %s", w)
			}
		})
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
		if c.json {
			var doc any
			if err := yaml.Unmarshal(text, &doc); err != nil {
				return err
			}
			return c.print(doc, nil)
		}
		_, err = c.out.Write(text)
		c.setWriteErr(err)
		return err
	})
	for _, cmd := range []*cobra.Command{check, all} {
		cmd.Flags().StringVar(&file, "file", "", "a file somewhere else")
	}
	return group("config", "The configuration files on this machine", check, all)
}

// serverConfigWarnings reports non-fatal operational traps in server.yaml.
func serverConfigWarnings(cfg config.Server) (out []string) {
	if cfg.Database != "" {
		for _, raw := range cfg.URLs {
			u, err := url.Parse(raw)
			if err != nil {
				continue
			}
			if isLoopbackHost(u.Hostname()) {
				out = append(out, "urls contains a loopback address ("+u.Hostname()+") with PostgreSQL HA; co-located agents dialing loopback do not advertise a peer cache URL (port 7444)")
				break
			}
		}
	}
	return out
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
	leaderSummary   func(context.Context) (string, bool)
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
		leaderSummary:   standbyLeaderSummary,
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
		cfg, err := config.LoadAgent(agentFile)
		if err != nil {
			return true
		}
		dataDir = cfg.DataDir
	} else if !errors.Is(err, fs.ErrNotExist) {
		return true
	}
	_, err := os.Stat(filepath.Join(dataDir, "identity.json"))
	return !errors.Is(err, fs.ErrNotExist)
}

type doctorCheck struct {
	Section string `json:"section"`
	Check   string `json:"check"`
	OK      bool   `json:"ok"`
	Problem string `json:"problem,omitempty"`
}

type doctorReport struct {
	OK       bool          `json:"ok"`
	Server   bool          `json:"server"`
	Agent    bool          `json:"agent"`
	Checks   []doctorCheck `json:"checks"`
	Problems int           `json:"problems"`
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
	report := doctorReport{OK: true, Checks: []doctorCheck{}}
	section := ""
	check := func(what string, err error) {
		entry := doctorCheck{Section: section, Check: what, OK: err == nil}
		if err != nil {
			entry.Problem = err.Error()
			report.OK = false
			report.Problems++
		}
		report.Checks = append(report.Checks, entry)
		if c.json {
			return
		}
		if err == nil {
			c.line("  ok       %s", what)
			return
		}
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

	section = "server"
	if !c.json {
		c.line("Server:")
	}
	serverInstalled := runs(service.Server)
	report.Server = serverInstalled
	if !serverInstalled {
		if !c.json {
			c.line("  not on this machine")
		}
	} else {
		d, err := deps.define(service.Server)
		check("the configuration is valid", err)
		if err == nil {
			check("it can write to its directories", deps.checkService(ctx, d))
			if err := deps.answers(ctx); errors.Is(err, client.ErrStandby) {
				msg := "it stands by, because another server leads"
				if deps.leaderSummary != nil {
					if summary, ok := deps.leaderSummary(ctx); ok {
						msg = "it stands by (" + summary + ")"
					}
				}
				check(msg, nil)
			} else {
				check("it answers", err)
			}
		}
	}

	section = "agent"
	if !c.json {
		c.line("Runner machine:")
	}
	installed := runs(service.Agent)
	if serverInstalled && !installed && !hasAgentEnrollment(deps.agentConfigFile, deps.agentDefaultDir) {
		if !c.json {
			c.line("  not on this machine")
		}
	} else {
		report.Agent = true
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
				if !c.json {
					c.line("  not joined to a server yet")
				}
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
	if c.json {
		if err := c.print(report, nil); err != nil {
			return err
		}
	}
	if report.Problems > 0 {
		return errors.New(count(report.Problems, "problem", "problems") + " found")
	}
	return nil
}
