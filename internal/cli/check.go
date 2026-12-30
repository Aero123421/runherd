package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"runherd/internal/agent"
	"runherd/internal/api"
	"runherd/internal/client"
	"runherd/internal/config"
	"runherd/internal/host"
	"runherd/internal/hostinfo"
	"runherd/internal/service"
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
		c.line("%s is fine.", cmp.Or(file, config.DefaultFile(args[0])))
		return nil
	})
	all := command("show server|agent", "Print all options with the values that are in effect", cobra.ExactArgs(1), func(_ context.Context, args []string) error {
		v, err := load(args[0], file)
		if err != nil {
			return err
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

// doctorCommand looks for what keeps this machine from doing its work. The
// server looks after everything else, see status.
func (c *cli) doctorCommand() *cobra.Command {
	return command("doctor", "Find out what is wrong with this machine", cobra.NoArgs, func(ctx context.Context, _ []string) error {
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
			s, err := service.Status(ctx, r)
			if err != nil || !s.Installed {
				return false
			}
			if !s.Running {
				err = fmt.Errorf("%s; look at `%s`", s.Detail, service.Logs(r))
			}
			check("the service runs", err)
			return true
		}

		c.line("Server:")
		if !runs(service.Server) {
			c.line("  not on this machine")
		} else {
			cfg, err := config.LoadServer(config.DefaultFile("server"))
			check("the configuration is valid", err)
			if err == nil {
				_, err = client.Get[api.WhoAmI](ctx, client.Local(filepath.Join(cfg.DataDir, client.SocketName)), "whoami")
				check("it answers", err)
			}
		}

		c.line("Runner machine:")
		installed := runs(service.Agent)
		cfg, err := config.LoadAgent(config.DefaultFile("agent"))
		check("the configuration is valid", err)
		if err == nil {
			_, err = host.Check(ctx, cfg)
			check("it can run virtual machines", err)
			disk, err := hostinfo.Space(cfg.VMDir)
			if err == nil && hostinfo.LowDisk(disk) {
				err = fmt.Errorf("only %s are left on the disk of %s", config.Bytes(disk.Free), cfg.VMDir)
			}
			check("there is room on its disk", err)
			for _, t := range cfg.Cache.Tiers {
				if _, err := os.Stat(t.Path); installed {
					check("it can keep cached data in "+t.Path, err)
				}
			}
			l, err := agent.OpenLink(cfg.DataDir)
			switch {
			case errors.Is(err, agent.ErrNotJoined) && !installed:
				c.line("  not joined to a server yet")
			case err != nil:
				check("it has joined a server", err)
			default:
				_, err = l.Do(ctx, http.MethodGet, "/agent/v1/whoami", nil, nil)
				check("the server knows it", err)
			}
		}
		if bad > 0 {
			return errors.New(count(bad, "problem", "problems") + " found")
		}
		return nil
	})
}
