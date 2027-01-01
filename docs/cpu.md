# CPU Priority and Observation

This document covers backend relative CPU weighting (Phase 1b of #9) and guest
average CPU observation (Phase 2 of #9).

## Relative CPU weights (`cpu_reserve`)

When a VM is started with `Resources.CPUReserveMilli > 0` (`1000 = 1.0 core`),
backends apply relative scheduling weights so competing VMs favor higher-reserved
jobs without pinning cores. When `CPUReserveMilli == 0` (legacy sizes and image
builds), backends make no extra priority changes and preserve existing behavior.

### Yield interaction and restart restoration

All backends persist each reserve VM's baseline setting in its VM state so that:

- `Yield(true)` lowers every running VM (and VMs started while yielding) below
  the host owner's workload.
- `Yield(false)` restores each VM's own baseline weight instead of resetting
  every VM to a single default.
- After an agent restart, `Yield(false)` restores persisted baseline weights for
  surviving VMs.

### Backend behavior and limitations

| Backend | Mechanism | Baseline persistence | Limitations |
|---|---|---|---|
| **Hyper-V (Windows)** | `Set-VMProcessor -RelativeWeight` = `clamp(round(cpu_reserve_milli / 10), 10, 10000)` | `vm.json` (`weight`, omitted when legacy) | On Windows 11, `vmmem*` process priority is binary (`Idle` when yielding, `Normal` otherwise). Passing explicit `yielding` ensures fractional reserves (`weight < 100`) stay `Normal` when not yielding. |
| **QEMU (Linux)** | Per-vCPU-ratio `nice` (0..19) inside `SCHED_NORMAL` via `SchedSetAttr`, approximating `cpu_reserve / cpu` at ~1.25× per nice step; applied to all VM threads and matching `vhost-<pid>` kernel threads. `Yield(true)` uses `SCHED_IDLE` + idle I/O priority. | `vm.json` (`cpu`, `cpu_reserve_milli`, omitted when legacy) | Uses `nice` rather than cgroup v2 `cpu.weight`, so no systemd `Delegate=cpu` / `ProtectControlGroups` unit changes are required. `nice` applies per thread rather than per VM aggregate; cgroup v2 remains a future upgrade option if exact VM-wide shares are needed. |
| **Tart (macOS)** | Best-effort Darwin `nice` (0..19) via `PRIO_PROCESS` for the Tart/VM processes found by `lsof`. `Yield(true)` uses `PRIO_DARWIN_BG`. | `guests/<name>/cpu-reserve` (not created when legacy) | macOS has no cgroups and `Virtualization.framework` scheduling is best-effort. |

Shared conversion helpers live in [weight.go](../internal/vm/weight.go)
(`vm.HyperVWeight` and `vm.ReserveNice`).

## Average CPU observation in jobs

For a completed job, open **Jobs** and select the job, or run `sudo runherd job show ID`.
The average expresses time spent running on CPUs in units of one fully occupied core.
For example, an average of 0.8 on a four-vCPU VM corresponds to about 20% of its total CPU capacity.
Compare measurements across several runs before tuning a reservation. A short build step can still use all four vCPUs.

On Linux guests, `runherd-guest` samples aggregate ticks and logical CPU count
from `/proc/stat` alongside `peak_memory_mib`:

- Calculation uses `(deltaBusy / deltaTotal) * numCPU * 1000` (millicores),
  excluding double-counting of `guest` and `guest_nice`, so it is immune to
  wall-clock jumps.
- Scope: measures the runner execution window from runner launch to completion
  or exit (matching `peak_memory_mib`).
- Values are sent in `avg_cpu_milli` on `/guest/v1/job-completed` (logged in the
  job output) and `/guest/v1/exited` (stored in `api.RunResult.AvgCPUMilli`).
- The agent logs:
  - `Runherd: the job used X.Y CPUs on average (N allocated, M reserved).` when
    `cpu_reserve` is set.
  - `Runherd: the job used X.Y CPUs on average (N allocated).` when legacy.

### Unsupported or missing data

On non-Linux guests (macOS, Windows), when `/proc/stat` is unreadable or
incomplete, when counters regress, or when elapsed time is shorter than one tick
per logical CPU, `avg_cpu_milli` is `0` (omitted from JSON) and no CPU summary
line is logged.
