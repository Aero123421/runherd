//go:build linux

package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
	"github.com/Aero123421/runherd/internal/netiso"
)

func checkPreflightPrivilege(_ context.Context, mode string) []preflightCheck {
	var checks []preflightCheck
	if _, err := os.Stat("/run/systemd/system"); err != nil {
		checks = append(checks, preflightCheck{
			Check:   "service manager",
			Status:  statusFail,
			Problem: "systemd is not active on this machine",
			Hint:    "Runherd's setup/join commands require systemd. Start `runherd server` or `runherd agent` with your service manager instead.",
		})
	} else {
		checks = append(checks, preflightCheck{
			Check:  "service manager",
			Status: statusOK,
			Detail: "systemd",
		})
	}
	if os.Geteuid() != 0 {
		checks = append(checks, preflightCheck{
			Check:   "permissions",
			Status:  statusWarn,
			Problem: "not running as root (read-only check only)",
			Hint:    hostPrivilegeHint("linux", preflightCommandHint(mode)),
		})
	} else {
		checks = append(checks, preflightCheck{
			Check:  "permissions",
			Status: statusOK,
			Detail: "root",
		})
	}
	return checks
}

var linuxFirmwarePaths = []string{
	"/usr/share/qemu-efi-aarch64/QEMU_EFI.fd",
	"/usr/share/AAVMF/AAVMF_CODE.no-secboot.fd",
	"/usr/share/AAVMF/AAVMF_CODE.fd",
	"/usr/share/edk2/aarch64/QEMU_EFI.fd",
	"/usr/share/edk2/aarch64/QEMU_EFI.silent.fd",
}

func checkPreflightVirt(ctx context.Context, cfg config.Agent, env preflightEnv) ([]preflightCheck, []api.Platform) {
	isRoot := os.Geteuid() == 0
	_, systemdErr := os.Stat("/run/systemd/system")
	f := linuxFacts{
		isRoot:        isRoot,
		hasSystemd:    systemdErr == nil,
		nestedEnabled: cfg.Nested,
		needFirmware:  env.arch == api.ARM64,
		subnet:        cfg.Network.Subnet,
	}

	// QEMU binary and version (read-only).
	qemuName := "qemu-system-x86_64"
	if env.arch == api.ARM64 {
		qemuName = "qemu-system-aarch64"
	}
	for _, p := range []string{qemuName, "/usr/libexec/qemu-kvm"} {
		if path, err := exec.LookPath(p); err == nil {
			f.qemuPath = path
			break
		}
	}
	if f.qemuPath != "" {
		vCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		out, err := exec.CommandContext(vCtx, f.qemuPath, "--version").Output()
		cancel()
		f.qemuVersion = string(out)
		f.qemuErr = err
	}

	// /dev/kvm (read-only check; KVM_CREATE_VM ioctl only when writable).
	if _, err := os.Stat("/dev/kvm"); err == nil {
		f.kvmExists = true
		dev, openErr := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
		switch {
		case errors.Is(openErr, unix.ENXIO) || errors.Is(openErr, unix.ENODEV):
			f.kvmExists = false
		case errors.Is(openErr, os.ErrPermission) && !isRoot:
			f.kvmNeedRoot = true
		case openErr != nil:
			f.kvmIoctlErr = openErr
		default:
			const createVM = 0xae01 // KVM_CREATE_VM
			vmFD, _, errno := unix.Syscall(unix.SYS_IOCTL, dev.Fd(), createVM, 0)
			if errno != 0 {
				f.kvmIoctlErr = errno
			} else {
				_ = unix.Close(int(vmFD))
			}
			if st, serr := dev.Stat(); serr == nil {
				if sys, ok := st.Sys().(*syscall.Stat_t); ok {
					mode := st.Mode().Perm()
					if mode&0o006 != 0o006 && (mode&0o060 != 0o060 || sys.Gid == 0) {
						f.kvmPermProblem = true
					}
				}
			}
			_ = dev.Close()
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		f.kvmExists = true
		if isRoot {
			f.kvmIoctlErr = err
		} else {
			f.kvmNeedRoot = true
		}
	}

	// /dev/vhost-net
	if _, err := os.Stat("/dev/vhost-net"); err == nil {
		f.vhostExists = true
		if dev, openErr := os.OpenFile("/dev/vhost-net", os.O_RDWR, 0); openErr == nil {
			_ = dev.Close()
		} else if errors.Is(openErr, os.ErrPermission) && !isRoot {
			f.vhostNeedRoot = true
		} else {
			f.vhostErr = openErr
		}
	}

	// Nested virtualization (if enabled in agent.yaml).
	if f.nestedEnabled && env.arch != api.ARM64 {
		for _, module := range []string{"kvm_intel", "kvm_amd"} {
			if on, err := os.ReadFile("/sys/module/" + module + "/parameters/nested"); err == nil && !strings.ContainsAny(string(on), "Y1") {
				f.nestedModule = module
				break
			}
		}
	}

	// ARM64 UEFI firmware.
	if f.needFirmware {
		for _, p := range linuxFirmwarePaths {
			realPath, err := filepath.EvalSymlinks(p)
			if err != nil {
				continue
			}
			st, err := os.Stat(realPath)
			if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
				continue
			}
			if st.Mode().Perm()&0o004 == 0 {
				f.firmwareErr = fmt.Errorf("%s is not world-readable (mode %04o)", realPath, st.Mode().Perm())
				continue
			}
			f.firmwarePath = realPath
			break
		}
	}

	// pidfd (works unprivileged on Linux 5.4+).
	if fd, err := unix.PidfdOpen(os.Getpid(), 0); err != nil {
		f.pidfdErr = err
	} else {
		_ = unix.Close(fd)
	}

	// nftables binary and (when root) read-only rule obstacle check.
	if p, err := exec.LookPath("nft"); err == nil {
		f.nftPath = p
		if isRoot {
			n, nerr := netiso.New(cfg.Network, filepath.Join(cfg.VMDir, "reach.json"), slog.New(slog.DiscardHandler))
			if nerr == nil {
				if cerr := n.Check(); cerr != nil {
					// Keep only nft/firewall-related lines here; tun/ip_forward/arp_ignore/subnet
					// are reported as their own checks below.
					var nftLines []string
					for line := range strings.Lines(cerr.Error()) {
						line = strings.TrimSpace(line)
						if line == "" {
							continue
						}
						if strings.Contains(line, "/dev/net/tun") ||
							strings.Contains(line, "ip_forward") ||
							strings.Contains(line, "arp_ignore") ||
							strings.Contains(line, "network.subnet") {
							continue
						}
						if strings.Contains(line, "nft") || strings.Contains(line, "firewall") || strings.Contains(line, "chain") || strings.Contains(line, "table") {
							nftLines = append(nftLines, line)
						}
					}
					if len(nftLines) > 0 {
						f.nftObstacleErr = errors.New(strings.Join(nftLines, "; "))
					}
				}
			}
		}
	}

	// /dev/net/tun
	if _, err := os.Stat("/dev/net/tun"); err == nil {
		f.tunExists = true
		if err := unix.Access("/dev/net/tun", unix.R_OK|unix.W_OK); err != nil {
			if errors.Is(err, unix.EACCES) && !isRoot {
				f.tunNeedRoot = true
			} else {
				f.tunErr = err
			}
		}
	}

	// IP forwarding and ARP ignore sysctls (readable unprivileged).
	if b, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward"); err == nil {
		f.ipForward = strings.TrimSpace(string(b))
	}
	f.ipForwardCanEdit = isRoot && unix.Access("/proc/sys/net/ipv4/ip_forward", unix.W_OK) == nil
	if b, err := os.ReadFile("/proc/sys/net/ipv4/conf/all/arp_ignore"); err == nil {
		f.arpIgnore = strings.TrimSpace(string(b))
	}

	// Subnet overlap against local IPv4 addresses (readable unprivileged).
	if cfg.Network.Subnet != "" {
		var guestHost netip.Addr
		if parsed, perr := netip.ParsePrefix(cfg.Network.Subnet); perr == nil {
			guestHost = parsed.Masked().Addr().Next()
		}
		if ifaces, err := net.Interfaces(); err == nil {
			var prefixes []netip.Prefix
			for _, iface := range ifaces {
				addrs, err := iface.Addrs()
				if err != nil {
					continue
				}
				for _, addr := range addrs {
					ipNet, ok := addr.(*net.IPNet)
					if !ok {
						continue
					}
					if ip, ok := netip.AddrFromSlice(ipNet.IP.To4()); ok {
						if iface.Flags&net.FlagLoopback != 0 && ip == guestHost {
							continue
						}
						ones, _ := ipNet.Mask.Size()
						prefixes = append(prefixes, netip.PrefixFrom(ip, ones).Masked())
					}
				}
			}
			f.overlapAddr = checkSubnetOverlap(cfg.Network.Subnet, prefixes)
		}
	}

	return evaluateLinuxFacts(f, env)
}
