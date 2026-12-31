// Command runherd-guest is the helper inside every VM.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"

	"github.com/Aero123421/runherd/internal/guest"
	"github.com/Aero123421/runherd/internal/version"
)

func main() {
	// Installed in place of the node that GitHub's runner uses, this program has one
	// job, and little time for it.
	if self, err := os.Executable(); err == nil && guest.IsLauncher(self) {
		code, err := guest.Launch(self, os.Args[1:])
		if err != nil {
			fmt.Fprintln(os.Stderr, "runherd-guest:", err)
		}
		os.Exit(code)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "runherd-guest:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: runherd-guest run | hook | version")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	switch args[0] {
	case "run":
		bootstrap := fs.String("bootstrap", "", "path of bootstrap.json")
		runnerDir, stateDir := defaults()
		runner := fs.String("runner", runnerDir, "directory of GitHub's runner")
		state := fs.String("state", stateDir, "directory for state")
		user := fs.String("user", "", "user who runs jobs, if the helper runs as root (Linux)")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		b, err := guest.ReadBootstrap(*bootstrap)
		if err != nil {
			return err
		}
		h := &guest.Helper{Boot: b, RunnerDir: *runner, StateDir: *state, User: *user, Log: slog.Default()}
		return h.Run(ctx)
	case "hook":
		state := fs.String("state", "", "path of the state file")
		if len(args) < 2 {
			return fmt.Errorf("which hook?")
		}
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		err := guest.Hook(ctx, args[1], *state, os.Stdout)
		if err != nil && args[1] == "started" {
			return guest.RefuseForState(ctx, os.Stdout, *state, err)
		}
		return err
	case "version":
		fmt.Println(version.Version)
		return nil
	}
	return fmt.Errorf("unknown command %q", args[0])
}

// defaults returns the directories of GitHub's runner and of the helper's state,
// as images have them.
func defaults() (runner, state string) {
	switch runtime.GOOS {
	case "linux":
		return "/opt/runherd/runner", "/run/runherd"
	case "windows":
		runner = `C:\runherd\runner`
	default:
		runner = "/opt/runherd/runner"
	}
	// Not among temporary files: some jobs delete those to get space, and the runner
	// needs its hooks until the end.
	return runner, filepath.Join(runner, "runherd")
}
