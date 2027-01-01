package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/github"
	"github.com/Aero123421/runherd/internal/hostinfo"
)

func TestParseOSReleaseAndDistroCommands(t *testing.T) {
	id, like, pretty := parseOSRelease("# comment\nID=ubuntu\nID_LIKE=\"debian\"\nPRETTY_NAME=\"Ubuntu 24.04.1 LTS\"\n")
	if id != "ubuntu" || like != "debian" || pretty != "Ubuntu 24.04.1 LTS" {
		t.Fatalf("got (%q, %q, %q)", id, like, pretty)
	}

	cases := []struct {
		name     string
		id, like string
		arch     api.Arch
		deps     []string
		want     string
	}{
		{"ubuntu x64 qemu+nft", "ubuntu", "debian", api.X64, []string{"qemu", "nft"}, "sudo apt install qemu-system-x86 nftables"},
		{"debian arm64 all", "debian", "", api.ARM64, []string{"qemu", "firmware", "nft"}, "sudo apt install qemu-system-arm qemu-efi-aarch64 nftables"},
		{"mint via id_like", "linuxmint", "ubuntu debian", api.X64, []string{"qemu"}, "sudo apt install qemu-system-x86"},
		{"fedora x64", "fedora", "", api.X64, []string{"qemu", "nft"}, "sudo dnf install qemu-kvm nftables"},
		{"rocky arm64", "rocky", "rhel centos fedora", api.ARM64, []string{"qemu", "firmware", "nft"}, "sudo dnf install qemu-kvm edk2-aarch64 nftables"},
		{"arch x64", "arch", "", api.X64, []string{"qemu", "nft"}, "sudo pacman -S qemu-base nftables"},
		{"manjaro arm64", "manjaro", "arch", api.ARM64, []string{"qemu", "firmware", "nft"}, "sudo pacman -S qemu-base edk2-aarch64 nftables"},
		{"unknown x64", "alpine", "", api.X64, []string{"qemu", "nft"}, "Debian/Ubuntu: sudo apt install qemu-system-x86 nftables; Fedora/RHEL: sudo dnf install qemu-kvm nftables; Arch: sudo pacman -S qemu-base nftables"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := linuxInstallCommand(tc.id, tc.like, tc.arch, tc.deps...); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEvaluateLinuxFacts(t *testing.T) {
	goodLinux := linuxFacts{
		isRoot:      true,
		hasSystemd:  true,
		qemuPath:    "/usr/bin/qemu-system-x86_64",
		qemuVersion: "QEMU emulator version 9.1.0\n",
		kvmExists:   true,
		vhostExists: true,
		nftPath:     "/usr/sbin/nft",
		tunExists:   true,
		ipForward:   "1",
		arpIgnore:   "0",
		subnet:      "10.213.0.0/16",
	}
	ubuntuEnv := preflightEnv{goos: "linux", arch: api.X64, distroID: "ubuntu", distroLike: "debian"}
	fedoraArmEnv := preflightEnv{goos: "linux", arch: api.ARM64, distroID: "fedora"}

	t.Run("all ok", func(t *testing.T) {
		checks, guests := evaluateLinuxFacts(goodLinux, ubuntuEnv)
		if len(guests) != 1 || guests[0] != (api.Platform{OS: api.Linux, Arch: api.X64}) {
			t.Fatalf("unexpected guests: %+v", guests)
		}
		for _, c := range checks {
			if c.Status != statusOK {
				t.Errorf("expected ok, got %+v", c)
			}
		}
	})

	t.Run("missing packages emit distro-specific combined hint", func(t *testing.T) {
		f := goodLinux
		f.qemuPath = ""
		f.nftPath = ""
		checks, _ := evaluateLinuxFacts(f, ubuntuEnv)
		var sawQEMU, sawNFT, sawCombined bool
		for _, c := range checks {
			switch c.Check {
			case "QEMU":
				sawQEMU = c.Status == statusFail && strings.Contains(c.Hint, "sudo apt install qemu-system-x86")
			case "nftables":
				sawNFT = c.Status == statusFail && strings.Contains(c.Hint, "sudo apt install nftables")
			case "missing packages":
				sawCombined = c.Status == statusWarn && strings.Contains(c.Hint, "sudo apt install qemu-system-x86 nftables")
			}
		}
		if !sawQEMU || !sawNFT || !sawCombined {
			t.Fatalf("checks = %+v", checks)
		}
	})

	t.Run("arm64 missing firmware uses fedora command", func(t *testing.T) {
		f := goodLinux
		f.needFirmware = true
		checks, _ := evaluateLinuxFacts(f, fedoraArmEnv)
		if !findCheck(checks, "UEFI firmware", statusFail, "sudo dnf install edk2-aarch64") {
			t.Fatalf("checks = %+v", checks)
		}
	})

	t.Run("non-root warnings stay non-fatal", func(t *testing.T) {
		f := goodLinux
		f.isRoot = false
		f.kvmNeedRoot = true
		f.vhostNeedRoot = true
		f.tunNeedRoot = true
		f.ipForward = "0"
		checks, _ := evaluateLinuxFacts(f, ubuntuEnv)
		for _, c := range checks {
			if c.Status == statusFail {
				t.Errorf("unexpected failure without root: %+v", c)
			}
		}
		if !findCheck(checks, "KVM", statusWarn, "sudo") || !findCheck(checks, "nftables", statusWarn, "sudo") {
			t.Fatalf("expected non-root warnings: %+v", checks)
		}
	})

	t.Run("hardware and sysctl problems", func(t *testing.T) {
		f := goodLinux
		f.qemuVersion = "QEMU emulator version 8.1.2\n"
		f.kvmExists = false
		f.vhostExists = false
		f.tunExists = false
		f.nestedEnabled = true
		f.nestedModule = "kvm_intel"
		f.pidfdErr = errors.New("ENOSYS")
		f.ipForward = "0"
		f.ipForwardCanEdit = false
		f.arpIgnore = "1"
		f.overlapAddr = "10.213.1.0/24"
		checks, _ := evaluateLinuxFacts(f, ubuntuEnv)
		want := []struct{ check, hint string }{
			{"QEMU", "8.2"},
			{"KVM", "BIOS/UEFI"},
			{"vhost_net", "modprobe vhost_net"},
			{"nested virtualization", "nested=1"},
			{"kernel (pidfd)", "5.4"},
			{"TUN (/dev/net/tun)", "modprobe tun"},
			{"IP forwarding", "ip_forward=1"},
			{"ARP ignore", "arp_ignore=0"},
			{"guest subnet", "network.subnet"},
		}
		for _, w := range want {
			if !findCheck(checks, w.check, statusFail, w.hint) {
				t.Errorf("missing expected failure %q with hint %q in %+v", w.check, w.hint, checks)
			}
		}
	})

	t.Run("arm64 nested disallowed and kvm perm problem", func(t *testing.T) {
		f := goodLinux
		f.kvmPermProblem = true
		f.nestedEnabled = true
		checks, _ := evaluateLinuxFacts(f, fedoraArmEnv)
		if !findCheck(checks, "KVM", statusFail, "chgrp kvm /dev/kvm") ||
			!findCheck(checks, "nested virtualization", statusFail, "Remove `nested: true`") {
			t.Fatalf("checks = %+v", checks)
		}
	})

	t.Run("root nft found outside PATH warns instead of ok", func(t *testing.T) {
		f := goodLinux
		f.nftNotInPath = true
		checks, _ := evaluateLinuxFacts(f, ubuntuEnv)
		if !findCheck(checks, "nftables", statusWarn, "/usr/sbin") {
			t.Fatalf("checks = %+v", checks)
		}
	})
}

type fakeFileInfo struct {
	mode fs.FileMode
}

func (f fakeFileInfo) Name() string       { return "nft" }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return nil }

func TestLookNFTAndFilterNetisoErrors(t *testing.T) {
	noPath := func(string) (string, error) { return "", errors.New("not found") }

	t.Run("prefers PATH", func(t *testing.T) {
		got := lookNFT(func(string) (string, error) { return "/custom/nft", nil }, func(string) (os.FileInfo, error) {
			t.Fatal("stat should not be called when LookPath succeeds")
			return nil, nil
		})
		if got != "/custom/nft" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("finds /usr/sbin/nft when missing from PATH", func(t *testing.T) {
		got := lookNFT(noPath, func(p string) (os.FileInfo, error) {
			if p == "/usr/sbin/nft" {
				return fakeFileInfo{mode: 0o755}, nil
			}
			return nil, os.ErrNotExist
		})
		if got != "/usr/sbin/nft" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("skips directories and non-executable files then falls back to /sbin/nft", func(t *testing.T) {
		got := lookNFT(noPath, func(p string) (os.FileInfo, error) {
			switch p {
			case "/usr/sbin/nft":
				return fakeFileInfo{mode: 0o644}, nil
			case "/sbin/nft":
				return fakeFileInfo{mode: 0o755}, nil
			default:
				return nil, os.ErrNotExist
			}
		})
		if got != "/sbin/nft" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("filterNetisoNFTErrors drops separate checks and keeps unexpected errors", func(t *testing.T) {
		err := errors.New(strings.Join([]string{
			"/dev/net/tun is missing, load the kernel module with: modprobe tun",
			"this machine does not forward the traffic (ip_forward)",
			"this machine does not answer guests (arp_ignore)",
			"set network.subnet in agent.yaml",
			"unexpected kernel netlink error",
			"default drop policy in inet filter",
		}, "\n"))
		got := filterNetisoNFTErrors(err)
		if got == nil {
			t.Fatal("expected filtered error")
		}
		if got.Error() != "unexpected kernel netlink error; default drop policy in inet filter" {
			t.Fatalf("got %q", got.Error())
		}
		if filterNetisoNFTErrors(errors.New("/dev/net/tun is missing")) != nil {
			t.Fatal("expected nil when only separately reported lines exist")
		}
	})

	t.Run("checkFirmwareTraversal catches non-traversable parent", func(t *testing.T) {
		// Simulate Linux mode bits even on hosts that ignore chmod.
		parent := filepath.Join(t.TempDir(), "restricted")
		fw := filepath.Join(parent, "firmware", "QEMU_EFI.fd")
		err := checkFirmwareTraversal(fw, func(dir string) (os.FileInfo, error) {
			if dir == parent {
				return fakeFileInfo{mode: os.ModeDir | 0o700}, nil
			}
			return fakeFileInfo{mode: os.ModeDir | 0o755}, nil
		})
		if err == nil || !strings.Contains(err.Error(), parent+" is not traversable") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestEvaluateMacOSFacts(t *testing.T) {
	good := macOSFacts{
		appleSilicon: true,
		macOS:        "26.1",
		tart:         "2.43.0",
		softnet:      "0.26.0",
		softnetPath:  "/opt/homebrew/bin/softnet",
		softnetRoot:  true,
	}

	checks, guests := evaluateMacOSFacts(good)
	if len(guests) != 2 || findStatus(checks, statusFail) {
		t.Fatalf("good mac failed: guests=%+v checks=%+v", guests, checks)
	}

	cases := []struct {
		name   string
		mut    func(*macOSFacts)
		check  string
		status checkStatus
		hint   string
	}{
		{"intel", func(f *macOSFacts) { f.appleSilicon = false }, "processor", statusFail, "server-only"},
		{"old macOS", func(f *macOSFacts) { f.macOS = "15.7" }, "macOS version", statusFail, "Update macOS"},
		{"missing tart", func(f *macOSFacts) { f.tart = "" }, "Tart", statusFail, "brew install openai/tools/tart openai/tools/softnet"},
		{"old tart", func(f *macOSFacts) { f.tart = "2.9.0" }, "Tart", statusFail, "brew upgrade openai/tools/tart"},
		{"missing softnet", func(f *macOSFacts) { f.softnet = "" }, "Softnet", statusFail, "brew install openai/tools/softnet"},
		{"missing softnet unprotected", func(f *macOSFacts) { f.softnet = ""; f.unprotected = true }, "Softnet", statusWarn, "brew install openai/tools/softnet"},
		{"old softnet", func(f *macOSFacts) { f.softnet = "0.24.0" }, "Softnet", statusFail, "brew upgrade openai/tools/softnet"},
		{"non-root softnet", func(f *macOSFacts) { f.softnetRoot = false }, "Softnet", statusFail, "sudo chown root '/opt/homebrew/bin/softnet'"},
		{"non-root softnet running as root", func(f *macOSFacts) { f.softnetRoot = false; f.runningAsRoot = true }, "Softnet", statusFail, "without sudo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := good
			tc.mut(&f)
			got, _ := evaluateMacOSFacts(f)
			if !findCheck(got, tc.check, tc.status, tc.hint) {
				t.Fatalf("expected %s=%s with %q, got %+v", tc.check, tc.status, tc.hint, got)
			}
		})
	}

	t.Run("macos privilege rejects sudo", func(t *testing.T) {
		got := evaluateMacOSPrivilege(0, 0, errors.New("exit 113"), "setup")
		if got.Status != statusFail || !strings.Contains(got.Problem, "call this without sudo") || !strings.Contains(got.Hint, "without sudo") {
			t.Fatalf("got %+v", got)
		}
		warn := evaluateMacOSPrivilege(501, 501, errors.New("exit 113"), "setup")
		if warn.Status != statusWarn || !strings.Contains(warn.Problem, "not logged in") {
			t.Fatalf("got %+v", warn)
		}
		ok := evaluateMacOSPrivilege(501, 501, nil, "setup")
		if ok.Status != statusOK || ok.Detail != "logged in (gui/501)" {
			t.Fatalf("got %+v", ok)
		}
	})

	t.Run("macos softnet skips sudo check under root", func(t *testing.T) {
		if checkMacSoftnetRoot(0, false, func() bool {
			t.Fatal("sudo fallback must not run as root")
			return true
		}) {
			t.Fatal("expected false under root without setuid")
		}
		if !checkMacSoftnetRoot(0, true, func() bool {
			t.Fatal("sudo fallback not needed for setuid root")
			return false
		}) {
			t.Fatal("expected true for setuid root binary")
		}
		called := false
		if !checkMacSoftnetRoot(501, false, func() bool {
			called = true
			return true
		}) || !called {
			t.Fatal("expected sudo fallback to run for non-root")
		}
	})
}

func TestEvaluateWindowsFacts(t *testing.T) {
	winX64 := preflightEnv{goos: "windows", arch: api.X64}
	winARM64 := preflightEnv{goos: "windows", arch: api.ARM64}
	good := windowsFacts{
		Administrator: true,
		Service:       "Running",
		Module:        true,
		Hypervisor:    true,
		Firmware:      true,
	}

	checks, guests := evaluateWindowsFacts(good, winX64)
	if len(guests) != 2 || !findCheck(checks, "Hyper-V", statusOK, "") {
		t.Fatalf("good windows failed: guests=%+v checks=%+v", guests, checks)
	}

	t.Run("arm64 fails cleanly", func(t *testing.T) {
		got, g := evaluateWindowsFacts(good, winARM64)
		if len(g) != 0 || !findCheck(got, "architecture", statusFail, "server-only") {
			t.Fatalf("got checks=%+v guests=%+v", got, g)
		}
	})

	t.Run("subnet overlap and NetNat checks", func(t *testing.T) {
		f := good
		f.Subnet = "10.213.0.0/16"
		f.OverlapAddr = "10.213.1.0/24"
		f.Nats = []windowsNAT{{Name: "other-nat", Prefix: "192.168.50.0/24"}}
		got, _ := evaluateWindowsFacts(f, winX64)
		if !findCheck(got, "guest subnet", statusFail, "network.subnet") || !findCheck(got, "NAT network", statusFail, "Remove-NetNat -Name \"other-nat\"") {
			t.Fatalf("got %+v", got)
		}

		f.OverlapAddr = ""
		f.Nats = []windowsNAT{{Name: "wide-nat", Prefix: "10.213.0.0/16"}}
		got, _ = evaluateWindowsFacts(f, winX64)
		if !findCheck(got, "guest subnet", statusOK, "") || findStatus(got, statusFail) {
			t.Fatalf("expected covering NAT to pass, got %+v", got)
		}

		f.Nats = []windowsNAT{{Name: "runherd", Prefix: "192.168.100.0/24"}}
		got, _ = evaluateWindowsFacts(f, winX64)
		if findStatus(got, statusFail) {
			t.Fatalf("expected runherd NAT not to conflict, got %+v", got)
		}

		f.Nats = nil
		f.NatErr = "module unavailable"
		got, _ = evaluateWindowsFacts(f, winX64)
		if !findCheck(got, "NAT network", statusWarn, "") {
			t.Fatalf("expected NAT warning, got %+v", got)
		}
	})

	t.Run("stripPSModulePath removes case-insensitively", func(t *testing.T) {
		in := []string{"PATH=C:\\Windows", "PSModulePath=C:\\pwsh\\Modules", "psmodulepath=other", "SYSTEMROOT=C:\\Windows"}
		got := stripPSModulePath(in)
		if !slices.Equal(got, []string{"PATH=C:\\Windows", "SYSTEMROOT=C:\\Windows"}) {
			t.Fatalf("got %v", got)
		}
	})

	cases := []struct {
		name    string
		f       windowsFacts
		wantMsg string
		hint    string
	}{
		{"home", windowsFacts{Home: true}, "Windows Home", "Pro, Enterprise"},
		{"enable pending reboot", windowsFacts{Administrator: true, Feature: "EnablePending"}, "restart", "Restart this machine"},
		{"disabled client", windowsFacts{Administrator: true, Feature: "Disabled"}, "disabled", "Enable-WindowsOptionalFeature"},
		{"disabled server", windowsFacts{Administrator: true, Server: true, Feature: "Disabled"}, "disabled", "Install-WindowsFeature"},
		{"missing non-admin", windowsFacts{Administrator: false, Server: false}, "missing", "elevated PowerShell"},
		{"missing server", windowsFacts{Administrator: true, Server: true}, "missing", "Install-WindowsFeature -Name Hyper-V"},
		{"firmware off", windowsFacts{Administrator: true, Service: "Running", Module: true, Hypervisor: false, Firmware: false}, "firmware", "Intel VT-x"},
		{"hypervisor launch off", windowsFacts{Administrator: true, Service: "Running", Module: true, Hypervisor: false, Firmware: true}, "hypervisor", "bcdedit /set hypervisorlaunchtype auto"},
		{"vmms stopped", windowsFacts{Administrator: true, Service: "Stopped", Module: true, Hypervisor: true, Firmware: true}, "vmms", "Start-Service vmms"},
		{"probe error", windowsFacts{ProbeErr: "access denied"}, "could not inspect", "PowerShell"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := evaluateWindowsFacts(tc.f, winX64)
			if len(got) != 1 || got[0].Status != statusFail ||
				!strings.Contains(strings.ToLower(got[0].Problem), strings.ToLower(tc.wantMsg)) ||
				!strings.Contains(got[0].Hint, tc.hint) {
				t.Fatalf("got %+v, want problem containing %q and hint containing %q", got, tc.wantMsg, tc.hint)
			}
		})
	}
}

func TestSetupAndJoinPreflight(t *testing.T) {
	baseDeps := func(t *testing.T) preflightDeps {
		dir := t.TempDir()
		srvFile := filepath.Join(dir, "server.yaml")
		agFile := filepath.Join(dir, "agent.yaml")
		return preflightDeps{
			goos:             "linux",
			arch:             api.X64,
			distro:           "Ubuntu 24.04 LTS",
			distroID:         "ubuntu",
			distroLike:       "debian",
			serverConfigFile: srvFile,
			agentConfigFile:  agFile,
			loadServer: func(string) (config.Server, error) {
				return config.Server{DataDir: filepath.Join(dir, "server")}, nil
			},
			previewAgent: func(string) (config.Agent, bool, error) {
				return config.Agent{DataDir: filepath.Join(dir, "agent"), VMDir: filepath.Join(dir, "vms")}, false, nil
			},
			checkServicePath: func(string, config.Agent) error { return nil },
			checkPrivilege: func(context.Context, string) []preflightCheck {
				return []preflightCheck{{Check: "service manager", Status: statusOK, Detail: "systemd"}}
			},
			checkVirt: func(context.Context, config.Agent, preflightEnv) ([]preflightCheck, []api.Platform) {
				return []preflightCheck{{Check: "KVM", Status: statusOK, Detail: "/dev/kvm is available"}},
					[]api.Platform{{OS: api.Linux, Arch: api.X64}}
			},
			readHost: func() (hostinfo.Info, error) {
				return hostinfo.Info{CPUs: 8, MemoryMiB: 16 << 10}, nil
			},
			space: func(string) (hostinfo.Disk, error) {
				return hostinfo.Disk{Total: 500 << 30, Free: 200 << 30}, nil
			},
			defaultSizes: preflightDefaultSizes,
		}
	}

	t.Run("setup server-only skips virtualization even when unavailable", func(t *testing.T) {
		deps := baseDeps(t)
		deps.previewAgent = func(string) (config.Agent, bool, error) {
			t.Fatal("previewAgent must not run for --server-only")
			return config.Agent{}, false, nil
		}
		deps.checkVirt = func(context.Context, config.Agent, preflightEnv) ([]preflightCheck, []api.Platform) {
			t.Fatal("checkVirt must not run for --server-only")
			return nil, nil
		}
		var out strings.Builder
		c := &cli{out: &out, json: true}
		if err := c.runSetupPreflight(t.Context(), share{}, true, deps); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var rep preflightReport
		if err := json.Unmarshal([]byte(out.String()), &rep); err != nil {
			t.Fatalf("invalid JSON: %v\n%s", err, out.String())
		}
		if !rep.OK || rep.Mode != "setup-server-only" || !rep.Server || rep.Agent || rep.Problems != 0 {
			t.Fatalf("unexpected report: %+v", rep)
		}
		if !findCheck(rep.Checks, "virtualization", statusSkip, "") {
			t.Fatalf("expected skipped virtualization check: %+v", rep.Checks)
		}
	})

	t.Run("setup server-only rejects agent flags", func(t *testing.T) {
		var out strings.Builder
		c := &cli{out: &out}
		err := c.runSetupPreflight(t.Context(), share{shared: true}, true, baseDeps(t))
		if err == nil || !strings.Contains(err.Error(), "cannot be used with --server-only") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("setup check failing virt returns error and valid pure json", func(t *testing.T) {
		deps := baseDeps(t)
		deps.checkVirt = func(context.Context, config.Agent, preflightEnv) ([]preflightCheck, []api.Platform) {
			return []preflightCheck{{
				Check:   "QEMU",
				Status:  statusFail,
				Problem: "QEMU is missing",
				Hint:    "sudo apt install qemu-system-x86",
			}}, []api.Platform{{OS: api.Linux, Arch: api.X64}}
		}
		var out strings.Builder
		c := &cli{out: &out, json: true}
		err := c.runSetupPreflight(t.Context(), share{}, false, deps)
		if err == nil || !strings.Contains(err.Error(), "1 problem found") {
			t.Fatalf("err = %v", err)
		}
		var rep preflightReport
		if jerr := json.Unmarshal([]byte(out.String()), &rep); jerr != nil {
			t.Fatalf("invalid JSON: %v\n%s", jerr, out.String())
		}
		if rep.OK || rep.Problems != 1 || !findCheck(rep.Checks, "QEMU", statusFail, "sudo apt install qemu-system-x86") {
			t.Fatalf("unexpected report: %+v", rep)
		}
	})

	t.Run("join check warns on low RAM and below-recommended disk", func(t *testing.T) {
		deps := baseDeps(t)
		deps.readHost = func() (hostinfo.Info, error) {
			return hostinfo.Info{CPUs: 2, MemoryMiB: 4 << 10}, nil
		}
		deps.space = func(string) (hostinfo.Disk, error) {
			return hostinfo.Disk{Total: 200 << 30, Free: 40 << 30}, nil // >= LowDisk (15GiB), < recommended (60GiB)
		}
		var out strings.Builder
		c := &cli{out: &out}
		if err := c.runJoinPreflight(t.Context(), share{}, deps); err != nil {
			t.Fatalf("warnings should not fail preflight: %v\n%s", err, out.String())
		}
		got := out.String()
		if !strings.Contains(got, "warn  disk space") || !strings.Contains(got, "warn  memory and CPU") || !strings.Contains(got, "no join token was required") {
			t.Fatalf("unexpected human output:\n%s", got)
		}
	})

	t.Run("agent disk fails when LowDisk and macOS/Windows recommend 150 GiB", func(t *testing.T) {
		if got := recommendedFreeBytes("linux"); got != 60*int64(config.GiB) {
			t.Fatalf("linux rec = %d", got)
		}
		if got := recommendedFreeBytes("darwin"); got != 150*int64(config.GiB) {
			t.Fatalf("darwin rec = %d", got)
		}
		if got := recommendedFreeBytes("windows"); got != 150*int64(config.GiB) {
			t.Fatalf("windows rec = %d", got)
		}
		c := evaluateAgentDisk("agent", "linux", "/vms", hostinfo.Disk{Total: 100 << 30, Free: 8 << 30})
		if c.Status != statusFail || !strings.Contains(c.Problem, "too low") {
			t.Fatalf("got %+v", c)
		}
	})

	t.Run("server config permission denied is warning", func(t *testing.T) {
		deps := baseDeps(t)
		deps.loadServer = func(string) (config.Server, error) { return config.Server{}, fs.ErrPermission }
		var out strings.Builder
		c := &cli{out: &out, json: true}
		if err := c.runSetupPreflight(t.Context(), share{}, true, deps); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var rep preflightReport
		if err := json.Unmarshal([]byte(out.String()), &rep); err != nil {
			t.Fatal(err)
		}
		if !rep.OK || rep.Warnings != 1 || !findCheck(rep.Checks, "configuration", statusWarn, "sudo") {
			t.Fatalf("unexpected report: %+v", rep)
		}
	})

	t.Run("service path permission denied is warning not fail", func(t *testing.T) {
		deps := baseDeps(t)
		deps.checkServicePath = func(string, config.Agent) error {
			return fmt.Errorf("agent.yaml: %w", &os.PathError{Op: "open", Path: "/var/lib/runherd/agent", Err: fs.ErrPermission})
		}
		var out strings.Builder
		c := &cli{out: &out, json: true}
		if err := c.runJoinPreflight(t.Context(), share{}, deps); err != nil {
			t.Fatalf("permission denied on service path should warn, not fail: %v", err)
		}
		var rep preflightReport
		if err := json.Unmarshal([]byte(out.String()), &rep); err != nil {
			t.Fatal(err)
		}
		if !rep.OK || rep.Problems != 0 || !findCheck(rep.Checks, "service paths", statusWarn, "sudo") {
			t.Fatalf("unexpected report: %+v", rep)
		}
	})

	t.Run("service path non-permission error still fails", func(t *testing.T) {
		deps := baseDeps(t)
		deps.checkServicePath = func(string, config.Agent) error {
			return errors.New("data_dir must be an absolute path")
		}
		var out strings.Builder
		c := &cli{out: &out, json: true}
		err := c.runJoinPreflight(t.Context(), share{}, deps)
		if err == nil {
			t.Fatal("expected failure")
		}
		var rep preflightReport
		if jerr := json.Unmarshal([]byte(out.String()), &rep); jerr != nil {
			t.Fatal(jerr)
		}
		if rep.OK || !findCheck(rep.Checks, "service paths", statusFail, "agent.yaml") {
			t.Fatalf("unexpected report: %+v", rep)
		}
	})

	t.Run("unreadable agent.yaml uses defaults for disk and subnet checks", func(t *testing.T) {
		deps := baseDeps(t)
		var sawSubnet, sawVMDir string
		deps.previewAgent = func(string) (config.Agent, bool, error) {
			return config.Agent{}, true, fs.ErrPermission
		}
		deps.checkServicePath = func(string, config.Agent) error {
			t.Fatal("checkServicePath must not run when agent.yaml cannot be read")
			return nil
		}
		deps.checkVirt = func(_ context.Context, cfg config.Agent, _ preflightEnv) ([]preflightCheck, []api.Platform) {
			sawSubnet = cfg.Network.Subnet
			return []preflightCheck{{Check: "guest subnet", Status: statusOK, Detail: cfg.Network.Subnet + " does not overlap local interfaces"}},
				[]api.Platform{{OS: api.Linux, Arch: api.X64}}
		}
		deps.space = func(dir string) (hostinfo.Disk, error) {
			sawVMDir = dir
			return hostinfo.Disk{Total: 500 << 30, Free: 200 << 30}, nil
		}
		var out strings.Builder
		c := &cli{out: &out, json: true}
		if err := c.runJoinPreflight(t.Context(), share{}, deps); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if sawSubnet == "" || sawVMDir == "" {
			t.Fatalf("expected default subnet and vm_dir to be checked, got subnet=%q vmDir=%q", sawSubnet, sawVMDir)
		}
		var rep preflightReport
		if err := json.Unmarshal([]byte(out.String()), &rep); err != nil {
			t.Fatal(err)
		}
		if !rep.OK || !findCheck(rep.Checks, "configuration", statusWarn, "sudo") {
			t.Fatalf("unexpected report: %+v", rep)
		}
		var sawDiskNote, sawSubnetNote bool
		for _, ch := range rep.Checks {
			if ch.Check == "disk space" && ch.Status == statusOK && strings.Contains(ch.Detail, "assumed default path") {
				sawDiskNote = true
			}
			if ch.Check == "guest subnet" && ch.Status == statusOK && strings.Contains(ch.Detail, "assumed default subnet") {
				sawSubnetNote = true
			}
		}
		if !sawDiskNote || !sawSubnetNote {
			t.Fatalf("expected assumed default notes in checks: %+v", rep.Checks)
		}
	})

	t.Run("agent disk permission denied warns with sudo hint", func(t *testing.T) {
		deps := baseDeps(t)
		deps.space = func(string) (hostinfo.Disk, error) { return hostinfo.Disk{}, fs.ErrPermission }
		var out strings.Builder
		c := &cli{out: &out, json: true}
		if err := c.runJoinPreflight(t.Context(), share{}, deps); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var rep preflightReport
		if err := json.Unmarshal([]byte(out.String()), &rep); err != nil {
			t.Fatal(err)
		}
		if !rep.OK || !findCheck(rep.Checks, "disk space", statusWarn, "sudo") {
			t.Fatalf("unexpected report: %+v", rep)
		}
	})

	t.Run("invalid agent.yaml explicitly skips disk space", func(t *testing.T) {
		deps := baseDeps(t)
		deps.previewAgent = func(string) (config.Agent, bool, error) {
			return config.Agent{}, true, errors.New("bad yaml")
		}
		var out strings.Builder
		c := &cli{out: &out, json: true}
		err := c.runJoinPreflight(t.Context(), share{}, deps)
		if err == nil {
			t.Fatal("expected failure")
		}
		var rep preflightReport
		if jerr := json.Unmarshal([]byte(out.String()), &rep); jerr != nil {
			t.Fatal(jerr)
		}
		if !findCheck(rep.Checks, "disk space", statusSkip, "") {
			t.Fatalf("expected explicit disk skip check: %+v", rep.Checks)
		}
	})

	t.Run("previewConfig never writes agent.yaml and rejects conflicting existing file", func(t *testing.T) {
		dir := t.TempDir()
		file := filepath.Join(dir, "agent.yaml")
		s := share{name: "box", shared: true, cpu: 2, memory: "8GiB"}
		cfg, exists, err := s.previewConfig(file)
		if err != nil || exists || cfg.Name != "box" || cfg.Mode != "shared" {
			t.Fatalf("cfg=%+v exists=%v err=%v", cfg, exists, err)
		}
		if _, statErr := os.Stat(file); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("previewConfig created %s", file)
		}
		if err := os.WriteFile(file, []byte("name: other\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.previewConfig(file); err == nil || !strings.Contains(err.Error(), "exists already") {
			t.Fatalf("expected conflict error, got %v", err)
		}
	})
}

func TestCLIHelpAndCheckFlags(t *testing.T) {
	t.Run("setup --help mentions --check and --server-only", func(t *testing.T) {
		var out, errOut strings.Builder
		if code := Run(t.Context(), []string{"setup", "--help"}, nil, &out, &errOut); code != 0 {
			t.Fatalf("exit=%d err=%s", code, errOut.String())
		}
		if !strings.Contains(out.String(), "--check") || !strings.Contains(out.String(), "--server-only") {
			t.Fatalf("out = %s", out.String())
		}
	})

	t.Run("join --help mentions --check", func(t *testing.T) {
		var out, errOut strings.Builder
		if code := Run(t.Context(), []string{"join", "--help"}, nil, &out, &errOut); code != 0 {
			t.Fatalf("exit=%d err=%s", code, errOut.String())
		}
		if !strings.Contains(out.String(), "--check") || !strings.Contains(out.String(), "token") {
			t.Fatalf("out = %s", out.String())
		}
	})

	t.Run("join --check rejects token argument without echoing it", func(t *testing.T) {
		const secret = "secret-token-value-123"
		var out, errOut strings.Builder
		code := Run(t.Context(), []string{"join", "--check", secret}, nil, &out, &errOut)
		if code == 0 {
			t.Fatal("expected non-zero exit")
		}
		if !strings.Contains(errOut.String(), "--check does not take a token") || strings.Contains(errOut.String(), secret) {
			t.Fatalf("errOut = %q", errOut.String())
		}
	})

	t.Run("join without token and without --check fails", func(t *testing.T) {
		var out, errOut strings.Builder
		code := Run(t.Context(), []string{"join"}, nil, &out, &errOut)
		if code == 0 || !strings.Contains(errOut.String(), "accepts 1 arg(s)") {
			t.Fatalf("code=%d errOut=%q", code, errOut.String())
		}
	})

	t.Run("setup --check --server-only --json emits valid report", func(t *testing.T) {
		var out, errOut strings.Builder
		_ = Run(t.Context(), []string{"setup", "--check", "--server-only", "--json"}, nil, &out, &errOut)
		var rep preflightReport
		if err := json.Unmarshal([]byte(out.String()), &rep); err != nil {
			t.Fatalf("invalid JSON: %v\nstdout=%q\nstderr=%q", err, out.String(), errOut.String())
		}
		if rep.Mode != "setup-server-only" || !rep.Server || rep.Agent {
			t.Fatalf("unexpected report: %+v", rep)
		}
	})

	t.Run("join --check --json emits valid report without token", func(t *testing.T) {
		var out, errOut strings.Builder
		_ = Run(t.Context(), []string{"join", "--check", "--json"}, nil, &out, &errOut)
		var rep preflightReport
		if err := json.Unmarshal([]byte(out.String()), &rep); err != nil {
			t.Fatalf("invalid JSON: %v\nstdout=%q\nstderr=%q", err, out.String(), errOut.String())
		}
		if rep.Mode != "join" || rep.Server || !rep.Agent {
			t.Fatalf("unexpected report: %+v", rep)
		}
	})
}

func TestHintsForErrorAndRealSetupHints(t *testing.T) {
	baseErr := errors.New("QEMU is missing, install the package qemu-system-x86\nnft is missing, install the package nftables")
	hints := hintsForError(baseErr, preflightEnv{goos: "linux", arch: api.X64, distroID: "fedora"})
	if !slices.ContainsFunc(hints, func(h string) bool { return strings.Contains(h, "sudo dnf install qemu-kvm nftables") }) {
		t.Fatalf("expected fedora combined hint, got %v", hints)
	}
	wrapped := formatErrorWithHintsWrapped("this machine cannot run virtual machines yet", baseErr, hints)
	if !errors.Is(wrapped, baseErr) || !strings.Contains(wrapped.Error(), "hint: ") {
		t.Fatalf("wrapped = %v", wrapped)
	}

	macHints := hintsForError(errors.New("Tart is not installed"), preflightEnv{goos: "darwin", arch: api.ARM64})
	if !slices.ContainsFunc(macHints, func(h string) bool { return strings.Contains(h, "brew install openai/tools/tart") }) {
		t.Fatalf("expected mac hint, got %v", macHints)
	}

	winHints := hintsForError(errors.New("Hyper-V is installed but not active yet"), preflightEnv{goos: "windows", arch: api.X64})
	if !slices.ContainsFunc(winHints, func(h string) bool { return strings.Contains(h, "Restart this machine") }) {
		t.Fatalf("expected windows reboot hint, got %v", winHints)
	}

	// Real setup selects hints using the OS of this test runner.
	hostProblem := "/dev/kvm is missing"
	switch runtime.GOOS {
	case "darwin":
		hostProblem = "Tart is not installed"
	case "windows":
		hostProblem = "Hyper-V is installed but not active yet"
	}
	var out, errOut strings.Builder
	c := &cli{out: &out, errOut: &errOut, json: true}
	deps := setupDeps{
		allowed:     func() error { return nil },
		loadAgent:   func() (config.Agent, error) { return config.Agent{Name: "box"}, nil },
		setupServer: func(context.Context) error { return nil },
		checkHost: func(context.Context, config.Agent) (api.Facts, api.Resources, error) {
			return api.Facts{}, api.Resources{}, errors.New(hostProblem)
		},
		setupAgent: func(context.Context, config.Agent, api.Facts) error {
			t.Fatal("setupAgent should not run")
			return nil
		},
		connectGitHub: func(context.Context, github.ConnectOptions) (api.App, error) {
			return api.App{}, nil
		},
	}
	if err := c.runSetup(t.Context(), share{}, github.ConnectOptions{}, false, true, deps); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var res setupResult
	if err := json.Unmarshal([]byte(out.String()), &res); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}
	if len(res.AgentHints) == 0 || !strings.Contains(errOut.String(), "hint:") {
		t.Fatalf("expected hints on setup failure: res=%+v stderr=%q", res, errOut.String())
	}

	// checkSubnetOverlap helper
	if got := checkSubnetOverlap("10.213.0.0/16", []netip.Prefix{netip.MustParsePrefix("10.213.10.0/24")}); got != "10.213.10.0/24" {
		t.Fatalf("overlap = %q", got)
	}
	if got := checkSubnetOverlap("10.213.0.0/16", []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")}); got != "" {
		t.Fatalf("unexpected overlap = %q", got)
	}
}

func findCheck(checks []preflightCheck, name string, status checkStatus, hintSub string) bool {
	for _, c := range checks {
		if c.Check == name && c.Status == status && (hintSub == "" || strings.Contains(c.Hint, hintSub)) {
			return true
		}
	}
	return false
}

func findStatus(checks []preflightCheck, status checkStatus) bool {
	for _, c := range checks {
		if c.Status == status {
			return true
		}
	}
	return false
}
