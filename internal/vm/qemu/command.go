//go:build linux

package qemu

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/Aero123421/runherd/internal/api"
)

// machine is a VM as QEMU gets to see it. QEMU's user may not open any of these
// files, so it inherits them.
type machine struct {
	name      string
	resources api.Resources
	mac       string
	lasting   bool // disk is needed when the VM is gone, and the guest may reboot

	disk    *os.File // QCOW2
	base    *os.File // QCOW2, what disk is an overlay of; or nil
	medium  *os.File // ISO
	console *os.File
	control *os.File   // listening socket
	queues  []*os.File // of the network interface
	vhost   []*os.File // one for each queue
	gpu     *gpuAttach // optional dedicated VFIO GPU attachment
}

// close closes the files, which QEMU has open as well by now.
func (m *machine) close() {
	files := append([]*os.File{m.disk, m.base, m.medium, m.console, m.control}, append(m.queues, m.vhost...)...)
	for _, f := range files {
		f.Close() // nil is fine
	}
	m.gpu.close()
}

// host is what the command line depends on besides the VM.
type host struct {
	arch     api.Arch
	firmware string // ARM64 only
	nested   bool   // guests may use virtualization
	emulate  bool   // do without KVM, for tests
}

// ports is how many disks can be added to a running VM. PCI Express needs a free
// port for each of them from the beginning.
const ports = 12

// command is how to start QEMU. The files get the descriptors from 3 on.
type command struct {
	args  []string
	files []*os.File
}

func (c *command) add(args ...string) { c.args = append(c.args, args...) }

func (c *command) json(option string, value map[string]any) {
	b, _ := json.Marshal(value) // strings, numbers and booleans always work
	c.add(option, string(b))
}

// pass hands over a file and returns its descriptor in QEMU.
func (c *command) pass(f *os.File) string {
	c.files = append(c.files, f)
	return strconv.Itoa(2 + len(c.files))
}

// open hands over a file and returns a name by which QEMU can open it.
func (c *command) open(f *os.File) string {
	fd := c.pass(f)
	c.add("-add-fd", "fd="+fd+",set="+fd)
	return "/dev/fdset/" + fd
}

// command says what the VM consists of: nothing that a server without a screen
// can do without. Every device costs time at the start and is something to attack.
func (h host) command(m *machine) command {
	var c command
	c.add("-name", "runherd-"+m.name, "-nodefaults", "-no-user-config", "-display", "none", "-msg", "timestamp=on",
		// QEMU already has everything it needs, so it can do without the system calls for more.
		"-sandbox", "on,obsolete=deny,elevateprivileges=deny,spawn=deny,resourcecontrol=deny",
		"-smp", strconv.Itoa(m.resources.CPU), "-m", fmt.Sprintf("%dM", m.resources.MemoryMiB), "-boot", "strict=on")
	if !m.lasting {
		c.add("-no-reboot")
	}
	accelerator, cpu, gic := "kvm", "host", "host"
	if h.emulate {
		accelerator, cpu, gic = "tcg", "max", "max"
	}
	const common = ",dump-guest-core=off,mem-merge=off"
	if h.arch == api.ARM64 {
		c.add("-machine", "virt,accel="+accelerator+",gic-version="+gic+common, "-cpu", cpu, "-bios", h.firmware)
	} else {
		if !h.nested {
			cpu += ",vmx=off,svm=off"
		}
		machineOpts := "q35,accel=" + accelerator + ",vmport=off,hpet=off,sata=off,smbus=off,i8042=off,usb=off" + common
		if m.gpu != nil && m.gpu.ovmfCode != nil && m.gpu.ovmfVars != nil {
			codeFD := c.open(m.gpu.ovmfCode)
			varsFD := c.open(m.gpu.ovmfVars)
			c.json("-blockdev", readOnly("ovmf_code", codeFD))
			c.json("-blockdev", map[string]any{
				"node-name": "ovmf_vars", "driver": "raw",
				"file": map[string]any{"driver": "file", "filename": varsFD},
			})
			machineOpts += ",pflash0=ovmf_code,pflash1=ovmf_vars"
		}
		c.add("-machine", machineOpts, "-cpu", cpu)
		if m.gpu != nil {
			c.add("-global", "q35-pcihost.pci-hole64-size="+pciHole64Size)
		}
	}
	c.add("-chardev", "socket,id=control,server=on,wait=off,fd="+c.pass(m.control), "-qmp", "chardev:control")
	c.add("-chardev", "file,id=console,append=on,path="+c.open(m.console), "-serial", "chardev:console")

	c.add("-object", "iothread,id=io")
	// The page cache holds what VMs read from an image only once for all of them.
	// A disk that nobody needs later does not have to survive a power failure.
	cache := map[string]any{"direct": false, "no-flush": !m.lasting}
	disk := map[string]any{
		"node-name": "disk", "driver": "qcow2", "backing": nil, "discard": "unmap", "cache": cache,
		"file": map[string]any{"driver": "file", "filename": c.open(m.disk), "discard": "unmap", "cache": cache},
	}
	if m.base != nil {
		c.json("-blockdev", map[string]any{
			"node-name": "base", "driver": "qcow2", "backing": nil, "read-only": true,
			"file": map[string]any{"driver": "file", "filename": c.open(m.base), "read-only": true},
		})
		disk["backing"] = "base"
	}
	c.json("-blockdev", disk)
	c.json("-device", drive(map[string]any{"drive": "disk", "bootindex": 1}))
	c.json("-blockdev", readOnly("medium", c.open(m.medium)))
	c.json("-device", drive(map[string]any{"drive": "medium"}))

	n := len(m.queues)
	fds, vhost := make([]string, n), make([]string, len(m.vhost))
	for i, f := range m.queues {
		fds[i] = c.pass(f)
	}
	for i, f := range m.vhost {
		vhost[i] = c.pass(f)
	}
	netdev := "tap,id=net,fds=" + strings.Join(fds, ":")
	if len(vhost) > 0 {
		netdev += ",vhost=on,vhostfds=" + strings.Join(vhost, ":")
	}
	c.add("-netdev", netdev)
	c.json("-device", map[string]any{
		"driver": "virtio-net-pci", "netdev": "net", "mac": m.mac, "disable-legacy": "on",
		"mq": n > 1, "vectors": 2*n + 2, "romfile": "", // it does not boot from the network
	})
	c.add("-device", "virtio-rng-pci,disable-legacy=on")
	if m.gpu == nil {
		// Memory that the guest does not use goes back to this machine.
		// Omit for VFIO GPU VMs because DMA-pinned guest memory is incompatible
		// with free-page reporting.
		c.add("-device", "virtio-balloon-pci,disable-legacy=on,free-page-reporting=on")
	}
	for i := range ports {
		c.json("-device", map[string]any{
			"driver": "pcie-root-port", "id": port(i), "chassis": i + 1, "bus": "pcie.0",
			"addr": fmt.Sprintf("%#x.%d", 0x10+i/8, i%8), "multifunction": true, "io-reserve": 0,
		})
	}
	if m.gpu != nil && m.gpu.iommu != nil && len(m.gpu.devices) > 0 {
		c.add("-object", "iommufd,id=iommufd0,fd="+c.pass(m.gpu.iommu))
		c.json("-device", map[string]any{
			"driver": "pcie-root-port", "id": "gpuport0", "chassis": gpuChassis(), "bus": "pcie.0",
			"addr": gpuPortAddr(), "multifunction": true, "io-reserve": 0,
		})
		for i, dev := range m.gpu.devices {
			opts := map[string]any{
				"driver":  "vfio-pci",
				"id":      fmt.Sprintf("gpu%d", i),
				"iommufd": "iommufd0",
				"fd":      c.pass(dev),
				"bus":     "gpuport0",
				"addr":    fmt.Sprintf("0x0.%d", i),
			}
			if i == 0 && len(m.gpu.devices) > 1 {
				opts["multifunction"] = true
			}
			c.json("-device", opts)
		}
	}
	return c
}

func port(i int) string { return "port" + strconv.Itoa(i) }

// drive completes a virtio disk. The guest is told about errors of the real disk;
// by default a VM would stop when that is full.
func drive(d map[string]any) map[string]any {
	d["driver"], d["disable-legacy"], d["iothread"] = "virtio-blk-pci", "on", "io"
	d["werror"], d["rerror"] = "report", "report"
	return d
}

// readOnly describes a file with the plain content of a disk.
func readOnly(node, file string) map[string]any {
	return map[string]any{
		"node-name": node, "driver": "raw", "read-only": true,
		"file": map[string]any{"driver": "file", "filename": file, "read-only": true},
	}
}
