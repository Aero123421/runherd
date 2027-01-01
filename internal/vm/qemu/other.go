//go:build !linux

// Package qemu runs VMs with QEMU and KVM, on Linux only.
package qemu

import (
	"errors"
	"log/slog"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/vm"
)

// Options for New.
type Options struct {
	Dir     string        // vm_dir: everything about VMs lives here
	Images  vm.ImageFiles // QCOW2 files
	Network config.AgentNetwork
	Nested  bool         // guests may use virtualization themselves
	GPUs    []config.GPU // preconfigured VFIO GPU groups (opt-in, dedicated Linux only)
	Log     *slog.Logger
}

// Backend is empty on this system.
type Backend struct {
	vm.Backend
	vm.Builder
}

// New fails.
func New(Options) (*Backend, error) {
	return nil, errors.New("the backend qemu needs Linux; set backend in agent.yaml to auto")
}
