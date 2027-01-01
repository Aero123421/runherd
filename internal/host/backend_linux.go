package host

import (
	"log/slog"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/vm"
	"github.com/Aero123421/runherd/internal/vm/qemu"
)

func openBackend(cfg config.Agent, images vm.ImageFiles, _ spaceFunc, log *slog.Logger) (backend, error) {
	return qemu.New(qemu.Options{Dir: cfg.VMDir, Images: images, Network: cfg.Network, Nested: cfg.Nested, GPUs: cfg.GPUs, Log: log})
}
