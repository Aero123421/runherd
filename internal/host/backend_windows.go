package host

import (
	"log/slog"

	"runherd/internal/config"
	"runherd/internal/vm"
	"runherd/internal/vm/hyperv"
)

func openBackend(cfg config.Agent, images vm.ImageFiles, _ spaceFunc, log *slog.Logger) (backend, error) {
	return hyperv.New(hyperv.Options{Dir: cfg.VMDir, Images: images, Network: cfg.Network, Nested: cfg.Nested, Log: log})
}
