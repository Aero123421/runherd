package api

// The guest helper talks to the agent on its own host over a link that never
// leaves the machine. Every request carries the token from Bootstrap. Once a
// job runs, the guest belongs to whoever wrote the job: agents believe the
// first job report and treat everything later as untrusted.

// Bootstrap is the only thing a VM is born with. It reaches the guest as
// bootstrap.json on a read-only disk (label RUNHERD) or in a shared folder, next
// to the runherd-guest program itself.
type Bootstrap struct {
	Version  int           `json:"version"` // 1
	Instance string        `json:"instance"`
	AgentURL string        `json:"agent_url"`
	Token    Secret        `json:"token"`
	Network  *GuestNetwork `json:"network,omitempty"` // nil: leave the network alone
}

// GuestNetwork is static addressing for hosts that run no DHCP.
type GuestNetwork struct {
	MAC     string   `json:"mac"`
	Address string   `json:"address"` // CIDR
	Gateway string   `json:"gateway"`
	DNS     []string `json:"dns"`
	MTU     int      `json:"mtu,omitempty"`
}

// HelloRequest is the first call of a booted guest.
type HelloRequest struct {
	GuestVersion  string   `json:"guest_version"`
	Platform      Platform `json:"platform"`
	RunnerVersion string   `json:"runner_version,omitempty"`
	// Volumes says whether the guest can mount attached cache volumes.
	Volumes bool `json:"volumes"`
}

// GuestAssignment is the answer to GET /guest/v1/assignment. The endpoint
// answers 204 when there is none yet, and hands out an assignment only once.
type GuestAssignment struct {
	Assignment Assignment `json:"assignment"`
	Proxy      *Proxy     `json:"proxy,omitempty"`
	// Banner lines are printed at the top of the job's log.
	Banner []string `json:"banner,omitempty"`
}

// JobStartedResponse decides whether the job may run.
type JobStartedResponse struct {
	Allow   bool     `json:"allow"`
	Message string   `json:"message,omitempty"`
	Lines   []string `json:"lines,omitempty"`
}

// JobCompletedRequest is sent by the job-completed hook.
type JobCompletedRequest struct {
	PeakMemoryMiB int64 `json:"peak_memory_mib"`
	AvgCPUMilli   int   `json:"avg_cpu_milli,omitempty"`
}

// JobCompletedResponse carries the closing lines for the job's log.
type JobCompletedResponse struct {
	Lines []string `json:"lines,omitempty"`
}

// RunnerExitedRequest is the guest's last call.
type RunnerExitedRequest struct {
	ExitCode      int   `json:"exit_code"`
	PeakMemoryMiB int64 `json:"peak_memory_mib,omitempty"`
	AvgCPUMilli   int   `json:"avg_cpu_milli,omitempty"`
	// Output is the end of what the runner said. Its exit code is 0 even when it
	// could not begin.
	Output string `json:"output,omitempty"`
}

// AttachRequest asks for a cached volume as a read-only disk.
type AttachRequest struct {
	RuntimeToken Secret   `json:"runtime_token"`
	Key          string   `json:"key"`
	RestoreKeys  []string `json:"restore_keys,omitempty"`
	Version      string   `json:"version"`
}

// AttachResponse names the disk, or says there is no such volume.
type AttachResponse struct {
	Hit        bool   `json:"hit"`
	MatchedKey string `json:"matched_key,omitempty"`
	// Serial identifies the disk inside the guest.
	Serial string `json:"serial,omitempty"`
	Size   int64  `json:"size,omitempty"`
}
