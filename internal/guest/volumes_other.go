//go:build !linux

package guest

import (
	"context"
	"log/slog"
	"runtime"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/httpjson"
)

type volumes struct{ unusable error }

func newVolumes(string, api.Secret, *slog.Logger) *volumes {
	return &volumes{unusable: httpjson.Errorf(api.CodeUnsupported, "volumes only work on Linux, not on %s", runtime.GOOS)}
}

func (v *volumes) setWorkDir(string) {}

func (v *volumes) setAccount(*account) {}

func (v *volumes) restore(context.Context, api.Secret, VolumeRequest) (RestoreResponse, error) {
	return RestoreResponse{}, v.unusable
}

func (v *volumes) save(context.Context, api.Secret, VolumeRequest) (SaveResponse, error) {
	return SaveResponse{}, v.unusable
}
