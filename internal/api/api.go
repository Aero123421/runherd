// Package api defines everything that crosses a process boundary: the messages
// between the server, agents, guests and admin clients. It has no behaviour
// beyond small helpers, and it depends on nothing else in this module.
package api

import (
	"errors"
	"log/slog"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Secret is a string that is never printed. JSON carries the real value, so
// only put it into messages that travel over an authenticated channel.
type Secret string

const redacted = "[redacted]"

func (s Secret) String() string               { return redacted }
func (s Secret) GoString() string             { return redacted }
func (s Secret) LogValue() slog.Value         { return slog.StringValue(redacted) }
func (s Secret) Reveal() string               { return string(s) }
func (s Secret) MarshalText() ([]byte, error) { return []byte(s), nil }

// OS is an operating system, named as users write it.
type OS string

const (
	Linux   OS = "linux"
	MacOS   OS = "macos"
	Windows OS = "windows"
)

// Arch is a CPU architecture, named as GitHub names it.
type Arch string

const (
	X64   Arch = "x64"
	ARM64 Arch = "arm64"
)

// Platform is what a guest runs.
type Platform struct {
	OS   OS   `json:"os"`
	Arch Arch `json:"arch"`
}

func (p Platform) String() string { return string(p.OS) + "/" + string(p.Arch) }

// HostPlatform is the platform this process runs on.
func HostPlatform() Platform {
	p := Platform{OS: OS(runtime.GOOS), Arch: X64}
	if runtime.GOOS == "darwin" {
		p.OS = MacOS
	}
	if runtime.GOARCH == "arm64" {
		p.Arch = ARM64
	}
	return p
}

// Resources is the shape of a VM, or room on a machine.
type Resources struct {
	CPU             int   `json:"cpu"`
	CPUReserveMilli int   `json:"cpu_reserve_milli,omitempty"`
	MemoryMiB       int64 `json:"memory_mib"`
	DiskGiB         int64 `json:"disk_gib"`
}

// Add returns r + o.
func (r Resources) Add(o Resources) Resources {
	return Resources{
		CPU:             r.CPU + o.CPU,
		CPUReserveMilli: r.CPUReserveMilli + o.CPUReserveMilli,
		MemoryMiB:       r.MemoryMiB + o.MemoryMiB,
		DiskGiB:         r.DiskGiB + o.DiskGiB,
	}
}

// GPURequest asks for dedicated pass-through GPU devices of an optional class.
// It is kept separate from Resources so CPU/memory/disk accounting stays independent.
type GPURequest struct {
	Class string `json:"class,omitempty"`
	Count int    `json:"count,omitempty"`
}

// GiB writes an amount of memory for people, such as 8 GiB or 1.5 GiB.
func GiB(mib int64) string {
	return strings.TrimSuffix(strconv.FormatFloat(float64(mib)/1024, 'f', 1, 64), ".0") + " GiB"
}

// ErrNotLeader reports that a server rejected an operation before executing it
// because another server leads.
var ErrNotLeader = errors.New("no longer leader")

// Error is the body of every failed request.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	// RetryAfterSeconds is set when trying again later can help.
	RetryAfterSeconds int `json:"retry_after_seconds,omitempty"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Error codes shared by all endpoints.
const (
	CodeBadRequest   = "bad_request"
	CodeUnauthorized = "unauthorized"
	CodeRemoved      = "removed" // the machine that asks is not on record any more
	CodeForbidden    = "forbidden"
	CodeNotFound     = "not_found"
	CodeConflict     = "conflict"
	CodeNotLeader    = "not_leader"
	CodeUnavailable  = "unavailable"
	CodeUnsupported  = "unsupported" // not possible here, so do it another way
	CodeInternal     = "internal"
)

// Purpose says who an instance works for.
type Purpose string

const (
	PurposeWarm   Purpose = "warm" // booted ahead of time, not yet assigned
	PurposeGitHub Purpose = "github"
	PurposeGitLab Purpose = "gitlab"
)

// Timing bounds that both sides of a protocol must agree on.
const (
	// MaxPoll bounds every long poll.
	MaxPoll = 25 * time.Second
	// GuestPort is where an agent serves its guests, on the host-only address.
	GuestPort = 7470
	// ForwarderPort is where the guest helper serves the job's cache client,
	// on the guest's own address so that job containers can reach it.
	ForwarderPort = 7471
	// CacheHost resolves to the agent inside every guest.
	CacheHost = "cache.runherd.internal"
	// PeerBlobPath is where an agent serves blobs to other agents: the digest
	// follows. Answers support ranges.
	PeerBlobPath = "/peer/v1/blobs/"
	// TunnelProtocol is what a connection is upgraded to when it carries raw
	// bytes to or from a guest.
	TunnelProtocol = "runherd-tunnel"
)
