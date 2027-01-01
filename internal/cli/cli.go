// Package cli is the runherd command.
//
// Commands that look at or change an installation only call the admin API, from
// wherever they run. The others run or set up a part of it on this machine.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/Aero123421/runherd/internal/client"
	"github.com/Aero123421/runherd/internal/version"
)

// cli is what all commands share.
type cli struct {
	in       io.Reader
	out      io.Writer
	errOut   io.Writer
	json     bool
	open     func() (*client.Client, error)
	writeErr error
}

// Run executes a command line and returns the exit code.
func Run(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer) int {
	pe := printable{errOut}
	c := &cli{in: in, out: printable{out}, errOut: pe, open: client.Open}
	root := c.root()
	root.SetArgs(args)
	root.SetIn(in)
	root.SetOut(out)
	root.SetErr(errOut)
	err := root.ExecuteContext(ctx)
	if err == nil {
		err = c.writeErr
	}
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errStopped):
		return 130 // as shells have it
	default:
		_, _ = fmt.Fprintln(pe, "runherd:", err)
		return 1
	}
}

const (
	groupStart = "start"
	groupUse   = "use"
	groupAdmin = "admin"
	groupRun   = "run"
)

func (c *cli) root() *cobra.Command {
	root := &cobra.Command{
		Use:   "runherd",
		Short: "CI runners for GitHub Actions and GitLab on your own machines",
		Long: "Runherd runs the jobs of GitHub Actions and GitLab on your own Mac, Windows and Linux\n" +
			"machines, each job in a fresh virtual machine.",
		SilenceUsage: true, SilenceErrors: true,
		CompletionOptions: cobra.CompletionOptions{HiddenDefaultCmd: true},
	}
	root.PersistentFlags().BoolVar(&c.json, "json", false, "print JSON")
	root.AddGroup(
		&cobra.Group{ID: groupStart, Title: "Getting started:"},
		&cobra.Group{ID: groupUse, Title: "Looking and steering:"},
		&cobra.Group{ID: groupAdmin, Title: "Administration:"},
		&cobra.Group{ID: groupRun, Title: "Running a part of Runherd on this machine:"},
	)
	add := func(group string, cmds ...*cobra.Command) {
		for _, cmd := range cmds {
			cmd.GroupID = group
		}
		root.AddCommand(cmds...)
	}
	add(groupStart, c.setupCommand(), c.joinCommand(), c.statusCommand(), c.leaderCommand(), c.doctorCommand())
	add(groupUse, c.machineCommand(), c.jobCommand(), c.vmCommand(), c.targetCommand(), c.sizeCommand(),
		c.usageCommand(), c.imageCommand(), c.cacheCommand(), c.pauseCommand(), c.resumeCommand())
	add(groupAdmin, c.githubCommand(), c.gitlabCommand(), c.tokenCommand(), c.auditCommand(),
		c.loginCommand(), c.logoutCommand(), c.uiCommand(), c.backupCommand())
	add(groupRun, c.serverCommand(), c.agentCommand(), c.serviceCommand(), c.configCommand())
	root.AddCommand(c.versionCommand())
	platformCommands(root)
	return root
}

// errStopped is the error of a command that the person at the terminal has stopped,
// who needs no message about that.
var errStopped = errors.New("stopped")

// command makes a command. It ends early when the person at the terminal stops
// it.
func command(use, short string, args cobra.PositionalArgs, run func(ctx context.Context, args []string) error) *cobra.Command {
	return &cobra.Command{Use: use, Short: short, Args: args, RunE: func(cmd *cobra.Command, args []string) error {
		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		err := run(ctx, args)
		if ctx.Err() != nil && errors.Is(err, context.Canceled) {
			return errStopped
		}
		return err
	}}
}

// group makes a command that only holds others. Called alone it lists them.
func group(use, short string, sub ...*cobra.Command) *cobra.Command {
	g := &cobra.Command{Use: use, Short: short, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	g.AddCommand(sub...)
	return g
}

// call uses the admin API.
func (c *cli) call(ctx context.Context, method, path string, in, out any) error {
	cl, err := c.open()
	if err != nil {
		return err
	}
	return cl.Do(ctx, method, path, in, out)
}

// show gets something from the admin API and prints it, as JSON if that is asked
// for.
func show[T any](ctx context.Context, c *cli, path string, human func(T)) error {
	var v T
	if err := c.call(ctx, http.MethodGet, path, nil, &v); err != nil {
		return err
	}
	return c.print(v, func() { human(v) })
}

func (c *cli) versionCommand() *cobra.Command {
	return command("version", "Print the version", cobra.NoArgs, func(context.Context, []string) error {
		v := struct {
			Version string `json:"version"`
			Commit  string `json:"commit,omitempty"`
		}{version.Version, version.Commit()}
		return c.print(v, func() { c.line("runherd %s", v.Version) })
	})
}
