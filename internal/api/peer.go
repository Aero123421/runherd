package api

// PeerCheckPath is the authenticated agent control-link endpoint that verifies
// whether another enrolled machine may fetch a blob from the calling agent.
const PeerCheckPath = "/agent/v1/cache/peer"

// HeaderPeerPriority marks low-priority background peer requests so servers
// keep most stream slots available for foreground jobs and image rollouts.
const HeaderPeerPriority = "X-Runherd-Priority"

// PeerPriorityBackground is the HeaderPeerPriority value sent by opportunistic
// shared-to-dedicated cache replication.
const PeerPriorityBackground = "background"

// Peer delta-transfer endpoints served on the mTLS peer listener (7444/tcp)
// alongside GET /peer/v1/blobs/{digest}.
const (
	PeerChunksPath   = "/peer/v1/chunks"
	PeerRecipeSuffix = "/recipe"
	PeerHaveSuffix   = "/have"

	// HeaderPeerLoad reports the peer's current inbound transfer load as
	// "<active>/<max>" on 2xx and 503 responses.
	HeaderPeerLoad = "X-Runherd-Peer-Load"
	// HeaderPeerHave is set to "all" on 204 responses to GET .../have when the
	// peer already holds the complete blob.
	HeaderPeerHave = "X-Runherd-Have"

	// PeerRecipeContentType is the MIME type for binary RHM1 chunk recipes.
	PeerRecipeContentType = "application/vnd.runherd.recipe.v1"
	// PeerChunksContentType is the MIME type for framed chunk batch streams.
	PeerChunksContentType = "application/vnd.runherd.chunks.v1"

	// MaxPeerChunkBatch bounds chunks requested in one POST /peer/v1/chunks call.
	MaxPeerChunkBatch = 16
	// MaxRecipeSize bounds accepted binary recipe payloads (<= 2.5 MiB).
	MaxRecipeSize = 5 * (1 << 19)
)

// PeerChunkStatus identifies whether a chunk frame carries data or is missing.
const (
	PeerChunkMissing uint8 = 0
	PeerChunkOK      uint8 = 1
)

// PeerChunksRequest asks a peer for up to MaxPeerChunkBatch chunks. Blob is an
// optional hint ("sha256:...") naming the blob being assembled so the peer can
// locate chunks inside that blob or its active in-flight transfer first.
type PeerChunksRequest struct {
	Blob   string   `json:"blob,omitempty"`
	Chunks []string `json:"chunks"`
}

// PeerCheckRequest identifies the requesting peer from its verified mTLS
// certificate so the server can check current membership and certificate serial.
type PeerCheckRequest struct {
	AgentID    string `json:"agent_id"`
	CertSerial string `json:"cert_serial"`
}

// PeerCheckResponse reports whether the requesting peer is currently eligible
// to fetch a blob.
type PeerCheckResponse struct {
	Allowed bool `json:"allowed"`
}
