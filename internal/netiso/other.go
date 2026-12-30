//go:build !linux

// Package netiso gives guests a network of their own, on Linux only.
package netiso

import (
	"errors"
	"log/slog"

	"runherd/internal/config"
)

// Network is empty on this system.
type Network struct{}

// New fails.
func New(config.AgentNetwork, string, *slog.Logger) (*Network, error) {
	return nil, errors.New("the network for guests of QEMU needs Linux")
}
