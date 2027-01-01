package api

import (
	"net/netip"
	"strings"
	"time"
)

// Agents dial the server; the server never dials an agent. After enrolling, an
// agent keeps one request open: Sync. It sends everything it observes and gets
// back everything it should be doing. Both directions are complete states, not
// events, so a lost message or a restart on either side changes nothing.

// EnrollRequest trades a join token for a client certificate.
type EnrollRequest struct {
	Token Secret `json:"token"`
	CSR   string `json:"csr"` // PEM
	Name  string `json:"name"`
	Facts Facts  `json:"facts"`
}

// EnrollResponse carries the agent's identity.
type EnrollResponse struct {
	AgentID     string   `json:"agent_id"`
	Certificate string   `json:"certificate"` // PEM, client certificate
	CA          string   `json:"ca"`          // PEM, trust anchor for the server and other agents
	Servers     []string `json:"servers"`
}

// RenewRequest asks for a new certificate before the current one runs out.
type RenewRequest struct {
	CSR string `json:"csr"`
}

// RenewResponse carries the new certificate.
type RenewResponse struct {
	Certificate string   `json:"certificate"`
	CA          string   `json:"ca"`
	Servers     []string `json:"servers"` // they may have moved
}

// Facts describe a machine. They change rarely.
type Facts struct {
	Hostname     string         `json:"hostname"`
	Platform     Platform       `json:"platform"`
	OSVersion    string         `json:"os_version,omitempty"`
	AgentVersion string         `json:"agent_version"`
	CPUs         int            `json:"cpus"`
	MemoryMiB    int64          `json:"memory_mib"`
	Backends     []BackendFacts `json:"backends,omitempty"`
	// PeerURL is where other agents can fetch cached blobs from this one. Empty
	// when the agent does not listen; peers then treat its blobs as a miss.
	PeerURL string `json:"peer_url,omitempty"`
}

// BackendFacts describe one way this machine can run VMs.
type BackendFacts struct {
	Name   string     `json:"name"`
	Guests []Platform `json:"guests"`
	// MaxPerOS bounds how many guests of an OS may run at once, such as the two
	// macOS guests Apple allows per Mac. No entry means no bound.
	MaxPerOS map[OS]int `json:"max_per_os,omitempty"`
	// AttachDisk says whether disks can be added to a running guest.
	AttachDisk bool `json:"attach_disk"`
}

// AgentState is what an agent observes about itself right now.
type AgentState struct {
	Mode string `json:"mode"` // dedicated, shared, schedule
	// Accepting is false while the machine wants no new work, such as while its
	// owner uses it. Reason says why, for people.
	Accepting bool   `json:"accepting"`
	Reason    string `json:"reason,omitempty"`
	// Room is the most that guests may use on this machine in total. Building is
	// what the VM takes of it that prepares an image, while there is one.
	Room     Resources `json:"room"`
	Building Resources `json:"building,omitzero"`
	// CPURatio is how many guest CPUs may share one CPU of Room.
	CPURatio float64 `json:"cpu_ratio"`
	// MaxVCPUs bounds the total guest vCPUs on this machine, including build VMs.
	// Zero means no separate ceiling beyond the legacy CPURatio <= 1 guard.
	MaxVCPUs int `json:"max_vcpus,omitempty"`
	// MaxVMs bounds the number of VMs. Zero means that only Room does.
	MaxVMs int `json:"max_vms,omitempty"`
	// GPUs reports healthy pass-through GPU slots by class available on this
	// machine. Absent on legacy or non-GPU agents, and excludes quarantined or
	// unverified slots.
	GPUs   map[string]int `json:"gpus,omitempty"`
	Images []ImageState   `json:"images,omitempty"`
	Tiers  []TierState    `json:"tiers,omitempty"`
}

// ImageState says how far an image is on this machine.
type ImageState struct {
	Name    string `json:"name"`
	Digest  string `json:"digest,omitempty"`
	Phase   string `json:"phase"` // missing, fetching, building, ready, failed
	Message string `json:"message,omitempty"`
}

// TierState is the fill level of one cache tier.
type TierState struct {
	Kind     string `json:"kind"` // ssd, hdd
	Path     string `json:"path"`
	Capacity int64  `json:"capacity"` // bytes the cache may use
	Used     int64  `json:"used"`
	Blobs    int    `json:"blobs"`
}

// SyncRequest is an agent's complete state. Instances holds a status for every
// instance the agent has, and for every spec of the last response it received,
// even if it only just started to work on it. The server relies on this: what is
// missing here does not exist on the machine.
type SyncRequest struct {
	// Session is new each time the agent process starts. Seq counts up within
	// it, so that a request that was overtaken by a later one can be ignored.
	// Generation counts process starts for this enrollment, including probes.
	// Older agents send zero and use only the random session ID.
	Generation uint64           `json:"generation,omitempty"`
	Session    string           `json:"session"`
	Seq        uint64           `json:"seq"`
	Facts      Facts            `json:"facts"`
	State      AgentState       `json:"state"`
	Instances  []InstanceStatus `json:"instances"`
	// InventoryIncomplete reports that Instances is not a complete VM inventory
	// (for example, while the agent is still retrying its hypervisor probe
	// before adopting existing VMs). Servers must not treat missing IDs as lost.
	InventoryIncomplete bool `json:"inventory_incomplete,omitempty"`
	// Revision is the desired state the agent already has. The server answers at
	// once when its own differs, and otherwise holds the request.
	Revision    string `json:"revision,omitempty"`
	WaitSeconds int    `json:"wait_seconds"`
}

// IncompleteInventory reports whether the request must not be used to detect
// missing VMs. It also recognizes pre-adoption probe-failure requests sent by
// older agents before InventoryIncomplete existed.
func (r SyncRequest) IncompleteInventory() bool {
	if r.InventoryIncomplete {
		return true
	}
	return r.Revision == "" && len(r.Facts.Backends) == 0 && !r.State.Accepting &&
		len(r.Instances) == 0 && strings.HasPrefix(r.State.Reason, "it cannot run VMs:")
}

// SyncResponse is the complete state the server wants.
type SyncResponse struct {
	Revision  string         `json:"revision"`
	Settings  AgentSettings  `json:"settings"`
	Instances []InstanceSpec `json:"instances"`
	Tunnels   []TunnelOffer  `json:"tunnels,omitempty"`
}

// AgentSettings apply to the whole machine.
type AgentSettings struct {
	Reach Reach `json:"reach"`
	// Proxy is for guests. Nil: they reach the internet directly.
	Proxy  *Proxy      `json:"proxy,omitempty"`
	Images []ImageSpec `json:"images,omitempty"`
	// SigningKey checks the signatures of images.
	SigningKey string `json:"signing_key,omitempty"`
	// Replicate asks an idle dedicated machine to pull background copies of
	// cache blobs that currently live only on shared workstations.
	Replicate []ReplicaSpec `json:"replicate,omitempty"`
}

// ReplicaSpec is one cache blob an idle dedicated machine should copy in the
// background so shared workstation sleep or power-off does not cause misses.
type ReplicaSpec struct {
	Digest  string       `json:"digest"`
	Size    int64        `json:"size"`
	Sources []BlobSource `json:"sources,omitempty"`
}

// ReplicaTargetMaxSize returns the largest background replica size that can be
// stored on tiers while leaving at least 20% free capacity on an eligible tier
// after accounting for alreadyAssigned bytes. It matches the agent's final
// acceptance rule: whenever any SSD tier is configured, only SSD tiers are
// eligible so hot SSD entries are never evicted to fall through to HDD.
//
// It returns (0, false) when alreadyAssigned is negative, no eligible tier has
// positive capacity, or no eligible tier retains at least 20% free after
// alreadyAssigned bytes.
func ReplicaTargetMaxSize(tiers []TierState, alreadyAssigned int64) (int64, bool) {
	if len(tiers) == 0 || alreadyAssigned < 0 {
		return 0, false
	}
	hasSSD := false
	for _, t := range tiers {
		if t.Kind == "ssd" {
			hasSSD = true
			break
		}
	}
	var best int64
	ok := false
	for _, t := range tiers {
		if hasSSD && t.Kind != "ssd" {
			continue
		}
		room, fit := tierReplicaHeadroom(t, alreadyAssigned)
		if !fit {
			continue
		}
		if !ok || room > best {
			best = room
			ok = true
		}
	}
	return best, ok
}

// HasReplicaHeadroom reports whether a background replica of size bytes can be
// stored on tiers without evicting existing entries and while leaving at least
// 20% free capacity on an eligible tier after alreadyAssigned bytes.
func HasReplicaHeadroom(tiers []TierState, size, alreadyAssigned int64) bool {
	if size < 0 {
		return false
	}
	maxSize, ok := ReplicaTargetMaxSize(tiers, alreadyAssigned)
	return ok && size <= maxSize
}

func tierReplicaHeadroom(t TierState, alreadyAssigned int64) (int64, bool) {
	if t.Capacity <= 0 || t.Used < 0 || alreadyAssigned < 0 {
		return 0, false
	}
	free := t.Capacity - t.Used
	floor := t.Capacity / 5
	if free < floor {
		return 0, false
	}
	room := free - floor
	if room < alreadyAssigned {
		return 0, false
	}
	return room - alreadyAssigned, true
}

// Reach is where guests may go besides the internet, and where they may not although
// it looks like the internet. What Allow names wins. Private networks, and those
// that the machine itself is in, need not be in Block. Guests have no IPv6.
type Reach struct {
	Allow []netip.Prefix `json:"allow,omitempty"`
	Block []netip.Prefix `json:"block,omitempty"`
	// AllowProxy permits guests to reach only this single IPv4 TCP proxy
	// endpoint without adding its host to Allow. Explicit Block entries and
	// host restrictions still apply.
	AllowProxy *netip.AddrPort `json:"allow_proxy,omitempty"`
}

// Proxy is how guests reach the internet where no other way leads there.
type Proxy struct {
	URL string `json:"url"`
	// Direct lists names and networks that are reached without it.
	Direct []string `json:"direct,omitempty"`
}

// Environment returns the variables that programs look for.
func (p Proxy) Environment() []string {
	var direct []string
	seen := map[string]bool{}
	add := func(list string) {
		for item := range strings.SplitSeq(list, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			key := strings.ToLower(item)
			if seen[key] {
				continue
			}
			seen[key] = true
			direct = append(direct, item)
		}
	}
	for _, base := range []string{"localhost", "127.0.0.1", "::1", CacheHost} {
		add(base)
	}
	for _, d := range p.Direct {
		add(d)
	}
	joined := strings.Join(direct, ",")
	return []string{
		"http_proxy=" + p.URL, "https_proxy=" + p.URL, "no_proxy=" + joined,
		"HTTP_PROXY=" + p.URL, "HTTPS_PROXY=" + p.URL, "NO_PROXY=" + joined,
	}
}

// ImageSpec is an image the machine should have ready. Linux and Windows images
// come from one machine, are signed by the server and copied by the others; macOS
// images are prepared by each Mac for itself.
type ImageSpec struct {
	Name     string   `json:"name"`
	Platform Platform `json:"platform"`
	// Digest is the build to have. Empty while there is none, and for images
	// that machines prepare by themselves.
	Digest string `json:"digest,omitempty"`
	Size   int64  `json:"size,omitempty"`
	// Manifest is the JSON of an ImageManifest, and Signature the server's
	// signature over it.
	Manifest  string       `json:"manifest,omitempty"`
	Signature string       `json:"signature,omitempty"`
	Sources   []BlobSource `json:"sources,omitempty"`
	// Build asks this machine for a new build. It goes on using Digest until the
	// new one is announced.
	Build *ImageBuild `json:"build,omitempty"`
}

// ImageBuild is how to make an image. Each Mac always has one for macOS images,
// and makes a new image when the ID is not that of the one it has.
type ImageBuild struct {
	ID string `json:"id"` // new for each attempt
	// Source is a cloud image (Linux) or a registry reference (macOS).
	Source string `json:"source"`
	// Provision is a script that runs as root at the end.
	Provision string `json:"provision,omitempty"`
	// CA holds more certificates to trust, in PEM form. For Linux and macOS images.
	CA string `json:"ca,omitempty"`
	// Proxy is for downloads during the build. It does not stay in the image.
	Proxy *Proxy `json:"proxy,omitempty"`
}

// CanBuild reports whether a machine with this room can build a Linux image.
func CanBuild(room Resources) bool { return room.CPU >= 2 && room.MemoryMiB >= 2<<10 }

// ImageManifest says what is in an image. Its digest is that of the disk.
type ImageManifest struct {
	Name          string    `json:"name"`
	Platform      Platform  `json:"platform"`
	Digest        string    `json:"digest"`
	Size          int64     `json:"size"` // bytes to copy
	DiskGiB       int64     `json:"disk_gib"`
	RunnerVersion string    `json:"runner_version"`
	Source        string    `json:"source"`
	SourceDigest  string    `json:"source_digest"`
	BuiltAt       time.Time `json:"built_at"`
}

// ImageBuiltRequest reports a finished or failed build, or an image that a
// person imported. The disk is in the machine's blob store.
type ImageBuiltRequest struct {
	Build    string         `json:"build,omitempty"` // empty: imported
	Manifest *ImageManifest `json:"manifest,omitempty"`
	Error    string         `json:"error,omitempty"`
}

// InstancePhase is what an agent observes about a VM.
type InstancePhase string

const (
	PhaseBooting InstancePhase = "booting" // VM created, guest not heard from
	PhaseReady   InstancePhase = "ready"   // guest waits for an assignment
	PhaseRunning InstancePhase = "running" // assignment handed over
	PhaseExited  InstancePhase = "exited"  // the runner ended; the VM may be removed
	PhaseFailed  InstancePhase = "failed"  // the VM is unusable
)

// Ended reports whether nothing more will happen in the VM.
func (p InstancePhase) Ended() bool { return p == PhaseExited || p == PhaseFailed }

// InstanceSpec is a VM the agent should have. An instance the agent has and the
// server does not list must be destroyed.
type InstanceSpec struct {
	ID        string     `json:"id"`
	Purpose   Purpose    `json:"purpose"`
	Size      string     `json:"size"`
	Platform  Platform   `json:"platform"`
	Resources Resources  `json:"resources"`
	GPU       GPURequest `json:"gpu,omitzero"`
	Image     string     `json:"image"`
	// BootSeconds is how long the guest may take to report. Then it counts as
	// failed.
	BootSeconds int64 `json:"boot_seconds"`
	// Assignment is nil until the server knows that the guest is ready.
	Assignment *Assignment `json:"assignment,omitempty"`
}

// Assignment turns a ready VM into a runner for exactly one job.
type Assignment struct {
	// ID lets an agent that restarted accept a replay of this assignment only.
	ID     string            `json:"id,omitempty"`
	GitHub *GitHubAssignment `json:"github,omitempty"`
	GitLab *GitLabAssignment `json:"gitlab,omitempty"`
	// MaxSeconds is the longest the VM may live after it got the assignment.
	MaxSeconds int64 `json:"max_seconds"`
}

// GitHubAssignment starts GitHub's runner.
type GitHubAssignment struct {
	JITConfig Secret `json:"jit_config"`
	ServerURL string `json:"server_url"` // https://github.com or a GHES address
	// AllowForks lets pull requests from other repositories run.
	AllowForks bool `json:"allow_forks"`
	// WaitedSeconds is how long the job had waited when it got this VM, or 0 if
	// nobody can say which job that will be.
	WaitedSeconds int64 `json:"waited_seconds"`
}

// GitLabAssignment lets gitlab-runner in over SSH.
type GitLabAssignment struct {
	AuthorizedKey string `json:"authorized_key"`
}

// InstanceStatus is what the agent observes about one VM.
type InstanceStatus struct {
	ID      string        `json:"id"`
	Phase   InstancePhase `json:"phase"`
	Message string        `json:"message,omitempty"`
	ReadyAt time.Time     `json:"ready_at,omitzero"`
	Runner  string        `json:"runner_version,omitempty"`
	Job     *JobReport    `json:"job,omitempty"`
	Result  *RunResult    `json:"result,omitempty"`
	// Listening is set once GitHub's runner waits for its job, or the SSH server
	// for GitLab's.
	Listening bool `json:"listening,omitempty"`
	// AssignmentReceived is set once the agent has received an assignment for
	// this VM, even before the guest fetches it.
	AssignmentReceived bool `json:"assignment_received,omitempty"`
}

// JobReport is what the job-started hook saw. The hook runs before any code
// from the repository, so the first report can be believed.
type JobReport struct {
	Repository     string    `json:"repository"`
	RepositoryID   string    `json:"repository_id,omitempty"`
	HeadRepository string    `json:"head_repository,omitempty"` // of a pull request
	Event          string    `json:"event"`
	Ref            string    `json:"ref,omitempty"`
	DefaultBranch  string    `json:"default_branch,omitempty"`
	RunID          string    `json:"run_id,omitempty"`
	RunAttempt     string    `json:"run_attempt,omitempty"`
	Job            string    `json:"job,omitempty"`
	Workflow       string    `json:"workflow,omitempty"`
	StartedAt      time.Time `json:"started_at"`
	Refused        string    `json:"refused,omitempty"` // why the job was not allowed
}

// Fork reports whether the job runs code from another repository.
func (j JobReport) Fork() bool {
	head := strings.TrimSpace(j.HeadRepository)
	if head == "" {
		return false
	}
	if strings.EqualFold(head, "unknown") {
		return true
	}
	return !strings.EqualFold(head, strings.TrimSpace(j.Repository))
}

// RunResult is what is known once a runner ended.
type RunResult struct {
	ExitCode      int       `json:"exit_code"`
	EndedAt       time.Time `json:"ended_at"`
	PeakMemoryMiB int64     `json:"peak_memory_mib,omitempty"`
	AvgCPUMilli   int       `json:"avg_cpu_milli,omitempty"`
	CacheHits     int       `json:"cache_hits,omitempty"`
	CacheMisses   int       `json:"cache_misses,omitempty"`
}

// TunnelOffer asks the agent to open /agent/v1/tunnels/{id} and join it to a
// port of one of its guests.
type TunnelOffer struct {
	ID       string `json:"id"`
	Instance string `json:"instance"`
	Port     int    `json:"port"`
}
