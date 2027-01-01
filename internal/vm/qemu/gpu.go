//go:build linux

package qemu

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

// gpuFS abstracts the Linux sysfs, /dev, and firmware paths inspected for VFIO
// passthrough so validation and health checks can be exercised against fake
// directories in tests without touching real hardware.
type ovmfPair struct {
	code string
	vars string
}

// maxGPUDevices bounds a single GPU slot to the 8 functions of one PCIe device
// slot (0x0.0 .. 0x0.7 on gpuport0).
const maxGPUDevices = 8

type gpuFS struct {
	sysfsPCI      string
	iommuGroups   string
	iommuDev      string
	vfioDevDir    string
	ovmfPairs     []ovmfPair
	checkTraverse bool
	requireChar   bool // enforce char-device mode for /dev/iommu and vfio cdevs
}

func defaultGPUFS() gpuFS {
	return gpuFS{
		sysfsPCI:      "/sys/bus/pci/devices",
		iommuGroups:   "/sys/kernel/iommu_groups",
		iommuDev:      "/dev/iommu",
		vfioDevDir:    "/dev/vfio/devices",
		ovmfPairs:     x86OVMFPairs,
		checkTraverse: os.Geteuid() == 0,
		requireChar:   true,
	}
}

// Common x86_64 split CODE/VARS UEFI firmware pairs on Debian/Ubuntu,
// Fedora/RHEL, and Arch. Standalone combined OVMF.fd images are excluded
// because QEMU requires matching pflash0/pflash1 firmware builds.
var x86OVMFPairs = []ovmfPair{
	{"/usr/share/OVMF/OVMF_CODE_4M.fd", "/usr/share/OVMF/OVMF_VARS_4M.fd"},
	{"/usr/share/OVMF/OVMF_CODE.fd", "/usr/share/OVMF/OVMF_VARS.fd"},
	{"/usr/share/edk2/ovmf/OVMF_CODE.fd", "/usr/share/edk2/ovmf/OVMF_VARS.fd"},
	{"/usr/share/edk2/x64/OVMF_CODE.4m.fd", "/usr/share/edk2/x64/OVMF_VARS.4m.fd"},
	{"/usr/share/edk2/x64/OVMF_CODE.fd", "/usr/share/edk2/x64/OVMF_VARS.fd"},
}

// gpuSlot tracks one configured dedicated VFIO IOMMU group on the host.
// All fields except cfg/id/class/devices are guarded by Backend.mu.
type gpuSlot struct {
	cfg              config.GPU
	id               string
	class            string
	devices          []string
	iommuGroup       string
	cdevs            []string
	inUseBy          string
	quarantined      bool
	quarantineReason string
}

// gpuAttach holds the open host descriptors passed into QEMU for one GPU VM.
// The privileged agent opens /dev/iommu and each VFIO cdev plus the ephemeral
// OVMF copies, so unprivileged QEMU never needs host device permissions or any
// chown/chmod on /dev/vfio/*.
type gpuAttach struct {
	iommu    *os.File
	devices  []*os.File
	ovmfCode *os.File // x86_64 only
	ovmfVars *os.File // x86_64 only (per-VM writable copy)
}

func (g *gpuAttach) close() {
	if g == nil {
		return
	}
	if g.iommu != nil {
		_ = g.iommu.Close()
	}
	for _, f := range g.devices {
		if f != nil {
			_ = f.Close()
		}
	}
	if g.ovmfCode != nil {
		_ = g.ovmfCode.Close()
	}
	if g.ovmfVars != nil {
		_ = g.ovmfVars.Close()
	}
}

func newGPUSlots(cfgs []config.GPU) []*gpuSlot {
	slots := make([]*gpuSlot, 0, len(cfgs))
	for _, cfg := range cfgs {
		id := cfg.ID
		if id == "" && len(cfg.Devices) > 0 {
			id = strings.ReplaceAll(cfg.Devices[0], ":", "-")
		}
		slots = append(slots, &gpuSlot{
			cfg:     cfg,
			id:      id,
			class:   cfg.Class,
			devices: slices.Clone(cfg.Devices),
		})
	}
	return slots
}

func checkVersionMin(text string, minMajor, minMinor int) error {
	line, _, _ := strings.Cut(text, "\n")
	var major, minor int
	if _, err := fmt.Sscanf(line, "QEMU emulator version %d.%d", &major, &minor); err != nil {
		return fmt.Errorf("cannot find the version of QEMU in %q", line)
	}
	if major < minMajor || major == minMajor && minor < minMinor {
		return fmt.Errorf("QEMU %d.%d is too old, version %d.%d or later is needed; use a newer release of the distribution", major, minor, minMajor, minMinor)
	}
	return nil
}

// validateGPUSlots verifies all configured VFIO groups strictly read-only.
// Runherd never loads modules, unbinds host drivers, or writes to sysfs or /dev.
func validateGPUSlots(fs gpuFS, arch api.Arch, cfgs []config.GPU) ([]*gpuSlot, error) {
	if len(cfgs) == 0 {
		return nil, nil
	}
	if len(cfgs) > 1 {
		return nil, errors.New("gpus: only one dedicated GPU group per host is supported")
	}
	var problems []error
	if err := checkIOMMUDevice(fs); err != nil {
		problems = append(problems, err)
	}
	if err := checkIOMMUGroupsActive(fs); err != nil {
		problems = append(problems, err)
	}
	if arch == api.X64 {
		if _, _, err := findOVMF(fs); err != nil {
			problems = append(problems, err)
		}
	}
	seenGroups := map[string]string{}
	slots := make([]*gpuSlot, 0, len(cfgs))
	for _, cfg := range cfgs {
		slot, err := validateSingleGPUSlot(fs, cfg)
		if err != nil {
			problems = append(problems, err)
			continue
		}
		if prev, dup := seenGroups[slot.iommuGroup]; dup {
			problems = append(problems, fmt.Errorf("gpu %s: IOMMU group %s overlaps with %s", slot.id, slot.iommuGroup, prev))
			continue
		}
		seenGroups[slot.iommuGroup] = slot.id
		slots = append(slots, slot)
	}
	if err := errors.Join(problems...); err != nil {
		return nil, err
	}
	return slots, nil
}

func checkIOMMUDevice(fs gpuFS) error {
	st, err := os.Stat(fs.iommuDev)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s is missing; Linux 6.6 or later with CONFIG_IOMMUFD is required for unprivileged VFIO GPU passthrough", fs.iommuDev)
	}
	if err != nil {
		return fmt.Errorf("cannot inspect %s: %w", fs.iommuDev, err)
	}
	if fs.requireChar && st.Mode()&os.ModeCharDevice == 0 {
		return fmt.Errorf("%s is not a character device", fs.iommuDev)
	}
	return nil
}

func checkIOMMUGroupsActive(fs gpuFS) error {
	entries, err := os.ReadDir(fs.iommuGroups)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s is missing; enable IOMMU (intel_iommu=on or amd_iommu=on) in firmware and kernel boot parameters", fs.iommuGroups)
	}
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", fs.iommuGroups, err)
	}
	if len(entries) == 0 {
		return fmt.Errorf("%s is empty; enable IOMMU in firmware and kernel boot parameters", fs.iommuGroups)
	}
	return nil
}

func validateSingleGPUSlot(fs gpuFS, cfg config.GPU) (*gpuSlot, error) {
	id := cfg.ID
	if id == "" && len(cfg.Devices) > 0 {
		id = strings.ReplaceAll(cfg.Devices[0], ":", "-")
	}
	if len(cfg.Devices) == 0 {
		return nil, fmt.Errorf("gpu %s: no PCI devices configured", id)
	}
	if len(cfg.Devices) > maxGPUDevices {
		return nil, fmt.Errorf("gpu %s: at most %d PCI functions are supported per GPU slot, got %d", id, maxGPUDevices, len(cfg.Devices))
	}
	var group string
	cdevs := make([]string, 0, len(cfg.Devices))
	listed := make(map[string]bool, len(cfg.Devices))
	for i, bdf := range cfg.Devices {
		listed[bdf] = true
		devDir := filepath.Join(fs.sysfsPCI, bdf)
		if _, err := os.Stat(devDir); err != nil {
			return nil, fmt.Errorf("gpu %s: PCI device %s is missing under %s: %w", id, bdf, fs.sysfsPCI, err)
		}
		vd, err := readVendorDevice(devDir)
		if err != nil {
			return nil, fmt.Errorf("gpu %s: PCI device %s: %w", id, bdf, err)
		}
		if vd == "ffff:ffff" || strings.HasPrefix(vd, "ffff:") || strings.HasSuffix(vd, ":ffff") {
			return nil, fmt.Errorf("gpu %s: PCI device %s is unresponsive (%s)", id, bdf, vd)
		}
		if i == 0 && cfg.VendorDevice != "" && vd != cfg.VendorDevice {
			return nil, fmt.Errorf("gpu %s: PCI device %s has vendor:device %s, expected %s", id, bdf, vd, cfg.VendorDevice)
		}
		driver, err := readDriverName(devDir)
		if err != nil {
			return nil, fmt.Errorf("gpu %s: PCI device %s is not bound to vfio-pci: %w", id, bdf, err)
		}
		if driver != "vfio-pci" {
			return nil, fmt.Errorf("gpu %s: PCI device %s is bound to %q, must be pre-bound to vfio-pci", id, bdf, driver)
		}
		devGroup, err := readIOMMUGroup(devDir)
		if err != nil {
			return nil, fmt.Errorf("gpu %s: PCI device %s has no IOMMU group: %w", id, bdf, err)
		}
		if group == "" {
			group = devGroup
		} else if devGroup != group {
			return nil, fmt.Errorf("gpu %s: PCI device %s is in IOMMU group %s, expected %s", id, bdf, devGroup, group)
		}
		cdev, err := readVFIOCharDev(fs, devDir)
		if err != nil {
			return nil, fmt.Errorf("gpu %s: PCI device %s: %w", id, bdf, err)
		}
		cdevs = append(cdevs, cdev)
	}
	// Ensure the primary function supports reset so a job cannot wedge the GPU
	// for subsequent VMs.
	resetPath := filepath.Join(fs.sysfsPCI, cfg.Devices[0], "reset")
	if _, err := os.Stat(resetPath); err != nil {
		return nil, fmt.Errorf("gpu %s: primary PCI device %s does not expose a sysfs reset file (%s)", id, cfg.Devices[0], resetPath)
	}
	// Whole-group completeness check: every non-bridge device in the IOMMU group
	// must be listed in cfg.Devices and bound to vfio-pci.
	groupDevsDir := filepath.Join(fs.iommuGroups, group, "devices")
	entries, err := os.ReadDir(groupDevsDir)
	if err != nil {
		return nil, fmt.Errorf("gpu %s: cannot inspect IOMMU group %s devices: %w", id, group, err)
	}
	for _, e := range entries {
		member := e.Name()
		memberDir := filepath.Join(fs.sysfsPCI, member)
		if isPCIBridge(memberDir) {
			continue
		}
		if !listed[member] {
			return nil, fmt.Errorf("gpu %s: IOMMU group %s contains unlisted non-bridge device %s", id, group, member)
		}
		driver, err := readDriverName(memberDir)
		if err != nil || driver != "vfio-pci" {
			return nil, fmt.Errorf("gpu %s: IOMMU group %s member %s is not bound to vfio-pci", id, group, member)
		}
	}
	return &gpuSlot{
		cfg:        cfg,
		id:         id,
		class:      cfg.Class,
		devices:    slices.Clone(cfg.Devices),
		iommuGroup: group,
		cdevs:      cdevs,
	}, nil
}

func readHexID(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s := strings.ToLower(strings.TrimSpace(string(b)))
	s = strings.TrimPrefix(s, "0x")
	if len(s) == 0 || len(s) > 4 {
		return "", fmt.Errorf("unexpected PCI ID %q in %s", strings.TrimSpace(string(b)), path)
	}
	return fmt.Sprintf("%04s", s), nil
}

func readVendorDevice(devDir string) (string, error) {
	vendor, err := readHexID(filepath.Join(devDir, "vendor"))
	if err != nil {
		return "", err
	}
	device, err := readHexID(filepath.Join(devDir, "device"))
	if err != nil {
		return "", err
	}
	return vendor + ":" + device, nil
}

func readDriverName(devDir string) (string, error) {
	target, err := os.Readlink(filepath.Join(devDir, "driver"))
	if err != nil {
		return "", err
	}
	return filepath.Base(target), nil
}

func readIOMMUGroup(devDir string) (string, error) {
	target, err := os.Readlink(filepath.Join(devDir, "iommu_group"))
	if err != nil {
		return "", err
	}
	name := filepath.Base(target)
	if name == "" || name == "." || name == "/" {
		return "", fmt.Errorf("invalid iommu_group link %q", target)
	}
	return name, nil
}

func isPCIBridge(devDir string) bool {
	b, err := os.ReadFile(filepath.Join(devDir, "class"))
	if err != nil {
		return false
	}
	s := strings.ToLower(strings.TrimSpace(string(b)))
	return strings.HasPrefix(s, "0x06")
}

func readVFIOCharDev(fs gpuFS, devDir string) (string, error) {
	vfioDir := filepath.Join(devDir, "vfio-dev")
	entries, err := os.ReadDir(vfioDir)
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("VFIO cdev directory %s is missing; Linux 6.6 or later with CONFIG_VFIO_DEVICE_CDEV is required", vfioDir)
	}
	if err != nil {
		return "", fmt.Errorf("cannot read %s: %w", vfioDir, err)
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "vfio") {
			names = append(names, e.Name())
		}
	}
	if len(names) != 1 {
		return "", fmt.Errorf("expected exactly one vfio cdev under %s, found %d", vfioDir, len(names))
	}
	path := filepath.Join(fs.vfioDevDir, names[0])
	st, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("VFIO device %s is missing: %w", path, err)
	}
	if fs.requireChar && st.Mode()&os.ModeCharDevice == 0 {
		return "", fmt.Errorf("%s is not a character device", path)
	}
	return path, nil
}

func findOVMF(fs gpuFS) (codePath, varsPath string, err error) {
	var problems []error
	for _, pair := range fs.ovmfPairs {
		code, err := openRegularReadable(pair.code, fs.checkTraverse)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				problems = append(problems, err)
			}
			continue
		}
		vars, err := openRegularReadable(pair.vars, false)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				problems = append(problems, fmt.Errorf("%s has no matching vars template %s", pair.code, pair.vars))
			} else {
				problems = append(problems, err)
			}
			continue
		}
		return code, vars, nil
	}
	var detail error = os.ErrNotExist
	if len(problems) > 0 {
		detail = errors.Join(problems...)
	}
	return "", "", fmt.Errorf("OVMF UEFI code firmware and matching vars template for GPU VMs are missing, install ovmf (Debian, Ubuntu) or edk2-ovmf (Fedora, Red Hat, Arch): %w", detail)
}

func openRegularReadable(path string, checkTraverse bool) (string, error) {
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", os.ErrNotExist
		}
		return "", fmt.Errorf("%s: %w", path, err)
	}
	realPath, err = filepath.Abs(realPath)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	f, err := os.Open(realPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", os.ErrNotExist
		}
		return "", fmt.Errorf("%s: %w", path, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	if !st.Mode().IsRegular() || st.Size() == 0 {
		return "", fmt.Errorf("%s is empty or not a regular file", path)
	}
	if checkTraverse && st.Mode().Perm()&0o004 == 0 {
		return "", fmt.Errorf("%s is not readable (mode %04o)", path, st.Mode().Perm())
	}
	var buf [1]byte
	if n, err := f.Read(buf[:]); err != nil || n == 0 {
		if err == nil {
			err = io.EOF
		}
		return "", fmt.Errorf("%s is not readable: %w", path, err)
	}
	if checkTraverse {
		if err := checkFirmwareTraverse(realPath); err != nil {
			return "", fmt.Errorf("%s: %w", realPath, err)
		}
	}
	return realPath, nil
}

// verifyGPUHealthy re-validates a GPU slot after a VM stops, guarding against
// cards that fell off the PCI bus (0xffff), unbound drivers, or missing cdevs.
func verifyGPUHealthy(fs gpuFS, slot *gpuSlot) error {
	validated, err := validateSingleGPUSlot(fs, slot.cfg)
	if err != nil {
		return err
	}
	for _, cdev := range validated.cdevs {
		f, err := os.OpenFile(cdev, os.O_RDWR, 0)
		if err != nil {
			return fmt.Errorf("gpu %s: cannot reopen %s after teardown: %w", slot.id, cdev, err)
		}
		_ = f.Close()
	}
	return nil
}

// openGPUAttach re-validates the slot (TOCTOU guard) and opens /dev/iommu,
// every VFIO cdev, and x86_64 OVMF firmware copies for fd-passing into QEMU.
func openGPUAttach(fs gpuFS, arch api.Arch, vmDir string, slot *gpuSlot) (*gpuAttach, error) {
	if err := checkIOMMUDevice(fs); err != nil {
		return nil, err
	}
	if err := checkIOMMUGroupsActive(fs); err != nil {
		return nil, err
	}
	validated, err := validateSingleGPUSlot(fs, slot.cfg)
	if err != nil {
		return nil, err
	}
	att := &gpuAttach{}
	iommu, err := os.OpenFile(fs.iommuDev, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("gpu %s: cannot open %s: %w", slot.id, fs.iommuDev, err)
	}
	att.iommu = iommu
	for _, cdev := range validated.cdevs {
		f, err := os.OpenFile(cdev, os.O_RDWR, 0)
		if err != nil {
			att.close()
			return nil, fmt.Errorf("gpu %s: cannot open %s: %w", slot.id, cdev, err)
		}
		att.devices = append(att.devices, f)
	}
	if arch == api.X64 {
		codePath, varsPath, err := findOVMF(fs)
		if err != nil {
			att.close()
			return nil, err
		}
		codeFile, err := os.Open(codePath)
		if err != nil {
			att.close()
			return nil, fmt.Errorf("gpu %s: cannot open OVMF code %s: %w", slot.id, codePath, err)
		}
		att.ovmfCode = codeFile
		dstVars := filepath.Join(vmDir, "ovmf_vars.fd")
		if err := copyFile(varsPath, dstVars); err != nil {
			att.close()
			return nil, fmt.Errorf("gpu %s: cannot create per-VM OVMF vars copy: %w", slot.id, err)
		}
		varsFile, err := os.OpenFile(dstVars, os.O_RDWR, 0)
		if err != nil {
			att.close()
			return nil, fmt.Errorf("gpu %s: cannot open per-VM OVMF vars: %w", slot.id, err)
		}
		att.ovmfVars = varsFile
	}
	return att, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// checkMemlock verifies the current process RLIMIT_MEMLOCK can pin guest RAM
// plus headroom for VFIO DMA mappings.
func checkMemlock(memMiB int64) error {
	const headroom = 512 << 20 // 512 MiB
	need := uint64(memMiB)<<20 + headroom
	var lim syscall.Rlimit
	if err := syscall.Getrlimit(unix.RLIMIT_MEMLOCK, &lim); err != nil {
		return fmt.Errorf("cannot check RLIMIT_MEMLOCK for GPU passthrough: %w", err)
	}
	return checkMemlockLimit(lim, need)
}

func checkMemlockLimit(lim syscall.Rlimit, need uint64) error {
	if lim.Cur == unix.RLIM_INFINITY || lim.Cur >= need {
		return nil
	}
	return fmt.Errorf("RLIMIT_MEMLOCK (%d bytes) is below %d bytes needed for VFIO DMA pinning; set LimitMEMLOCK=infinity in the agent service unit (or ulimit -l unlimited)", lim.Cur, need)
}

// gpuSlotMatches returns true if slot can fulfill req.
func gpuSlotMatches(slot *gpuSlot, req api.GPURequest) bool {
	if req.Count != 1 {
		return false
	}
	return req.Class == "" || slot.class == req.Class
}

// gpuPortAddr formats the dedicated root port address placed after the hotplug
// disk ports.
func gpuPortAddr() string {
	return fmt.Sprintf("%#x.%d", 0x10+ports/8, ports%8)
}

func gpuChassis() int { return ports + 1 }

// pciHole64Size is the 64-bit PCI MMIO window reserved on x86_64 GPU VMs so
// modern GPUs with large BARs enumerate reliably.
const pciHole64Size = "64G"

func (b *Backend) gpuFSOrDefault() gpuFS {
	if b.gpuFS.sysfsPCI != "" || b.gpuFS.iommuGroups != "" || b.gpuFS.iommuDev != "" || b.gpuFS.vfioDevDir != "" {
		return b.gpuFS
	}
	return defaultGPUFS()
}

// GPUs implements vm.GPUs. It returns healthy total GPU slots by class.
// If recovery encountered unverified survivors or unreadable vm.json records,
// all GPU capacity is conservatively withheld until confirmed clean.
func (b *Backend) GPUs() map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.gpuSlots) == 0 || b.gpuRecoveryBlocked {
		return nil
	}
	var out map[string]int
	for _, s := range b.gpuSlots {
		if s.quarantined {
			continue
		}
		if out == nil {
			out = map[string]int{}
		}
		out[s.class]++
	}
	return out
}

// GPUProblem returns a human-readable summary if any configured GPU slot is
// quarantined or blocked by unverified recovery.
func (b *Backend) GPUProblem() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.gpuRecoveryBlocked {
		return "GPU passthrough is blocked until unverified VM recovery is cleared"
	}
	for _, s := range b.gpuSlots {
		if s.quarantined {
			return fmt.Sprintf("GPU %s (%s) is quarantined: %s", s.id, strings.Join(s.devices, ","), s.quarantineReason)
		}
	}
	return ""
}

func (b *Backend) reserveGPUSlotLocked(vmID string, req api.GPURequest) (*gpuSlot, error) {
	if req.Count != 1 {
		return nil, fmt.Errorf("only 1 GPU per VM is supported, got %d", req.Count)
	}
	if len(b.gpuSlots) == 0 {
		return nil, errors.New("this host has no configured GPUs")
	}
	if b.gpuRecoveryBlocked {
		return nil, errors.New("GPU passthrough is blocked until unverified VM recovery is cleared")
	}
	for _, s := range b.gpuSlots {
		if s.inUseBy != "" {
			return nil, fmt.Errorf("GPU %s is already in use by VM %s", s.id, s.inUseBy)
		}
	}
	for _, s := range b.gpuSlots {
		if !gpuSlotMatches(s, req) {
			continue
		}
		if s.quarantined {
			return nil, fmt.Errorf("GPU %s is quarantined: %s", s.id, s.quarantineReason)
		}
		s.inUseBy = vmID
		return s, nil
	}
	return nil, fmt.Errorf("no healthy GPU matches class %q", req.Class)
}

func (b *Backend) releaseGPUSlotsLocked(vmID string, slotIDs []string, quarantineErr error) {
	for _, slotID := range slotIDs {
		for _, s := range b.gpuSlots {
			if s.id != slotID || s.inUseBy != vmID {
				continue
			}
			s.inUseBy = ""
			if quarantineErr != nil && !s.quarantined {
				s.quarantined = true
				s.quarantineReason = quarantineErr.Error()
			}
		}
	}
}

func (b *Backend) gpuSlotByIDLocked(id string) *gpuSlot {
	for _, s := range b.gpuSlots {
		if s.id == id {
			return s
		}
	}
	return nil
}

func (b *Backend) checkGPUVersion(text string) error {
	if len(b.gpuSlots) > 0 {
		return checkVersionMin(text, 9, 0)
	}
	return checkVersion(text)
}
