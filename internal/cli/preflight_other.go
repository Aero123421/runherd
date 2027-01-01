//go:build !linux && !darwin && !windows

package cli

import (
	"context"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

func checkPreflightPrivilege(_ context.Context, _ string) []preflightCheck {
	return []preflightCheck{{
		Check:   "permissions",
		Status:  statusWarn,
		Problem: "unsupported operating system for automatic service setup",
	}}
}

func checkPreflightVirt(_ context.Context, _ config.Agent, env preflightEnv) ([]preflightCheck, []api.Platform) {
	return []preflightCheck{{
		Check:   "virtualization",
		Status:  statusFail,
		Problem: "running VMs is not supported on " + env.goos,
		Hint:    "Use Linux, macOS (Apple silicon) or Windows (x64) to run jobs, or `runherd setup --server-only`.",
	}}, nil
}
