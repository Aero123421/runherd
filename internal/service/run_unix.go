//go:build unix

package service

import (
	"context"
	"os/signal"
	"syscall"
)

func untilSignal(fn func(context.Context) error) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return fn(ctx)
}
