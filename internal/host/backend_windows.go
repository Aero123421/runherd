package host

import (
	"log/slog"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/vm"
	"github.com/Aero123421/runherd/internal/vm/hyperv"
)

func openBackend(cfg config.Agent, images vm.ImageFiles, _ spaceFunc, log *slog.Logger) (backend, error) {
	return hyperv.New(hyperv.Options{Dir: cfg.VMDir, Images: images, Network: cfg.Network, Nested: cfg.Nested, Log: log})
}
