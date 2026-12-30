package guest

import (
	"context"
	"errors"
	"net/http"

	"runherd/internal/api"
	"runherd/internal/httpjson"
)

// A volume is a cached directory in the form of an EROFS image. The agent plugs
// the image into the VM as a disk, and an overlay on top of it takes what the job
// changes. Nothing is unpacked, so a directory of any size is there at once.

// VolumeRequest is the body of POST /_runherd/volumes/restore and
// /_runherd/volumes/save. The Authorization header carries the job's
// ACTIONS_RUNTIME_TOKEN as a bearer token. Callers live in workflows and are
// older or newer than the helper: a change that is not compatible needs a new
// path.
type VolumeRequest struct {
	Workspace string `json:"workspace"` // GITHUB_WORKSPACE as the caller sees it
	Path      string `json:"path"`      // absolute or relative to the workspace
	Key       string `json:"key"`
	Version   string `json:"version"` // tells apart what must not be mixed under one key
	// The rest is only for restore.
	RestoreKeys []string `json:"restore_keys,omitempty"`
	LookupOnly  bool     `json:"lookup_only,omitempty"` // answer, but change nothing
}

// RestoreResponse says what was found.
type RestoreResponse struct {
	Hit        bool   `json:"hit"`
	MatchedKey string `json:"matched_key,omitempty"`
	Size       int64  `json:"size"` // of the image
}

// SaveResponse says whether there is a new volume, and if not, why.
type SaveResponse struct {
	Saved   bool   `json:"saved"`
	Message string `json:"message,omitempty"`
	Size    int64  `json:"size"`
}

// codeUnsupported is the code of errors after which the caller should use the
// normal cache, because volumes cannot work for this path or on this machine.
const codeUnsupported = "unsupported"

func (f *forwarder) restore(r *http.Request) (any, error) {
	return volumeCall(r, f.volumes.restore)
}

func (f *forwarder) save(r *http.Request) (any, error) {
	return volumeCall(r, f.volumes.save)
}

func volumeCall[T any](r *http.Request, do func(context.Context, api.Secret, VolumeRequest) (T, error)) (any, error) {
	var q VolumeRequest
	if err := httpjson.Read(r, &q); err != nil {
		return nil, err
	}
	if q.Path == "" || q.Key == "" || q.Version == "" {
		return nil, httpjson.Errorf(api.CodeBadRequest, "path, key and version are required")
	}
	answer, err := do(r.Context(), bearer(r), q)
	if err == nil {
		return answer, nil
	}
	// The caller is the job in this VM: there is nothing to hide from it.
	var known *api.Error
	if !errors.As(err, &known) {
		known = &api.Error{Code: api.CodeInternal, Message: err.Error()}
	}
	return nil, known
}
