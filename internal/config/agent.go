package config

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/Aero123421/runherd/internal/vm"
)

var privateIPv4 = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
}

// Agent is agent.yaml.
type Agent struct {
	// Name is shown to people. Default: the host name.
	Name    string `yaml:"name,omitempty"`
	DataDir string `yaml:"data_dir,omitempty"`
	// Mode is dedicated (always work), shared (step aside while the owner uses
	// the machine) or schedule (work only during Hours).
	Mode  string `yaml:"mode,omitempty"`
	Hours Hours  `yaml:"hours,omitempty"`
	// Limits bound what all guests together may use. Zero means: everything
	// except a reserve for the machine itself.
	Limits Limits `yaml:"limits,omitempty"`
	// CPURatio is how many guest CPUs may share one real one. Default: 2, because
	// most jobs wait for disk and network much of the time, but 1 with Limits.CPU.
	CPURatio float64 `yaml:"cpu_ratio,omitempty"`
	// VMDir holds the disks of running VMs. It must be on an SSD.
	VMDir string `yaml:"vm_dir,omitempty"`
	// Nested lets guests use hardware virtualization themselves, as Android
	// emulators do. It gives a hostile guest more to attack.
	Nested bool `yaml:"nested,omitempty"`
	// GPUs opts preconfigured Linux VFIO IOMMU groups into dedicated QEMU
	// passthrough. Runherd never binds, unbinds, or modifies host GPU devices.
	GPUs    []GPU        `yaml:"gpus,omitempty"`
	Cache   AgentCache   `yaml:"cache,omitempty"`
	Peer    Peer         `yaml:"peer,omitempty"`
	Network AgentNetwork `yaml:"network,omitempty"`
	Shared  Shared       `yaml:"shared,omitempty"`
	// Proxy is for downloads from the internet. Default: as in the environment.
	Proxy string `yaml:"proxy,omitempty"`
	Log   Log    `yaml:"log,omitempty"`
}

// Limits bound the resources guests may use.
type Limits struct {
	CPU    int   `yaml:"cpu,omitempty"`
	Memory Bytes `yaml:"memory,omitempty"`
	Disk   Bytes `yaml:"disk,omitempty"`
	VMs    int   `yaml:"vms,omitempty"`
}

// GPU opts one preconfigured Linux VFIO IOMMU group into dedicated QEMU
// passthrough. Operators must bind every function in the group to vfio-pci
// before starting the agent.
type GPU struct {
	// ID is an optional stable local slot name (defaults to the first BDF).
	ID string `yaml:"id,omitempty"`
	// Class names the GPU model/pool matched by sizes.<name>.gpu.class.
	Class string `yaml:"class"`
	// Devices lists every non-bridge PCI BDF (domain:bus:slot.func) in the
	// GPU's IOMMU group.
	Devices []string `yaml:"devices"`
	// VendorDevice optionally pins the expected PCI vendor:device ID of the
	// primary function (for example "10de:2684").
	VendorDevice string `yaml:"vendor_device,omitempty"`
}

var (
	pciBDFPattern       = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)
	vendorDevicePattern = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{4}$`)
)

// AgentCache is where cached data lives on this machine.
type AgentCache struct {
	// Tiers default to one directory in DataDir. Data lands on the first SSD
	// tier and moves to an HDD tier when it is not used for a while.
	Tiers []Tier `yaml:"tiers,omitempty"`
	// DemoteAfter is how long unused data stays on the SSD while an HDD tier
	// has room.
	DemoteAfter Duration `yaml:"demote_after,omitempty"`
}

// Tier is one directory for cached data.
type Tier struct {
	Path string `yaml:"path"`
	Kind string `yaml:"kind,omitempty"` // auto, ssd, hdd
	// Max is how much of the disk to use. Default: 40% of an SSD and 90% of an
	// HDD; in mode shared 10%, but no more than 50GiB.
	Max Bytes `yaml:"max,omitempty"`
}

// Peer serves cached blobs to the other machines.
type Peer struct {
	Listen string `yaml:"listen,omitempty"` // "off" disables it
	URL    string `yaml:"url,omitempty"`    // when others reach it by another address
}

// AgentNetwork is the guests' private network.
type AgentNetwork struct {
	// Subnet is the network of the guests. Linux cuts it into one small network
	// per guest, Windows uses it as a whole, and macOS chooses one by itself. It
	// must not overlap with a network the machine is in. VMs that run while it is
	// changed are ended.
	Subnet string `yaml:"subnet,omitempty"`
	// DNS servers to ask on behalf of guests. Default: the machine's own.
	DNS []string `yaml:"dns,omitempty"`
	// Unprotected runs guests even when this machine cannot keep them away from
	// the local network. Only for isolated machines and trusted jobs. Linux can
	// always do it, so there it has no effect.
	Unprotected bool `yaml:"unprotected,omitempty"`
}

// Shared tunes mode: shared.
type Shared struct {
	// IdleAfter is how long the owner must be away before the machine takes jobs.
	IdleAfter Duration `yaml:"idle_after,omitempty"`
	// OnBattery allows work on battery power.
	OnBattery bool `yaml:"on_battery,omitempty"`
}

// LoadAgent reads path. A missing file is fine when it is the default one:
// everything has a default.
func LoadAgent(path string) (Agent, error) {
	var c Agent
	err := load(path, &c)
	if errors.Is(err, os.ErrNotExist) && path == DefaultFile("agent") {
		err = nil
	}
	if err != nil {
		return c, err
	}
	if err := c.Finish(); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Finish fills in defaults and checks the result. Call it after changing fields
// from command line flags.
func (c *Agent) Finish() error {
	return c.FinishForOS(runtime.GOOS)
}

// FinishForOS applies platform-specific agent defaults and checks for the
// selected preflight target. Normal startup uses Finish on the current host.
func (c *Agent) FinishForOS(goos string) error {
	if c.Name == "" {
		c.Name, _ = os.Hostname()
		c.Name, _, _ = strings.Cut(c.Name, ".")
	}
	if c.DataDir == "" {
		c.DataDir = DefaultDir("agent")
	}
	if c.Mode == "" {
		c.Mode = "dedicated"
		if !c.Hours.Always() {
			c.Mode = "schedule"
		}
	}
	if c.CPURatio == 0 {
		c.CPURatio = 2
		if c.Limits.CPU > 0 {
			c.CPURatio = 1 // guests get no more CPUs than the limit says
		}
	}
	if c.VMDir == "" {
		c.VMDir = filepath.Join(c.DataDir, "vms")
	}
	if len(c.Cache.Tiers) == 0 {
		c.Cache.Tiers = []Tier{{Path: filepath.Join(c.DataDir, "cache")}}
	}
	for i := range c.Cache.Tiers {
		if c.Cache.Tiers[i].Kind == "" {
			c.Cache.Tiers[i].Kind = "auto"
		}
	}
	if c.Cache.DemoteAfter == 0 {
		c.Cache.DemoteAfter = Duration(3 * Day)
	}
	if c.Peer.Listen == "" {
		c.Peer.Listen = ":7444"
	}
	if c.Network.Subnet == "" && goos != "darwin" {
		c.Network.Subnet = "10.213.0.0/16"
	}
	if c.Shared.IdleAfter == 0 {
		c.Shared.IdleAfter = Duration(5 * 60 * 1e9)
	}
	for i := range c.GPUs {
		if c.GPUs[i].ID == "" && len(c.GPUs[i].Devices) > 0 {
			c.GPUs[i].ID = strings.ReplaceAll(c.GPUs[i].Devices[0], ":", "-")
		}
	}
	c.Log.setDefaults()
	if err := c.validate(goos); err != nil {
		return err
	}
	if c.Peer.URL != "" {
		c.Peer.URL = strings.TrimRight(c.Peer.URL, "/")
	}
	return nil
}

func (c *Agent) validate(goos string) error {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	errs = append(errs, c.Log.validate(),
		oneOf("mode", c.Mode, "dedicated", "shared", "schedule"))
	if c.Name == "" {
		bad("name: this machine has no host name, set one")
	}
	if c.Mode == "schedule" && c.Hours.Always() {
		bad("hours: mode schedule needs a schedule, such as \"mon-fri 19:00-08:00\"")
	}
	if math.IsNaN(c.CPURatio) || math.IsInf(c.CPURatio, 0) || c.CPURatio < 1 || c.CPURatio > 16 {
		bad("cpu_ratio: must be between 1 and 16")
	}
	if c.Limits.CPU < 0 || c.Limits.Memory < 0 || c.Limits.Disk < 0 || c.Limits.VMs < 0 {
		bad("limits: must not be negative")
	}
	seen := map[string]bool{}
	for i, t := range c.Cache.Tiers {
		errs = append(errs, oneOf(fmt.Sprintf("cache.tiers[%d].kind", i), t.Kind, "auto", "ssd", "hdd"))
		if !filepath.IsAbs(t.Path) {
			bad("cache.tiers[%d].path: must be an absolute path", i)
		}
		if t.Max < 0 {
			bad("cache.tiers[%d].max: must not be negative", i)
		}
		if p := filepath.Clean(t.Path); seen[p] {
			bad("cache.tiers[%d].path: %s is listed twice", i, p)
		} else {
			seen[p] = true
		}
	}
	if c.Cache.DemoteAfter <= 0 || c.Cache.DemoteAfter > maxDuration {
		bad("cache.demote_after: must be positive and at most 36500d")
	}
	if c.Shared.IdleAfter <= 0 || c.Shared.IdleAfter > maxDuration {
		bad("shared.idle_after: must be positive and at most 36500d")
	}
	if c.Peer.Listen != "off" {
		if err := validateListen("peer.listen", c.Peer.Listen); err != nil {
			errs = append(errs, err)
		}
	}
	if c.Peer.URL != "" {
		if _, err := parseOriginURL(c.Peer.URL, false); err != nil {
			bad("peer.url: %v", err)
		}
	}
	if c.Proxy != "" {
		if err := validateOutboundProxy("proxy", c.Proxy); err != nil {
			errs = append(errs, err)
		}
	}
	if p, err := netip.ParsePrefix(c.Network.Subnet); c.Network.Subnet != "" && (err != nil || !p.Addr().Is4() || p.Bits() > 24 || p != p.Masked() || !vm.Within(p, privateIPv4)) {
		bad("network.subnet: %q must be a private IPv4 network of at least /24, such as 10.213.0.0/16", c.Network.Subnet)
	}
	for i, d := range c.Network.DNS {
		if a, err := netip.ParseAddr(d); err != nil || a.IsUnspecified() || a.IsMulticast() {
			bad("network.dns[%d]: %q is not an IP address", i, d)
		}
	}
	if len(c.GPUs) > 0 {
		if goos != "linux" {
			bad("gpus: GPU passthrough is only supported on Linux QEMU hosts")
		}
		if c.Mode != "dedicated" {
			bad("gpus: GPU passthrough requires mode: dedicated")
		}
		if len(c.GPUs) > 1 {
			bad("gpus: only one dedicated GPU group per host is supported")
		}
		seenIDs := map[string]bool{}
		seenBDFs := map[string]bool{}
		for i, g := range c.GPUs {
			where := fmt.Sprintf("gpus[%d]", i)
			if !labelPattern.MatchString(g.Class) {
				bad("%s.class: must have 1 to 40 lower case letters, digits, dots, dashes and underscores", where)
			}
			if g.ID != "" {
				if !labelPattern.MatchString(g.ID) {
					bad("%s.id: must have 1 to 40 lower case letters, digits, dots, dashes and underscores", where)
				} else if seenIDs[g.ID] {
					bad("%s.id: %q is listed twice", where, g.ID)
				} else {
					seenIDs[g.ID] = true
				}
			}
			if len(g.Devices) == 0 {
				bad("%s.devices: list at least one PCI BDF such as 0000:01:00.0", where)
			} else if len(g.Devices) > 8 {
				bad("%s.devices: at most 8 PCI functions are supported per GPU slot, got %d", where, len(g.Devices))
			}
			for j, bdf := range g.Devices {
				if !pciBDFPattern.MatchString(bdf) {
					bad("%s.devices[%d]: %q must be a lower case PCI BDF such as 0000:01:00.0", where, j, bdf)
				} else if seenBDFs[bdf] {
					bad("%s.devices[%d]: %s is listed twice", where, j, bdf)
				} else {
					seenBDFs[bdf] = true
				}
			}
			if g.VendorDevice != "" && !vendorDevicePattern.MatchString(g.VendorDevice) {
				bad("%s.vendor_device: %q must look like 10de:2684", where, g.VendorDevice)
			}
		}
	}
	return errors.Join(errs...)
}
