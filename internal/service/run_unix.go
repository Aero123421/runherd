//go:build unix

package service

import (
	"context"
	"os/signal"
	"syscall"
)

func untilSignal(ctx context.Context, fn func(context.Context) error) error {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return fn(ctx)
}
