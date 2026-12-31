//go:build !windows && !linux

package guest

import "context"

func stopRunnerPlatform(ctx context.Context) error {
	return stopRunnerPS(ctx)
}
