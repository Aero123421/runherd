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
