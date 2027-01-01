package api

import "time"

// The admin API serves the CLI, the web interface and the GitLab plugin.

// Role is what a user or token may do. Each role includes the ones before it.
type Role string

const (
	RoleViewer   Role = "viewer"   // see everything except secrets
	RoleOperator Role = "operator" // stop, reduce and resume work
	RoleAdmin    Role = "admin"    // add machines, credentials, users; change settings
	// RoleGitLab may only manage GitLab instances. It includes nothing else.
	RoleGitLab Role = "gitlab"
)

var roleRank = map[Role]int{RoleViewer: 1, RoleOperator: 2, RoleAdmin: 3}

// Allows reports whether a holder of r may do what needs want.
func (r Role) Allows(want Role) bool {
	if r == want {
		return true
	}
	return roleRank[r] > 0 && roleRank[want] > 0 && roleRank[r] >= roleRank[want]
}

// Valid reports whether r is a known role.
func (r Role) Valid() bool { return roleRank[r] > 0 || r == RoleGitLab }

// Overview is the state of the whole installation.
type Overview struct {
	Version  string       `json:"version"`
	Paused   *Pause       `json:"paused,omitempty"`
	Machines []Machine    `json:"machines"`
	Targets  []Target     `json:"targets"`
	Queued   int          `json:"queued"`
	Running  int          `json:"running"`
	Problems []Problem    `json:"problems,omitempty"`
	Cache    CacheSummary `json:"cache"`
}

// Pause stops new work everywhere. Running jobs go on.
type Pause struct {
	By     string    `json:"by"`
	Reason string    `json:"reason,omitempty"`
	At     time.Time `json:"at"`
}

// Problem is something a person should look at, with what to do about it.
type Problem struct {
	Subject string    `json:"subject"` // machine, target or job it is about
	Message string    `json:"message"`
	Fix     string    `json:"fix,omitempty"`
	Since   time.Time `json:"since"`
}

// Machine is an enrolled agent.
type Machine struct {
	ID           string            `json:"id"`
	Name         string            `json:"name"`
	Labels       map[string]string `json:"labels,omitempty"`
	Online       bool              `json:"online"`
	LastSeen     time.Time         `json:"last_seen"`
	Drained      bool              `json:"drained"`
	DrainReason  string            `json:"drain_reason,omitempty"`
	RestingSince time.Time         `json:"resting_since,omitzero"` // a VM failed there before it had a job
	RestingUntil time.Time         `json:"resting_until,omitzero"`
	RestReason   string            `json:"rest_reason,omitempty"` // how it failed
	// NoGitHubSince is set while runners in VMs there do not get through to GitHub.
	NoGitHubSince time.Time  `json:"no_github_since,omitzero"`
	Facts         Facts      `json:"facts"`
	State         AgentState `json:"state"`
	Used          Resources  `json:"used"`
	Instances     int        `json:"instances"`
}

// Target is a GitHub repository, organization or enterprise that sends jobs here,
// or the GitLab connection.
type Target struct {
	ID      string    `json:"id"`
	Kind    string    `json:"kind"` // github, gitlab
	Name    string    `json:"name"`
	URL     string    `json:"url"`
	Paused  bool      `json:"paused"`
	Labels  []string  `json:"labels"` // what to write after runs-on
	Queued  int       `json:"queued"`
	Running int       `json:"running"`
	Error   string    `json:"error,omitempty"`
	ErrorAt time.Time `json:"error_at,omitzero"`
}

// JobState is where a job is.
type JobState string

const (
	JobQueued    JobState = "queued"    // offered by GitHub, no room yet
	JobAssigned  JobState = "assigned"  // ours, waiting for its VM
	JobRunning   JobState = "running"   //
	JobEnding    JobState = "ending"    // its VM is gone, but GitHub has yet to notice; only in Job
	JobCompleted JobState = "completed" // see Result
)

// Job is one CI job.
type Job struct {
	ID         string    `json:"id"`
	Target     string    `json:"target"`
	Host       string    `json:"host,omitempty"`
	Repo       string    `json:"repo"`
	Name       string    `json:"name"`
	Workflow   string    `json:"workflow,omitempty"`
	Event      string    `json:"event,omitempty"`
	URL        string    `json:"url,omitempty"`
	Label      string    `json:"label"`
	State      JobState  `json:"state"`
	Result     string    `json:"result,omitempty"`
	Instance   string    `json:"instance,omitempty"`
	Machine    string    `json:"machine,omitempty"`
	QueuedAt   time.Time `json:"queued_at"`
	AssignedAt time.Time `json:"assigned_at,omitzero"`
	StartedAt  time.Time `json:"started_at,omitzero"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
}

// JobDetail is a job with everything that explains its state.
type JobDetail struct {
	Job
	// Waiting says why the job has not started, one line per machine.
	Waiting []string   `json:"waiting,omitempty"`
	VM      *Instance  `json:"vm,omitempty"`
	Report  *JobReport `json:"report,omitempty"`
	Outcome *RunResult `json:"outcome,omitempty"`
}

// InstanceState is where a VM is in its life, seen from the server.
type InstanceState string

const (
	InstancePending  InstanceState = "pending"  // no machine yet
	InstanceBooting  InstanceState = "booting"  // placed on a machine
	InstanceReady    InstanceState = "ready"    // guest waits
	InstanceAssigned InstanceState = "assigned" // runner starting, no job seen yet
	InstanceRunning  InstanceState = "running"  // job started
	InstanceEnding   InstanceState = "ending"   // to be destroyed by its agent
	InstanceGone     InstanceState = "gone"     // destroyed
)

// Live reports whether the instance takes up room on a machine, or will.
func (s InstanceState) Live() bool { return s != InstanceGone }

// Instance is one VM.
type Instance struct {
	ID         string        `json:"id"`
	Purpose    Purpose       `json:"purpose"`
	Size       string        `json:"size"`
	Platform   Platform      `json:"platform"`
	Resources  Resources     `json:"resources"`
	GPU        GPURequest    `json:"gpu,omitzero"`
	Machine    string        `json:"machine,omitempty"` // name
	State      InstanceState `json:"state"`
	Reason     string        `json:"reason,omitempty"`
	Job        string        `json:"job,omitempty"`
	CreatedAt  time.Time     `json:"created_at"`
	ReadyAt    time.Time     `json:"ready_at,omitzero"`
	StartedAt  time.Time     `json:"started_at,omitzero"`
	FinishedAt time.Time     `json:"finished_at,omitzero"`
}

// CacheSummary is how much the cache holds.
type CacheSummary struct {
	Entries int         `json:"entries"`
	Bytes   int64       `json:"bytes"`
	Hits    int64       `json:"hits"`
	Misses  int64       `json:"misses"`
	Repos   []CacheRepo `json:"repos,omitempty"`
}

// CacheRepo is the cache of one repository.
type CacheRepo struct {
	Repo    string    `json:"repo"`
	Entries int       `json:"entries"`
	Bytes   int64     `json:"bytes"`
	UsedAt  time.Time `json:"used_at"`
}

// Token is an API token without its secret.
type Token struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Role      Role      `json:"role"`
	Targets   []string  `json:"targets,omitempty"` // empty: all
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	UsedAt    time.Time `json:"used_at,omitzero"`
}

// CreateTokenRequest makes an API token.
type CreateTokenRequest struct {
	Name       string   `json:"name"`
	Role       Role     `json:"role"`
	Targets    []string `json:"targets,omitempty"`
	TTLSeconds int64    `json:"ttl_seconds,omitempty"`
}

// CreateTokenResponse shows the secret once.
type CreateTokenResponse struct {
	Token  Token  `json:"token"`
	Secret Secret `json:"secret"`
}

// CreateJoinRequest makes a token that lets machines enroll.
type CreateJoinRequest struct {
	Labels     map[string]string `json:"labels,omitempty"`
	TTLSeconds int64             `json:"ttl_seconds,omitempty"`
	Uses       int               `json:"uses,omitempty"`
}

// CreateJoinResponse is pasted into `runherd agent --join`.
type CreateJoinResponse struct {
	Join      Secret    `json:"join"`
	ExpiresAt time.Time `json:"expires_at"`
}

// UpdateMachineRequest changes what is set. Labels replaces all labels.
// LabelChanges sets keys to non-nil values and removes keys with nil values.
type UpdateMachineRequest struct {
	Labels       map[string]string  `json:"labels,omitzero"` // empty but not nil removes all
	LabelChanges map[string]*string `json:"label_changes,omitempty"`
	Drained      *bool              `json:"drained,omitempty"`
	Reason       string             `json:"reason,omitempty"`
}

// UpdateTargetRequest changes what is set.
type UpdateTargetRequest struct {
	Paused *bool  `json:"paused,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// ResolvePendingScaleSetRequest records the administrator-verified runner group
// for a pending GitHub scale set (RemoteID == -1) so reconciliation can check
// that group without adopting, updating, or deleting any remote scale set.
type ResolvePendingScaleSetRequest struct {
	Target    string `json:"target"` // target ID or name
	Label     string `json:"label"`
	Group     string `json:"group,omitempty"`
	Confirmed bool   `json:"confirmed"`
}

// Size is a label with its shape and whether it can be used right now.
type Size struct {
	Name      string     `json:"name"`
	Platform  Platform   `json:"platform"`
	Resources Resources  `json:"resources"`
	GPU       GPURequest `json:"gpu,omitzero"`
	Image     string     `json:"image"`
	Machines  int        `json:"machines"` // that could run it
	Problem   string     `json:"problem,omitempty"`
}

// Image is one build of an image, or one that machines prepare by themselves.
type Image struct {
	ID        string         `json:"id,omitempty"`
	Name      string         `json:"name"`
	Platform  Platform       `json:"platform"`
	Active    bool           `json:"active"`
	Usable    bool           `json:"usable,omitempty"` // not active, but a machine has it, so it can be activated
	Manifest  *ImageManifest `json:"manifest,omitempty"`
	BuiltOn   string         `json:"built_on,omitempty"` // machine
	CreatedAt time.Time      `json:"created_at,omitzero"`
	Machines  []ImageMachine `json:"machines,omitempty"`
}

// ImageMachine is how far an image is on one machine.
type ImageMachine struct {
	Machine string `json:"machine"`
	Phase   string `json:"phase"`
	Message string `json:"message,omitempty"`
}

// WhoAmI describes the caller.
type WhoAmI struct {
	Name    string   `json:"name"`
	Role    Role     `json:"role"`
	Targets []string `json:"targets,omitempty"`

	// Only for machines: what jobs may ask for, and what the machine has last said
	// about its room for them.
	Sizes []Size         `json:"sizes,omitempty"`
	Room  Resources      `json:"room,omitzero"`
	GPUs  map[string]int `json:"gpus,omitempty"`
}

// LeaderInfo describes the server that last claimed leadership on a shared
// database. It is an advisory hint, not a fencing lock: the database lock and
// lead.token remain authoritative.
type LeaderInfo struct {
	Hostname string    `json:"hostname,omitempty"`
	APIURL   string    `json:"api_url,omitempty"`
	UIURL    string    `json:"ui_url,omitempty"`
	Mode     string    `json:"mode,omitempty"` // "normal" or "recovery"
	Since    time.Time `json:"since,omitzero"`
	// Stale is true when the recorded leader metadata does not match the
	// current fencing token (for example after an older server took over).
	Stale bool `json:"stale,omitempty"`
}

// LeaderStatus reports whether this server leads and, when it stands by, what
// the shared database says about the active leader.
type LeaderStatus struct {
	Role          string      `json:"role"` // "leader" or "standby"
	Leader        *LeaderInfo `json:"leader,omitempty"`
	ProbeFallback string      `json:"probe_fallback,omitempty"`
}

// PurgeResponse says how much was dropped.
type PurgeResponse struct {
	Entries int64 `json:"entries"`
}

// AuditVerifyResponse says whether the audit log is intact.
type AuditVerifyResponse struct {
	Checked int64  `json:"checked"`
	Problem string `json:"problem,omitempty"`
}

// App is a connected GitHub App without its key.
type App struct {
	ID       string `json:"id,omitempty"` // empty: from the configuration file
	Name     string `json:"name"`
	URL      string `json:"url"`
	ClientID string `json:"client_id"`
	Slug     string `json:"slug,omitempty"`
	// InstallURL is the page at GitHub where people choose what the App may serve.
	InstallURL string    `json:"install_url,omitempty"`
	Targets    int       `json:"targets"`
	Error      string    `json:"error,omitempty"` // why GitHub does not say where it is installed
	CreatedAt  time.Time `json:"created_at,omitzero"`
	// Disconnecting is true from the request to forget an App until its last job
	// has ended and nothing is left at GitHub.
	Disconnecting bool `json:"disconnecting,omitempty"`
}

// GitLabCacheResponse is what goes into gitlab-runner's [runners.cache.s3].
type GitLabCacheResponse struct {
	ServerAddress string `json:"server_address"`
	Bucket        string `json:"bucket"`
	Region        string `json:"region"`
	AccessKey     string `json:"access_key"`
	SecretKey     Secret `json:"secret_key"`
}

// ReasonRequest goes with operations worth explaining in the audit log.
type ReasonRequest struct {
	Reason string `json:"reason,omitempty"`
}

// AuditEvent is one line of the audit log. Each line's hash covers the previous
// one, so a removed or changed line shows.
type AuditEvent struct {
	Seq    int64          `json:"seq"`
	At     time.Time      `json:"at"`
	Actor  string         `json:"actor"`
	Action string         `json:"action"`
	Object string         `json:"object,omitempty"`
	Detail map[string]any `json:"detail,omitempty"`
	Prev   string         `json:"prev"`
	Hash   string         `json:"hash"`
}

// LoginLinkResponse opens the web interface once.
type LoginLinkResponse struct {
	URL       Secret    `json:"url"`
	ExpiresAt time.Time `json:"expires_at"`
}

// ConnectGitHubRequest connects a GitHub App that a person has just made. The
// server trades GitHub's code for the App's key, which nobody else gets to see.
type ConnectGitHubRequest struct {
	Name string `json:"name,omitempty"` // default: the one at GitHub
	URL  string `json:"url"`            // https://github.com or a GHES address
	Code Secret `json:"code"`           // works once and for an hour
}

// GitLabInstancesRequest asks for more VMs for gitlab-runner.
type GitLabInstancesRequest struct {
	Group         string `json:"group"` // name of the runner's autoscaler, separates fleets
	Size          string `json:"size"`
	Count         int    `json:"count"`
	AuthorizedKey string `json:"authorized_key"`
}

// GitLabInstance is a VM as the GitLab plugin sees it.
type GitLabInstance struct {
	ID       string        `json:"id"`
	State    InstanceState `json:"state"`
	Platform Platform      `json:"platform"`
	Usable   bool          `json:"usable"` // SSH key accepted
}

// UsageResponse summarizes completed GitHub jobs, dedicated VM time, optional
// hosted-runner reference costs, and GitLab VM-group time over a rolling window.
type UsageResponse struct {
	Window      string             `json:"window"`
	From        time.Time          `json:"from"`
	To          time.Time          `json:"to"`
	Truncated   bool               `json:"truncated,omitempty"`
	CoveredFrom time.Time          `json:"covered_from,omitzero"`
	Pricing     *UsagePricing      `json:"pricing,omitempty"`
	Total       UsageTotals        `json:"total"`
	Repos       []UsageRepo        `json:"repos"`
	OtherRepos  *UsageTotals       `json:"other_repos,omitempty"`
	Sizes       []UsageSize        `json:"sizes"`
	GitLab      []UsageGitLabGroup `json:"gitlab"`
	Overhead    *UsageOverhead     `json:"overhead,omitempty"`
}

// UsagePricing describes the active server.yaml reference pricing rules without
// exposing raw exclusion patterns that could name hidden repositories.
type UsagePricing struct {
	Currency           string            `json:"currency"`
	RoundToSeconds     int64             `json:"round_to_seconds"`
	MinDurationSeconds int64             `json:"min_duration_seconds"`
	Rates              map[string]string `json:"rates"`
}

// UsageTotals aggregates job, VM, and optional reference cost totals.
type UsageTotals struct {
	Repos                    int    `json:"repos"`
	Jobs                     int    `json:"jobs"`
	SucceededJobs            int    `json:"succeeded_jobs"`
	FailedJobs               int    `json:"failed_jobs"`
	CanceledJobs             int    `json:"canceled_jobs"`
	RefusedJobs              int    `json:"refused_jobs"`
	VMs                      int    `json:"vms"`
	ExecutionSeconds         int64  `json:"execution_seconds"`
	VMSeconds                int64  `json:"vm_seconds"`
	WaitSeconds              int64  `json:"wait_seconds"`
	BilledSeconds            int64  `json:"billed_seconds,omitempty"`
	CostMicros               int64  `json:"cost_micros,omitempty"`
	Cost                     string `json:"cost,omitempty"`
	UnpricedJobs             int    `json:"unpriced_jobs,omitempty"`
	UnpricedExecutionSeconds int64  `json:"unpriced_execution_seconds,omitempty"`
	ExcludedJobs             int    `json:"excluded_jobs,omitempty"`
}

// UsageRepo holds usage metrics for one repository on one GitHub origin host.
type UsageRepo struct {
	Repo             string `json:"repo"`
	Host             string `json:"host"`
	Jobs             int    `json:"jobs"`
	FailedJobs       int    `json:"failed_jobs"`
	VMs              int    `json:"vms"`
	ExecutionSeconds int64  `json:"execution_seconds"`
	VMSeconds        int64  `json:"vm_seconds"`
	AvgWaitSeconds   int64  `json:"avg_wait_seconds"`
	BilledSeconds    int64  `json:"billed_seconds,omitempty"`
	CostMicros       int64  `json:"cost_micros,omitempty"`
	Cost             string `json:"cost,omitempty"`
	UnpricedJobs     int    `json:"unpriced_jobs,omitempty"`
	PricingExcluded  bool   `json:"pricing_excluded,omitempty"`
}

// UsageSize breaks down visible GitHub usage by runs-on size name.
type UsageSize struct {
	Size             string `json:"size"`
	Jobs             int    `json:"jobs"`
	VMs              int    `json:"vms"`
	ExecutionSeconds int64  `json:"execution_seconds"`
	VMSeconds        int64  `json:"vm_seconds"`
	BilledSeconds    int64  `json:"billed_seconds,omitempty"`
	Rate             string `json:"rate,omitempty"`
	Priced           bool   `json:"priced,omitempty"`
	PricedJobs       int    `json:"priced_jobs,omitempty"`
	UnpricedJobs     int    `json:"unpriced_jobs,omitempty"`
	ExcludedJobs     int    `json:"excluded_jobs,omitempty"`
	CostMicros       int64  `json:"cost_micros,omitempty"`
	Cost             string `json:"cost,omitempty"`
}

// UsageGitLabGroup reports VM-level usage for a GitLab autoscaler group and size.
type UsageGitLabGroup struct {
	Group     string `json:"group"`
	Size      string `json:"size"`
	VMs       int    `json:"vms"`
	VMSeconds int64  `json:"vm_seconds"`
}

// UsageOverhead reports fleet-wide warm-pool and unassigned VM time for unscoped callers.
type UsageOverhead struct {
	WarmIdleSeconds     int64 `json:"warm_idle_seconds"`
	UnassignedVMSeconds int64 `json:"unassigned_vm_seconds"`
	UnassignedVMs       int   `json:"unassigned_vms"`
	FailedBeforeJobVMs  int   `json:"failed_before_job_vms"`
}
