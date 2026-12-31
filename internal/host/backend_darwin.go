package host

import (
	"log/slog"

	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/vm"
	"github.com/Aero123421/runherd/internal/vm/tart"
)

var (
	_ preparer     = (*tart.Backend)(nil)
	_ buildCleaner = (*tart.Backend)(nil)
)

func openBackend(cfg config.Agent, images vm.ImageFiles, space spaceFunc, log *slog.Logger) (backend, error) {
	return tart.New(tart.Options{Dir: cfg.VMDir, Images: images, Space: space, Network: cfg.Network, Nested: cfg.Nested, Log: log})
}
