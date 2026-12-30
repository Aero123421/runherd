// Command runherd-guest is the helper inside every VM.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"runherd/internal/guest"
	"runherd/internal/version"
)

func main() {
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
		runner := fs.String("runner", "/opt/runherd/runner", "directory of GitHub's runner")
		state := fs.String("state", "/run/runherd", "directory for state")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		b, err := guest.ReadBootstrap(*bootstrap)
		if err != nil {
			return err
		}
		h := &guest.Helper{Boot: b, RunnerDir: *runner, StateDir: *state, Log: slog.Default()}
		return h.Run(ctx)
	case "hook":
		state := fs.String("state", "", "path of the state file")
		if len(args) < 2 {
			return fmt.Errorf("which hook?")
		}
		if err := fs.Parse(args[2:]); err != nil {
			return err
		}
		return guest.Hook(ctx, args[1], *state, os.Stdout)
	case "version":
		fmt.Println(version.Version)
		return nil
	}
	return fmt.Errorf("unknown command %q", args[0])
}
