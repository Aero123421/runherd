package agent

import (
	"log/slog"
	"slices"
	"sync"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
)

type replicaRecordingCache struct {
	Cache
	mu    sync.Mutex
	calls [][]api.ReplicaSpec
}

func (c *replicaRecordingCache) SetReplicas(specs []api.ReplicaSpec) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, slices.Clone(specs))
}

func TestApplyForwardsReplicas(t *testing.T) {
	b := &recordingBackend{images: &recordingImages{}}
	c := &replicaRecordingCache{}
	a := &Agent{
		Options:   Options{Backend: b, Cache: c, VMDir: t.TempDir(), Log: slog.New(slog.DiscardHandler)},
		wake:      make(chan struct{}, 1),
		instances: map[string]*instance{},
	}

	want := []api.ReplicaSpec{
		{Digest: "sha256:0000000000000000000000000000000000000000000000000000000000000001", Size: 123, Sources: []api.BlobSource{{Agent: "shared-1", URL: "https://127.0.0.1:7444/peer/v1/blobs/x", Tier: "ssd"}}},
	}
	// Forwarded on normal sync.
	a.applyWith(t.Context(), &api.SyncResponse{Revision: "r1", Settings: api.AgentSettings{Replicate: want}}, true)
	// Forwarded even when withBackends == false (e.g., temporary probe failure).
	a.applyWith(t.Context(), &api.SyncResponse{Revision: "r2", Settings: api.AgentSettings{Replicate: nil}}, false)

	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.calls) != 2 {
		t.Fatalf("SetReplicas calls = %d, want 2", len(c.calls))
	}
	if len(c.calls[0]) != 1 || c.calls[0][0].Digest != want[0].Digest {
		t.Fatalf("first SetReplicas = %+v, want %+v", c.calls[0], want)
	}
	if len(c.calls[1]) != 0 {
		t.Fatalf("second SetReplicas = %+v, want empty (older server / cleared)", c.calls[1])
	}
}
