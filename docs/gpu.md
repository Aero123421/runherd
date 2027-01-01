# GPU passthrough

Runherd v0.2 supports **opt-in** PCIe GPU passthrough and scheduling on **dedicated Linux QEMU/KVM** hosts only. It uses
preconfigured `vfio-pci` devices with Linux `iommufd` and VFIO cdev file-descriptor passing so QEMU stays unprivileged.

Runherd **never** loads or unloads kernel modules, binds or unbinds host GPU drivers, changes `/dev/vfio/*`
permissions, or modifies GRUB, initramfs, or udev rules.

## Requirements

- Linux kernel **6.6 or later** with `CONFIG_IOMMUFD` and `CONFIG_VFIO_DEVICE_CDEV` (`/dev/iommu` and
  `/sys/bus/pci/devices/<bdf>/vfio-dev/vfio*` present).
- **QEMU 9.0 or later** (non-GPU hosts continue to work with QEMU 8.2+).
- IOMMU enabled in firmware and kernel boot parameters (`intel_iommu=on` or `amd_iommu=on`).
- On x86_64 hosts, **OVMF UEFI firmware** installed (`ovmf` on Debian/Ubuntu or `edk2-ovmf` on Fedora/RHEL/Arch).
- Agent running with `mode: dedicated` on Linux.
- Every non-bridge PCI function in the GPU's IOMMU group **pre-bound to `vfio-pci`** before the agent starts.
- Primary GPU function exposes a sysfs `reset` file (`/sys/bus/pci/devices/<bdf>/reset`).

When `gpus` is configured in `agent.yaml`, `runherd service install/restart agent` emits `LimitMEMLOCK=infinity`,
`DeviceAllow=/dev/iommu rw`, and `DeviceAllow=char-vfio-dev rw` in the systemd unit. Agents without `gpus` keep the
tighter default `DevicePolicy=closed` policy without `LimitMEMLOCK`.

## Configuration

### Host (`agent.yaml`)

Specify explicit PCI BDF addresses (`domain:bus:slot.func`, lower case) rather than numeric IOMMU group IDs, which can
shift across BIOS or kernel updates:

```yaml
# agent.yaml
mode: dedicated
gpus:
  - id: gpu0                 # optional stable local slot name (defaults to primary BDF)
    class: rtx-4090          # lowercase token matched by server.yaml
    devices:                 # every non-bridge PCI BDF in the GPU's IOMMU group
      - "0000:01:00.0"
      - "0000:01:00.1"
    vendor_device: "10de:2684" # optional check against the primary function
```

### Server (`server.yaml`)

```yaml
# server.yaml
sizes:
  runherd-gpu-4090:
    os: linux
    arch: x64
    cpu: 8
    memory: 32GiB
    disk: 128GiB
    image: linux-x64
    gpu:
      class: rtx-4090        # optional; omit to match any GPU class
      count: 1               # 0 or 1 in v0.2
```

GPU sizes:

- Are supported for `os: linux` only.
- Cannot be listed under `warm`.
- Are not offered by `Offered` or scheduled onto absent/legacy agents that do not report `state.gpus`.
- Never fall back to a CPU-only VM or claim a CPU-only warm VM.

Non-GPU jobs still prefer CPU-only machines when available so idle GPU hosts stay free for GPU workloads.

## Runtime behavior and safeguards

- **Read-only probe**: on startup and periodic probes, the agent checks QEMU >= 9.0, `/dev/iommu`, active
  `iommu_groups`, every listed BDF's `vfio-pci` binding, matching IOMMU group membership, whole-group completeness
  (no unlisted non-bridge siblings), `vfio-dev/vfio*` cdev existence, primary function `reset` support, optional
  `vendor_device`, `RLIMIT_MEMLOCK`, and x86_64 OVMF firmware. Any failure fails closed and reports the reason on the
  machine status.
- **Unprivileged FD passing**: the agent opens `/dev/iommu`, each VFIO cdev, and per-VM copies of OVMF firmware files
  and passes them to QEMU via inherited file descriptors (`-object iommufd,id=iommufd0,fd=...` and
  `-device vfio-pci,iommufd=iommufd0,fd=...`).
- **QEMU adjustments for GPU VMs**:
  - `virtio-balloon-pci` is omitted because free-page reporting is incompatible with VFIO DMA-pinned guest memory.
  - x86_64 GPU VMs boot with OVMF (`pflash0`/`pflash1`) and `-global q35-pcihost.pci-hole64-size=64G` for large BARs.
- **Slot persistence, recovery, and quarantine**:
  - `gpu_slots` is written to `vm.json` before starting QEMU and stays reserved until `Destroy` confirms QEMU has exited.
  - After teardown, the agent re-validates the PCI device in sysfs and reopens the VFIO cdev. If a device fell off the
    bus (`0xffff`), lost its `vfio-pci` binding, or cannot be reopened, the slot is quarantined and withheld from
    scheduling until the agent is restarted after host recovery.
  - If startup recovery encounters any unverified survivor process, missing/unrecoverable VM record, or unreadable
    `vm.json`, all GPU slots on that host are conservatively withheld until recovery is cleared and the agent restarts.
- **Image builds**: image builds never request or attach GPUs.

## Security considerations

Passing a physical PCIe GPU into a VM expands the host trust boundary compared to CPU-only VMs. A job with root inside
a GPU VM may attempt GPU firmware/VBIOS attacks, trigger fatal PCIe errors (AER) that hang or panic the host, or observe
residual VRAM data if hardware reset is incomplete.

Use `allow_forks: false` and restrict GPU pools to trusted repositories and machine labels.

## Honest hardware limitations (v0.2)

- **Not validated on real GPU hardware in this implementation**: verification covered configuration validation,
  scheduler/fleet placement, QEMU command generation, fake-sysfs probing/quarantine/recovery, and systemd unit
  rendering. Test on your specific host firmware, IOMMU grouping, GPU model, and guest image before production use.
- **One dedicated GPU group per host** and **one GPU VM at a time**.
- **Linux QEMU/KVM only** (no macOS Tart or Windows Hyper-V GPU passthrough).
- **No dynamic host setup**: operators must handle IOMMU kernel parameters, `vfio-pci` binding, and OVMF installation.
- **No warm pools** for GPU sizes.
- **UEFI boot requirement on x86_64**: verify your guest image boots cleanly under OVMF UEFI (Ubuntu 24.04 cloud images
  support UEFI).
- **Reset quirks**: some consumer GPUs have incomplete Function Level Reset (FLR) or vendor-specific reset bugs even
  when sysfs exposes a `reset` file; quarantine detects sysfs/cdev failures but cannot guarantee VRAM clearing or
  recovery from every hardware wedging bug.
- **Memory pinning**: VFIO pins all guest RAM in host memory for the duration of a GPU VM, so size host memory limits
  accordingly.
