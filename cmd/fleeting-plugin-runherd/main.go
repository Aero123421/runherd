// Command fleeting-plugin-runherd gives gitlab-runner VMs from a Runherd server.
// gitlab-runner starts it and talks to it over standard output, where nothing else
// may be written.
package main

import (
	"os"
	"os/signal"
	"syscall"
	"time"

	"gitlab.com/gitlab-org/fleeting/fleeting/plugin"

	"github.com/Aero123421/runherd/internal/gitlab"
	"github.com/Aero123421/runherd/internal/version"
)

func main() {
	// The connections of all jobs go through this process. A service manager that
	// stops gitlab-runner may signal both, but gitlab-runner finishes its jobs first
	// and then ends its plugins. So leave early only when gitlab-runner is gone,
	// which shows on all systems but Windows.
	signal.Ignore(syscall.SIGQUIT, syscall.SIGTERM)
	go func(parent int) {
		for os.Getppid() == parent {
			time.Sleep(time.Second)
		}
		os.Exit(1)
	}(os.Getppid())
	plugin.Main(&gitlab.InstanceGroup{}, plugin.VersionInfo{
		Name: "fleeting-plugin-runherd", Version: version.Version, Revision: version.Commit(),
	})
}
