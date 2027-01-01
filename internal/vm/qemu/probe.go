//go:build linux

package qemu

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Aero123421/runherd/internal/api"
	"github.com/Aero123421/runherd/internal/config"
)

// Probe implements vm.Backend.
func (b *Backend) Probe(ctx context.Context) (api.BackendFacts, error) {
	arch := api.HostPlatform().Arch
	problems := []error{b.checkProgram(ctx), checkPidfd()}
	if !b.emulate {
		_, err := kvm()
		problems = append(problems, err, checkVhost())
		if b.nested {
			problems = append(problems, checkNested(arch))
		}
	}
	if len(b.gpuSlots) > 0 && (!b.emulate || b.gpuFS.sysfsPCI != "") {
		cfgs := make([]config.GPU, 0, len(b.gpuSlots))
		for _, s := range b.gpuSlots {
			cfgs = append(cfgs, s.cfg)
		}
		if _, err := validateGPUSlots(b.gpuFSOrDefault(), arch, cfgs); err != nil {
			problems = append(problems, err)
		}
		if !b.emulate {
			if err := checkMemlock(512); err != nil {
				problems = append(problems, err)
			}
		}
	}
	if arch == api.ARM64 {
		_, err := firmware()
		problems = append(problems, err)
	}
	if err := errors.Join(append(problems, b.net.Check())...); err != nil {
		return api.BackendFacts{}, err
	}
	return api.BackendFacts{Name: b.Name(), Guests: []api.Platform{{OS: api.Linux, Arch: arch}}, AttachDisk: true}, nil
}

// program finds QEMU. Red Hat's has its own name and place.
func program() (string, error) {
	name := "qemu-system-x86_64"
	if api.HostPlatform().Arch == api.ARM64 {
		name = "qemu-system-aarch64"
	}
	for _, p := range []string{name, "/usr/libexec/qemu-kvm"} {
		if path, err := exec.LookPath(p); err == nil {
			return path, nil
		}
	}
	return "", errors.New("QEMU is missing, install the package qemu-system-x86 or qemu-system-arm (Debian, Ubuntu), qemu-kvm (Fedora, Red Hat) or qemu-base (Arch)")
}

func (b *Backend) checkProgram(ctx context.Context) error {
	path, err := program()
	if err != nil {
		return err
	}
	ctx, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return fmt.Errorf("%s does not work, install it again: %w", path, err)
	}
	return b.checkGPUVersion(string(out))
}

func checkVersion(text string) error {
	line, _, _ := strings.Cut(text, "\n")
	var major, minor int
	if _, err := fmt.Sscanf(line, "QEMU emulator version %d.%d", &major, &minor); err != nil {
		return fmt.Errorf("cannot find the version of QEMU in %q", line)
	}
	if major < 8 || major == 8 && minor < 2 {
		return fmt.Errorf("QEMU %d.%d is too old, version 8.2 or later is needed; use a newer release of the distribution", major, minor)
	}
	return nil
}

// kvm checks that this machine can run VMs. It returns the group that QEMU has to be
// in for it, if any.
func kvm() ([]uint32, error) {
	const createVM = 0xae01 // KVM_CREATE_VM
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ENXIO) || errors.Is(err, unix.ENODEV) {
		return nil, errors.New("/dev/kvm is missing, turn on virtualization (Intel VT-x, AMD-V) in the firmware settings of this machine, or nested virtualization if it is a VM itself")
	}
	if err != nil {
		return nil, fmt.Errorf("cannot use KVM, run the agent as root: %w", err)
	}
	defer f.Close()
	vm, _, e := unix.Syscall(unix.SYS_IOCTL, f.Fd(), createVM, 0)
	if e != 0 {
		return nil, fmt.Errorf("KVM cannot run VMs, stop other hypervisors on this machine such as VirtualBox: %w", e)
	}
	unix.Close(int(vm))
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	gid := st.Sys().(*syscall.Stat_t).Gid
	switch mode := st.Mode().Perm(); {
	case mode&0o006 == 0o006:
		return nil, nil
	case mode&0o060 != 0o060 || gid == 0:
		return nil, errors.New("only root may use /dev/kvm, run: groupadd --system kvm; chgrp kvm /dev/kvm; chmod 660 /dev/kvm")
	}
	return []uint32{gid}, nil
}

func checkVhost() error {
	f, err := os.OpenFile("/dev/vhost-net", os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("cannot use the kernel module vhost_net, run: modprobe vhost_net; echo vhost_net > /etc/modules-load.d/vhost_net.conf: %w", err)
	}
	return f.Close()
}

func checkNested(arch api.Arch) error {
	if arch == api.ARM64 {
		return errors.New("guests on ARM64 cannot use virtualization, remove nested from agent.yaml")
	}
	for _, module := range []string{"kvm_intel", "kvm_amd"} {
		if on, err := os.ReadFile("/sys/module/" + module + "/parameters/nested"); err == nil && !strings.ContainsAny(string(on), "Y1") {
			return fmt.Errorf("guests cannot use virtualization, run: echo options %s nested=1 > /etc/modprobe.d/%s.conf; and restart this machine", module, module)
		}
	}
	return nil
}

func checkPidfd() error {
	fd, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		return fmt.Errorf("cannot track QEMU processes without pidfd (Linux 5.4 or later is needed): %w", err)
	}
	return unix.Close(fd)
}

// firmware finds UEFI for ARM64, which has no other way to boot. The file from Debian
// and Ubuntu comes first, then those of Fedora, Red Hat and Arch.
var firmwarePaths = []string{
	"/usr/share/qemu-efi-aarch64/QEMU_EFI.fd", "/usr/share/AAVMF/AAVMF_CODE.no-secboot.fd", "/usr/share/AAVMF/AAVMF_CODE.fd",
	"/usr/share/edk2/aarch64/QEMU_EFI.fd", "/usr/share/edk2/aarch64/QEMU_EFI.silent.fd",
}

func firmware() (string, error) { return findFirmwareWith(firmwarePaths, os.Geteuid() == 0) }

func findFirmware(paths []string) (string, error) { return findFirmwareWith(paths, false) }

func checkFirmwareTraverse(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	for dir := filepath.Dir(abs); ; dir = filepath.Dir(dir) {
		st, err := os.Stat(dir)
		if err != nil {
			return err
		}
		if st.Mode().Perm()&0o001 == 0 {
			return fmt.Errorf("directory %s is not traversable by QEMU VM users (mode %04o)", dir, st.Mode().Perm())
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	return nil
}

func findFirmwareWith(paths []string, checkTraverse bool) (string, error) {
	var problems []error
	for _, path := range paths {
		realPath, err := filepath.EvalSymlinks(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				problems = append(problems, fmt.Errorf("%s: %w", path, err))
			}
			continue
		}
		realPath, err = filepath.Abs(realPath)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", path, err))
			continue
		}
		f, err := os.Open(realPath)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				problems = append(problems, fmt.Errorf("%s: %w", path, err))
			}
			continue
		}
		st, err := f.Stat()
		if err != nil {
			_ = f.Close()
			problems = append(problems, fmt.Errorf("%s: %w", path, err))
			continue
		}
		if !st.Mode().IsRegular() {
			_ = f.Close()
			problems = append(problems, fmt.Errorf("%s is not a regular file", path))
			continue
		}
		if st.Size() == 0 {
			_ = f.Close()
			problems = append(problems, fmt.Errorf("%s is empty", path))
			continue
		}
		if st.Mode().Perm()&0o004 == 0 {
			_ = f.Close()
			problems = append(problems, fmt.Errorf("%s is not readable by QEMU VM users (mode %04o)", path, st.Mode().Perm()))
			continue
		}
		var buf [1]byte
		if n, err := f.Read(buf[:]); err != nil || n == 0 {
			_ = f.Close()
			if err == nil {
				err = io.EOF
			}
			problems = append(problems, fmt.Errorf("%s is not readable: %w", path, err))
			continue
		}
		_ = f.Close()
		if checkTraverse {
			if err := checkFirmwareTraverse(realPath); err != nil {
				problems = append(problems, fmt.Errorf("%s: %w", realPath, err))
				continue
			}
		}
		return realPath, nil
	}
	base := errors.New("the firmware for VMs is missing, install the package qemu-efi-aarch64 (Debian, Ubuntu) or edk2-aarch64 (Fedora, Red Hat, Arch)")
	if len(problems) > 0 {
		return "", errors.Join(base, errors.Join(problems...))
	}
	return "", base
}
