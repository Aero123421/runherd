//go:build linux

package qemu

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/vm"
)

type fakeGPU struct {
	fs      gpuFS
	root    string
	cfg     config.GPU
	drivers map[string]string
}

func newFakeGPU(t *testing.T) *fakeGPU {
	t.Helper()
	root := t.TempDir()
	sysfsPCI := filepath.Join(root, "sys/bus/pci/devices")
	iommuGroups := filepath.Join(root, "sys/kernel/iommu_groups")
	vfioDevDir := filepath.Join(root, "dev/vfio/devices")
	iommuDev := filepath.Join(root, "dev/iommu")
	ovmfDir := filepath.Join(root, "ovmf")
	for _, d := range []string{sysfsPCI, iommuGroups, vfioDevDir, ovmfDir} {
		must(t, os.MkdirAll(d, 0o755))
	}
	must(t, os.WriteFile(iommuDev, nil, 0o600))
	codePath := filepath.Join(ovmfDir, "OVMF_CODE_4M.fd")
	varsPath := filepath.Join(ovmfDir, "OVMF_VARS_4M.fd")
	must(t, os.WriteFile(codePath, []byte("code"), 0o644))
	must(t, os.WriteFile(varsPath, []byte("vars"), 0o644))

	f := &fakeGPU{
		root: root,
		fs: gpuFS{
			sysfsPCI:      sysfsPCI,
			iommuGroups:   iommuGroups,
			iommuDev:      iommuDev,
			vfioDevDir:    vfioDevDir,
			ovmfPairs:     []ovmfPair{{code: codePath, vars: varsPath}},
			checkTraverse: false,
			requireChar:   false,
		},
		cfg: config.GPU{
			ID:           "gpu0",
			Class:        "rtx-4090",
			Devices:      []string{"0000:01:00.0", "0000:01:00.1"},
			VendorDevice: "10de:2684",
		},
		drivers: map[string]string{},
	}
	f.addDevice("0000:01:00.0", "0x10de", "0x2684", "0x030000", "14", "vfio-pci", "vfio0", true)
	f.addDevice("0000:01:00.1", "0x10de", "0x22ba", "0x040300", "14", "vfio-pci", "vfio1", false)
	// PCI bridge in the same IOMMU group is allowed without being listed.
	f.addDevice("0000:00:01.0", "0x8086", "0x1901", "0x060400", "14", "pcieport", "", false)
	return f
}

func (f *fakeGPU) addDevice(bdf, vendor, device, class, group, driver, vfioName string, hasReset bool) {
	devDir := filepath.Join(f.fs.sysfsPCI, bdf)
	_ = os.MkdirAll(devDir, 0o755)
	_ = os.WriteFile(filepath.Join(devDir, "vendor"), []byte(vendor+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(devDir, "device"), []byte(device+"\n"), 0o644)
	_ = os.WriteFile(filepath.Join(devDir, "class"), []byte(class+"\n"), 0o644)
	if hasReset {
		_ = os.WriteFile(filepath.Join(devDir, "reset"), nil, 0o200)
	}
	if group != "" {
		groupDir := filepath.Join(f.fs.iommuGroups, group, "devices")
		_ = os.MkdirAll(groupDir, 0o755)
		_ = os.Symlink(devDir, filepath.Join(groupDir, bdf))
		_ = os.Symlink(filepath.Join(f.fs.iommuGroups, group), filepath.Join(devDir, "iommu_group"))
	}
	if driver != "" {
		drvPath := filepath.Join(f.root, "sys/bus/pci/drivers", driver)
		_ = os.MkdirAll(drvPath, 0o755)
		_ = os.Remove(filepath.Join(devDir, "driver"))
		_ = os.Symlink(drvPath, filepath.Join(devDir, "driver"))
		f.drivers[bdf] = driver
	}
	if vfioName != "" {
		vdir := filepath.Join(devDir, "vfio-dev", vfioName)
		_ = os.MkdirAll(vdir, 0o755)
		_ = os.WriteFile(filepath.Join(f.fs.vfioDevDir, vfioName), nil, 0o600)
	}
}

func (f *fakeGPU) setDriver(bdf, driver string) {
	devDir := filepath.Join(f.fs.sysfsPCI, bdf)
	_ = os.Remove(filepath.Join(devDir, "driver"))
	if driver == "" {
		return
	}
	drvPath := filepath.Join(f.root, "sys/bus/pci/drivers", driver)
	_ = os.MkdirAll(drvPath, 0o755)
	_ = os.Symlink(drvPath, filepath.Join(devDir, "driver"))
}

func TestValidateGPUSlotsFakeSysfs(t *testing.T) {
	f := newFakeGPU(t)
	slots, err := validateGPUSlots(f.fs, api.X64, []config.GPU{f.cfg})
	must(t, err)
	if len(slots) != 1 || slots[0].iommuGroup != "14" || len(slots[0].cdevs) != 2 {
		t.Fatalf("unexpected slots: %+v", slots)
	}

	cases := []struct {
		name   string
		mutate func(f *fakeGPU)
		want   string
	}{
		{"missing iommufd", func(f *fakeGPU) { _ = os.Remove(f.fs.iommuDev) }, "CONFIG_IOMMUFD"},
		{"empty iommu groups", func(f *fakeGPU) { _ = os.RemoveAll(f.fs.iommuGroups); _ = os.MkdirAll(f.fs.iommuGroups, 0o755) }, "is empty"},
		{"missing bdf", func(f *fakeGPU) { _ = os.RemoveAll(filepath.Join(f.fs.sysfsPCI, "0000:01:00.1")) }, "is missing"},
		{"unresponsive device", func(f *fakeGPU) {
			_ = os.WriteFile(filepath.Join(f.fs.sysfsPCI, "0000:01:00.0", "vendor"), []byte("0xffff\n"), 0o644)
		}, "unresponsive"},
		{"vendor device mismatch", func(f *fakeGPU) {
			_ = os.WriteFile(filepath.Join(f.fs.sysfsPCI, "0000:01:00.0", "device"), []byte("0x9999\n"), 0o644)
		}, "expected 10de:2684"},
		{"bound to nvidia", func(f *fakeGPU) { f.setDriver("0000:01:00.0", "nvidia") }, "pre-bound to vfio-pci"},
		{"missing driver", func(f *fakeGPU) { f.setDriver("0000:01:00.1", "") }, "not bound to vfio-pci"},
		{"mismatched iommu group", func(f *fakeGPU) {
			devDir := filepath.Join(f.fs.sysfsPCI, "0000:01:00.1")
			_ = os.Remove(filepath.Join(devDir, "iommu_group"))
			_ = os.MkdirAll(filepath.Join(f.fs.iommuGroups, "15/devices"), 0o755)
			_ = os.Symlink(filepath.Join(f.fs.iommuGroups, "15"), filepath.Join(devDir, "iommu_group"))
		}, "IOMMU group 15, expected 14"},
		{"unlisted sibling device", func(f *fakeGPU) {
			f.addDevice("0000:01:00.2", "0x10de", "0x1234", "0x0c0330", "14", "xhci_hcd", "", false)
		}, "unlisted non-bridge device 0000:01:00.2"},
		{"missing reset", func(f *fakeGPU) { _ = os.Remove(filepath.Join(f.fs.sysfsPCI, "0000:01:00.0", "reset")) }, "reset file"},
		{"missing vfio cdev", func(f *fakeGPU) { _ = os.RemoveAll(filepath.Join(f.fs.sysfsPCI, "0000:01:00.0", "vfio-dev")) }, "CONFIG_VFIO_DEVICE_CDEV"},
		{"missing ovmf", func(f *fakeGPU) { _ = os.Remove(f.fs.ovmfPairs[0].code) }, "OVMF UEFI code firmware"},
		{"too many devices", func(f *fakeGPU) {
			f.cfg.Devices = []string{
				"0000:01:00.0", "0000:01:00.1", "0000:01:00.2", "0000:01:00.3",
				"0000:01:00.4", "0000:01:00.5", "0000:01:00.6", "0000:01:00.7",
				"0000:01:01.0",
			}
		}, "at most 8 PCI functions"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newFakeGPU(t)
			tc.mutate(g)
			if _, err := validateGPUSlots(g.fs, api.X64, []config.GPU{g.cfg}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got err=%v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestGPUVersionAndMemlock(t *testing.T) {
	if err := checkVersionMin("QEMU emulator version 8.2.2\n", 9, 0); err == nil || !strings.Contains(err.Error(), "9.0") {
		t.Fatalf("expected 8.2 rejected for GPU: %v", err)
	}
	if err := checkVersionMin("QEMU emulator version 9.0.1\n", 9, 0); err != nil {
		t.Fatalf("expected 9.0.1 accepted for GPU: %v", err)
	}
	// Non-GPU floor stays 8.2.
	if err := checkVersion("QEMU emulator version 8.2.2\n"); err != nil {
		t.Fatalf("non-GPU 8.2 rejected: %v", err)
	}

	if err := checkMemlockLimit(syscall.Rlimit{Cur: 64 << 10}, 1<<30); err == nil || !strings.Contains(err.Error(), "LimitMEMLOCK=infinity") {
		t.Fatalf("expected low memlock failure: %v", err)
	}
	if err := checkMemlockLimit(syscall.Rlimit{Cur: unix.RLIM_INFINITY}, 64<<30); err != nil {
		t.Fatalf("unexpected error for unlimited memlock: %v", err)
	}
	if err := checkMemlockLimit(syscall.Rlimit{Cur: 2 << 30}, 2<<30); err != nil {
		t.Fatalf("unexpected error for exact memlock: %v", err)
	}
}

func TestCommandGPU(t *testing.T) {
	m := testMachine(t, 1)
	open := func(name string) *os.File {
		f, err := os.Create(filepath.Join(t.TempDir(), name))
		must(t, err)
		t.Cleanup(func() { f.Close() })
		return f
	}
	m.gpu = &gpuAttach{
		iommu:    open("iommu"),
		devices:  []*os.File{open("vfio0"), open("vfio1")},
		ovmfCode: open("ovmf_code"),
		ovmfVars: open("ovmf_vars"),
	}
	c := host{arch: api.X64}.command(m)
	raw := " " + strings.Join(c.args, " ") + " "

	fdNum := func(want *os.File) string {
		for i, f := range c.files {
			if f == want {
				return strconv.Itoa(3 + i)
			}
		}
		t.Fatalf("file %s was not passed in command.files", want.Name())
		return ""
	}
	iommuFD := fdNum(m.gpu.iommu)
	dev0FD := fdNum(m.gpu.devices[0])
	dev1FD := fdNum(m.gpu.devices[1])
	codeFD := fdNum(m.gpu.ovmfCode)
	varsFD := fdNum(m.gpu.ovmfVars)

	for _, want := range []string{
		"pflash0=ovmf_code,pflash1=ovmf_vars",
		" -global q35-pcihost.pci-hole64-size=64G ",
		" -object iommufd,id=iommufd0,fd=" + iommuFD + " ",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("%s is missing in:\n%s", want, raw)
		}
	}
	codeJSON := `{"driver":"raw","file":{"driver":"file","filename":"/dev/fdset/` + codeFD + `","read-only":true},"node-name":"ovmf_code","read-only":true}`
	varsJSON := `{"driver":"raw","file":{"driver":"file","filename":"/dev/fdset/` + varsFD + `"},"node-name":"ovmf_vars"}`
	portJSON := `{"addr":"0x11.4","bus":"pcie.0","chassis":13,"driver":"pcie-root-port","id":"gpuport0","io-reserve":0,"multifunction":true}`
	gpu0JSON := `{"addr":"0x0.0","bus":"gpuport0","driver":"vfio-pci","fd":"` + dev0FD + `","id":"gpu0","iommufd":"iommufd0","multifunction":true}`
	gpu1JSON := `{"addr":"0x0.1","bus":"gpuport0","driver":"vfio-pci","fd":"` + dev1FD + `","id":"gpu1","iommufd":"iommufd0"}`
	for _, want := range []string{codeJSON, varsJSON, portJSON, gpu0JSON, gpu1JSON} {
		if !slices.Contains(c.args, want) {
			t.Errorf("exact arg %s is missing in:\n%s", want, raw)
		}
	}
	if strings.Contains(raw, "virtio-balloon-pci") {
		t.Errorf("virtio-balloon-pci must be omitted on GPU VMs:\n%s", raw)
	}

	// Single-function GPU omits multifunction on gpu0.
	m1 := testMachine(t, 1)
	m1.gpu = &gpuAttach{iommu: open("iommu1"), devices: []*os.File{open("vfio_single")}}
	c1 := host{arch: api.X64}.command(m1)
	raw1 := strings.Join(c1.args, " ")
	if strings.Contains(raw1, `"id":"gpu0","iommufd":"iommufd0","multifunction":true`) {
		t.Errorf("single-function GPU must not set multifunction on gpu0:\n%s", raw1)
	}

	// Non-GPU VM stays unchanged with balloon and no VFIO/OVMF/hole64.
	plain := strings.Join(host{arch: api.X64}.command(testMachine(t, 1)).args, " ")
	for _, forbidden := range []string{"iommufd", "vfio-pci", "ovmf_code", "pci-hole64-size"} {
		if strings.Contains(plain, forbidden) {
			t.Errorf("non-GPU command unexpectedly contains %q", forbidden)
		}
	}
	if !slices.Contains(host{arch: api.X64}.command(testMachine(t, 1)).args, "virtio-balloon-pci,disable-legacy=on,free-page-reporting=on") {
		t.Error("non-GPU command missing virtio-balloon-pci")
	}
}

func TestGPUBackendReserveQuarantineAndRecovery(t *testing.T) {
	f := newFakeGPU(t)
	vmDir := t.TempDir()
	log := slog.New(slog.DiscardHandler)
	netCfg := config.AgentNetwork{Subnet: "10.213.0.0/16"}

	// Non-GPU backend refuses GPU requests instead of running CPU-only.
	noGPU, err := newBackend(Options{Dir: vmDir, Network: netCfg, Log: log}, func() (map[int]*survivor, error) {
		return map[int]*survivor{}, nil
	}, nil)
	must(t, err)
	if err := noGPU.Start(t.Context(), vm.Spec{ID: "i-gpu", GPU: api.GPURequest{Class: "rtx-4090", Count: 1}}); err == nil || !strings.Contains(err.Error(), "no configured GPUs") {
		t.Fatalf("expected non-GPU refusal, got %v", err)
	}

	// GPU backend reports healthy slot, reserves one at a time, and quarantines on failed teardown check.
	b, err := newBackend(Options{Dir: vmDir, Network: netCfg, GPUs: []config.GPU{f.cfg}, Log: log}, func() (map[int]*survivor, error) {
		return map[int]*survivor{}, nil
	}, nil)
	must(t, err)
	b.gpuFS = f.fs
	b.emulate = true
	b.closeNet = func(int) error { return nil }

	if got := b.GPUs(); got["rtx-4090"] != 1 || len(got) != 1 {
		t.Fatalf("GPUs() = %v, want {rtx-4090:1}", got)
	}

	g, err := b.add("i-1", api.Resources{}, api.GPURequest{Class: "rtx-4090", Count: 1})
	must(t, err)
	// vm.json must persist gpu_slots before VM starts.
	var rec record
	raw, err := os.ReadFile(g.file("vm.json"))
	must(t, err)
	must(t, json.Unmarshal(raw, &rec))
	if len(rec.GPUSlots) != 1 || rec.GPUSlots[0] != "gpu0" {
		t.Fatalf("vm.json gpu_slots = %v, want [gpu0]", rec.GPUSlots)
	}
	// Second reservation is refused while i-1 holds gpu0.
	if _, err := b.add("i-2", api.Resources{}, api.GPURequest{Class: "rtx-4090", Count: 1}); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("expected single-GPU-VM refusal, got %v", err)
	}
	// Simulate GPU falling off the bus before teardown.
	must(t, os.WriteFile(filepath.Join(f.fs.sysfsPCI, "0000:01:00.0", "vendor"), []byte("0xffff\n"), 0o644))
	must(t, b.Destroy(t.Context(), "i-1"))
	if got := b.GPUs(); len(got) != 0 {
		t.Fatalf("quarantined GPU still reported available: %v", got)
	}
	if !strings.Contains(b.GPUProblem(), "quarantined") {
		t.Fatalf("expected quarantine problem, got %q", b.GPUProblem())
	}
	if _, err := b.add("i-3", api.Resources{}, api.GPURequest{Class: "rtx-4090", Count: 1}); err == nil || !strings.Contains(err.Error(), "quarantined") {
		t.Fatalf("expected quarantined refusal, got %v", err)
	}

	// Startup recovery with unreadable vm.json conservatively blocks all GPUs.
	recDir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(recDir, "i-corrupt"), 0o700))
	must(t, os.WriteFile(filepath.Join(recDir, "i-corrupt", "vm.json"), []byte("{not json"), 0o600))
	bRec, err := newBackend(Options{Dir: recDir, Network: netCfg, GPUs: []config.GPU{f.cfg}, Log: log}, func() (map[int]*survivor, error) {
		return map[int]*survivor{}, nil
	}, nil)
	must(t, err)
	if got := bRec.GPUs(); len(got) != 0 {
		t.Fatalf("unverified recovery should withhold all GPUs, got %v", got)
	}
	if _, err := bRec.add("i-after", api.Resources{}, api.GPURequest{Class: "rtx-4090", Count: 1}); err == nil || !strings.Contains(err.Error(), "recovery") {
		t.Fatalf("expected recovery block refusal, got %v", err)
	}

	// Startup recovery with a persisted gpu_slots record reserves that slot immediately.
	adoptDir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(adoptDir, "i-saved"), 0o700))
	saved, _ := json.Marshal(record{Number: 1, Address: "10.213.0.2", GPUSlots: []string{"gpu0"}})
	must(t, os.WriteFile(filepath.Join(adoptDir, "i-saved", "vm.json"), saved, 0o600))
	bAdopt, err := newBackend(Options{Dir: adoptDir, Network: netCfg, GPUs: []config.GPU{f.cfg}, Log: log}, func() (map[int]*survivor, error) {
		return map[int]*survivor{}, nil
	}, nil)
	must(t, err)
	if _, err := bAdopt.add("i-second", api.Resources{}, api.GPURequest{Class: "rtx-4090", Count: 1}); err == nil || !strings.Contains(err.Error(), "already in use by VM i-saved") {
		t.Fatalf("expected adopted GPU slot to stay reserved, got %v", err)
	}
}

func TestGPUDestroyRetainsSlotUntilCleanupSucceeds(t *testing.T) {
	f := newFakeGPU(t)
	vmDir := t.TempDir()
	log := slog.New(slog.DiscardHandler)
	netCfg := config.AgentNetwork{Subnet: "10.213.0.0/16"}

	b, err := newBackend(Options{Dir: vmDir, Network: netCfg, GPUs: []config.GPU{f.cfg}, Log: log}, func() (map[int]*survivor, error) {
		return map[int]*survivor{}, nil
	}, nil)
	must(t, err)
	b.gpuFS = f.fs
	b.emulate = true

	failClose := true
	b.closeNet = func(int) error {
		if failClose {
			return errors.New("tap busy")
		}
		return nil
	}

	g, err := b.add("i-1", api.Resources{}, api.GPURequest{Class: "rtx-4090", Count: 1})
	must(t, err)

	// Temporarily make sysfs unhealthy to prove verifyGPUHealthy does NOT run
	// until network and directory cleanup succeed.
	vendorPath := filepath.Join(f.fs.sysfsPCI, "0000:01:00.0", "vendor")
	must(t, os.WriteFile(vendorPath, []byte("0xffff\n"), 0o644))

	if err := b.Destroy(t.Context(), "i-1"); err == nil || !strings.Contains(err.Error(), "tap busy") {
		t.Fatalf("expected closeNet failure, got %v", err)
	}
	if _, err := os.Stat(g.file("vm.json")); err != nil {
		t.Fatalf("vm.json removed before closeNet succeeded: %v", err)
	}
	if prob := b.GPUProblem(); prob != "" {
		t.Fatalf("GPU should not be verified or quarantined before cleanup finishes: %q", prob)
	}
	if _, err := b.add("i-2", api.Resources{}, api.GPURequest{Class: "rtx-4090", Count: 1}); err == nil || !strings.Contains(err.Error(), "already in use by VM i-1") {
		t.Fatalf("GPU slot must stay reserved while Destroy retry is pending, got %v", err)
	}

	// Once the GPU is healthy and cleanup succeeds on retry, the slot is
	// released cleanly and can be allocated by i-2 without quarantine.
	must(t, os.WriteFile(vendorPath, []byte("0x10de\n"), 0o644))
	failClose = false
	must(t, b.Destroy(t.Context(), "i-1"))
	if prob := b.GPUProblem(); prob != "" {
		t.Fatalf("unexpected GPU quarantine after successful retry: %q", prob)
	}
	if got := b.GPUs(); got["rtx-4090"] != 1 {
		t.Fatalf("GPUs() = %v, want {rtx-4090:1}", got)
	}
	if _, err := b.add("i-2", api.Resources{}, api.GPURequest{Class: "rtx-4090", Count: 1}); err != nil {
		t.Fatalf("expected i-2 to acquire released GPU slot, got %v", err)
	}
}

func TestFindOVMFMatchedPairs(t *testing.T) {
	for _, p := range x86OVMFPairs {
		if strings.HasSuffix(p.code, "/OVMF.fd") {
			t.Fatalf("x86OVMFPairs must exclude combined firmware image %s", p.code)
		}
	}

	dir := t.TempDir()
	code4m := filepath.Join(dir, "OVMF_CODE_4M.fd")
	vars4m := filepath.Join(dir, "OVMF_VARS_4M.fd")
	code2m := filepath.Join(dir, "OVMF_CODE.fd")
	vars2m := filepath.Join(dir, "OVMF_VARS.fd")
	must(t, os.WriteFile(code4m, []byte("4m-code"), 0o644))
	must(t, os.WriteFile(vars2m, []byte("2m-vars"), 0o644))

	pairs := []ovmfPair{
		{code: code4m, vars: vars4m},
		{code: code2m, vars: vars2m},
	}

	// Mismatched 4M code + 2M vars must NOT be paired.
	if c, v, err := findOVMF(gpuFS{ovmfPairs: pairs}); err == nil {
		t.Fatalf("expected mismatched OVMF pair to be rejected, got code=%s vars=%s", c, v)
	} else if !strings.Contains(err.Error(), "no matching vars template") {
		t.Fatalf("unexpected error for mismatched pair: %v", err)
	}

	// Adding matching 2M code selects the coherent 2M pair.
	must(t, os.WriteFile(code2m, []byte("2m-code"), 0o644))
	c, v, err := findOVMF(gpuFS{ovmfPairs: pairs})
	must(t, err)
	if c != code2m || v != vars2m {
		t.Fatalf("got pair (%s, %s), want (%s, %s)", c, v, code2m, vars2m)
	}
}

func TestGPURecoveryBlockedOnUnverifiedAndForeignSurvivors(t *testing.T) {
	f := newFakeGPU(t)
	log := slog.New(slog.DiscardHandler)
	netCfg := config.AgentNetwork{Subnet: "10.213.0.0/16"}

	t.Run("survivor dirID mismatch", func(t *testing.T) {
		dir := t.TempDir()
		must(t, os.MkdirAll(filepath.Join(dir, "i-1"), 0o700))
		rec, _ := json.Marshal(record{Number: 1, Address: "10.213.0.2"})
		must(t, os.WriteFile(filepath.Join(dir, "i-1", "vm.json"), rec, 0o600))
		b, err := newBackend(Options{Dir: dir, Network: netCfg, GPUs: []config.GPU{f.cfg}, Log: log}, func() (map[int]*survivor, error) {
			return map[int]*survivor{
				1: {
					ident: procIdent{pid: 1234},
					proc:  &os.Process{Pid: 1234},
					files: []string{filepath.Join(dir, "i-other", "disk.img")},
				},
			}, nil
		}, nil)
		must(t, err)
		if !b.gpuRecoveryBlocked || len(b.GPUs()) != 0 {
			t.Fatalf("expected gpuRecoveryBlocked on dirID mismatch, blocked=%v gpus=%v", b.gpuRecoveryBlocked, b.GPUs())
		}
	})

	t.Run("duplicate claimed vm number", func(t *testing.T) {
		dir := t.TempDir()
		for _, id := range []string{"i-1", "i-2"} {
			must(t, os.MkdirAll(filepath.Join(dir, id), 0o700))
			rec, _ := json.Marshal(record{Number: 1, Address: "10.213.0.2"})
			must(t, os.WriteFile(filepath.Join(dir, id, "vm.json"), rec, 0o600))
		}
		b, err := newBackend(Options{Dir: dir, Network: netCfg, GPUs: []config.GPU{f.cfg}, Log: log}, func() (map[int]*survivor, error) {
			return map[int]*survivor{
				1: {
					ident: procIdent{pid: 2345},
					proc:  &os.Process{Pid: 2345},
					files: []string{filepath.Join(dir, "i-1", "disk.img")},
				},
			}, nil
		}, nil)
		must(t, err)
		if !b.gpuRecoveryBlocked || len(b.GPUs()) != 0 {
			t.Fatalf("expected gpuRecoveryBlocked on duplicate claimed number, blocked=%v gpus=%v", b.gpuRecoveryBlocked, b.GPUs())
		}
	})

	t.Run("foreign survivor with known files", func(t *testing.T) {
		dir := t.TempDir()
		b, err := newBackend(Options{Dir: dir, Network: netCfg, GPUs: []config.GPU{f.cfg}, Log: log}, func() (map[int]*survivor, error) {
			return map[int]*survivor{
				7: {
					ident: procIdent{pid: 3456},
					proc:  &os.Process{Pid: 3456},
					files: []string{"/var/lib/other-vm/disk.img"},
				},
			}, nil
		}, nil)
		must(t, err)
		if !b.gpuRecoveryBlocked || len(b.GPUs()) != 0 {
			t.Fatalf("expected gpuRecoveryBlocked on foreign survivor, blocked=%v gpus=%v", b.gpuRecoveryBlocked, b.GPUs())
		}
	})
}
