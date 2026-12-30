package host

import (
	"log/slog"

	"runherd/internal/config"
	"runherd/internal/vm"
	"runherd/internal/vm/tart"
)

var _ preparer = (*tart.Backend)(nil)

func openBackend(cfg config.Agent, images vm.ImageFiles, space spaceFunc, log *slog.Logger) (backend, error) {
	return tart.New(tart.Options{Dir: cfg.VMDir, Images: images, Space: space, Network: cfg.Network, Nested: cfg.Nested, Log: log})
}
