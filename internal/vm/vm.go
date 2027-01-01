// Package vm defines what a hypervisor backend does for the agent. The backends
// live in the packages below it.
package vm

import (
	"context"
	"errors"
	"net"

	"github.com/Aero123421/runherd/internal/api"
)

// Spec is a VM to start.
type Spec struct {
	ID        string
	Platform  api.Platform
	Resources api.Resources
	GPU       api.GPURequest
	Image     string // name, as in api.ImageSpec
	// Bootstrap and GuestBinary go into the VM on a read-only medium labelled
	// RUNHERD, as bootstrap.json and runherd-guest (runherd-guest.exe). The image
	// itself only knows how to find and start that program, so agent and helper
	// always have the same version. The backend fills in Bootstrap.Network when
	// its guests need static addresses.
	Bootstrap   api.Bootstrap
	GuestBinary string
}

// State is what a backend knows about one VM.
type State struct {
	ID      string
	Running bool
	Written int64 // how much of the machine's disk it has taken since it started
}

// Disk is a raw file to attach read-only.
type Disk struct {
	Serial string // up to 20 letters and digits; how the guest finds the disk
	Path   string
}

// ErrUnsupported means the backend or the guest cannot do this.
var ErrUnsupported = errors.New("not supported here")

// ErrAttached means the disk is confirmed attached to the VM even though the
// attach call returned an error (for example, context cancellation). Callers
// must keep the backing file pinned and its volume slot reserved.
var ErrAttached = errors.New("disk is attached")

// ErrAttachUncertain means the backend could not confirm whether the disk is
// attached or whether leftover attach state was cleaned up. Callers must keep
// the backing file pinned and its volume slot reserved, and retry through the
// backend rather than assuming the disk is attached or absent.
var ErrAttachUncertain = errors.New("disk attachment is uncertain")

// Backend drives one hypervisor on this machine.
//
// VMs outlive the agent: a restarted agent finds them through List and goes on.
// Methods may be called at the same time for different VMs, never for the same.
type Backend interface {
	Name() string
	// Probe reports what the machine can run. The error is for people and says
	// what to install or enable.
	Probe(ctx context.Context) (api.BackendFacts, error)
	// Listen opens a port that only guests can reach, and returns the address
	// guests should use, such as http://10.213.0.1:7470.
	Listen(ctx context.Context, port int) (net.Listener, string, error)
	// Configure sets which networks guests may reach. It applies to running VMs as
	// well. The agent calls it at least twice a minute, so that rules come back when
	// another program has removed them, and follow the machine into other networks.
	Configure(ctx context.Context, r api.Reach) error
	// Start creates and boots a VM from a ready image. It returns once the VM
	// runs, not when its guest is up. On failure nothing is left behind.
	Start(ctx context.Context, s Spec) error
	// List returns all VMs of this agent, including ones that stopped.
	List(ctx context.Context) ([]State, error)
	// Destroy stops a VM without asking its guest and deletes everything about
	// it. It succeeds when there is no such VM.
	Destroy(ctx context.Context, id string) error
	// Attach adds a disk to a running VM, see api.BackendFacts.AttachDisk.
	Attach(ctx context.Context, id string, d Disk) error
	// Dial connects to a TCP port of a guest.
	Dial(ctx context.Context, id string, port int) (net.Conn, error)
	// Yield lowers the priority of all VMs while the owner uses the machine.
	Yield(ctx context.Context, yield bool) error
	// Images prepares what VMs boot from.
	Images() Images
}

// Console is a backend that knows what a VM prints on its serial console.
type Console interface {
	// Console returns the end of it, to explain why a VM has failed.
	Console(id string) string
}

// GPUs is a backend that exposes preconfigured pass-through GPU slots.
type GPUs interface {
	// GPUs returns healthy total GPU slots by class available for scheduling.
	// Slots that are quarantined or blocked by unverified recovery are omitted.
	GPUs() map[string]int
}

// Images keeps the images of one backend. All methods return at once; the work
// happens in the background.
type Images interface {
	// Want says which images this machine should have, and the key that signs
	// them: Images and SigningKey of the settings. Other images may be deleted
	// once no VM uses them.
	Want(s api.AgentSettings)
	// States reports how far each wanted image is.
	States() []api.ImageState
}

// ImageFiles are images that are files. internal/image provides them to backends
// that boot from a file.
type ImageFiles interface {
	Images
	// File returns the file behind an image, QCOW2 for Linux and VHDX for Windows,
	// and keeps it in place until release is called. VMs use it, or what a backend
	// converts it to, as the read-only base of their own disk. A file with other
	// content has another name.
	File(name string) (path string, release func(), err error)
}

// Build is a VM that prepares an image.
type Build struct {
	ID        string
	Platform  api.Platform
	Resources api.Resources
	Disk      string // QCOW2 file that the VM boots from and changes
	Seed      string // ISO file to attach read-only
	Console   string // file for what the VM prints on its serial console
}

// Builder is a backend that can prepare images.
type Builder interface {
	// Build boots a VM and returns once its guest has powered it off; a restart is
	// not the end. Disk then holds what the guest wrote, without what it discarded.
	// The VM gets its address by DHCP or from the seed, whatever Seed says, and has
	// the same access to the network as any other. When ctx ends, the VM is
	// destroyed.
	Build(ctx context.Context, b Build) error
}
