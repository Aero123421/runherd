package cache

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/Aero123421/runherd/internal/api"
)

// TestServePeersChecksAdmissionBeforeStreamSlot verifies that deleted or
// unauthorized peers are rejected before claiming a stream slot so they cannot
// occupy transfer capacity or be masked as 503 when all slots are busy.
func TestServePeersChecksAdmissionBeforeStreamSlot(t *testing.T) {
	t.Parallel()
	conf := newAgents(t)
	s := newServer()
	host := newMachine(t, s, conf())
	content := randomBytes(24 << 20)
	host.save("k", content)
	url := host.servePeers()
	digest := digestOf(content)

	good := conf()
	deleted := conf()
	goodID, goodSerial := peerCertInfo(t, good)
	delID, delSerial := peerCertInfo(t, deleted)

	var delChecks atomic.Int32
	s.set(func() {
		s.peerCheck = func(_ context.Context, req api.PeerCheckRequest) (api.PeerCheckResponse, error) {
			if req.AgentID == goodID && req.CertSerial == goodSerial {
				return api.PeerCheckResponse{Allowed: true}, nil
			}
			if req.AgentID == delID && req.CertSerial == delSerial {
				delChecks.Add(1)
				return api.PeerCheckResponse{Allowed: false}, nil
			}
			return api.PeerCheckResponse{Allowed: false}, nil
		}
	})

	goodClient := peerClient(good)
	defer goodClient.CloseIdleConnections()
	delClient := peerClient(deleted)
	defer delClient.CloseIdleConnections()

	// Fill all stream slots with authorized transfers.
	open := make([]*http.Response, 0, maxPeerStreams)
	defer func() {
		for _, resp := range open {
			resp.Body.Close()
		}
	}()
	for range maxPeerStreams {
		resp, err := goodClient.Get(url + digest)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			t.Fatalf("authorized stream got %s, want 200", resp.Status)
		}
		open = append(open, resp)
	}

	// Deleted peer still receives 403 because admission runs before slot acquisition.
	resp, err := delClient.Get(url + digest)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("deleted peer got %s, want 403", resp.Status)
	}
	if delChecks.Load() != 1 {
		t.Fatalf("deleted peer check count = %d, want 1", delChecks.Load())
	}

	// An authorized peer past maxPeerStreams still receives 503.
	resp, err = goodClient.Get(url + digest)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("extra authorized peer got %s, want 503", resp.Status)
	}
}
