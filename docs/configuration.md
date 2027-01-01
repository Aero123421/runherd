# Configuration

Runherd works without a configuration file. Write one when you want something other than the defaults, and put only that
into it.

| System | Server | Agent |
|---|---|---|
| Linux | `/etc/runherd/server.yaml` | `/etc/runherd/agent.yaml` |
| macOS | `~/Library/Application Support/Runherd/server.yaml` | `~/Library/Application Support/Runherd/agent.yaml` |
| Windows | `C:\ProgramData\Runherd\server.yaml` | `C:\ProgramData\Runherd\agent.yaml` |

The data is in `/var/lib/runherd/server` and `/var/lib/runherd/agent` on Linux, and next to these files, in the
directories `server` and `agent`, on macOS and Windows.

`runherd config check server` finds mistakes, and `runherd config show server` prints the effective settings.
It masks database and proxy URL credentials. The same works for `agent`. Changes apply after
`runherd service restart server` (or `agent`). Running GitHub jobs go on; restarting the server or an agent breaks
GitLab's SSH tunnel and ends running GitLab jobs (see [GitLab updates](gitlab.md#updates)).

Below, a value is the default unless its comment says *example*. Sizes are written like `64GiB`, times like `90s`, `6h`
or `14d`.

Quote names, labels and other text that YAML would interpret as a number, boolean, date or null.
For example, write `name: "123"` and `machines: {gpu: "true"}`. Leave numeric limits and boolean settings unquoted.

## Server

### Basics

On Linux the server runs as the user `runherd`, who has to be able to read this file and those that it names. When the
service is installed, files in `/etc/runherd` that only root can read are opened to the group `runherd`; files elsewhere
are left alone.

`runherd setup` and `runherd service restart server` create the directories of `data_dir`, `audit.file` and `log.file`
if they are missing. On Linux they give them to this user, and also the files in `data_dir`, which may come from a
backup. Directories of yours that exist already stay as they are. So name ones that only the server uses, such as
`/var/log/runherd`, and none in a home directory, which the service does not see. To move `data_dir`, stop the server,
move the directory, change the setting and restart.

For a new SQLite server, run `runherd setup` before installing the service separately. Setup prepares the database
and default `master.key` before installing the service. On Linux, let setup create a custom `data_dir` or make sure the
`runherd` service account already owns it. If only a database file, SQLite sidecar (`-wal`, `-shm`, `-journal`) or
default key remains, setup stops. The service also refuses to start if the database or key is missing. Check the
mount and restore matching files from your backup.

On Windows the server runs as `NT SERVICE\runherd-server`. The same two commands give this account all rights to these
directories, also to ones that exist already, so name some that only the server uses, such as
`C:\ProgramData\Runherd\logs`. They also let it read the files directly in `C:\ProgramData\Runherd` that are named here
and the default `master.key` in `data_dir`, even when that file has its own protected access list.
For a file elsewhere, grant the service read access explicitly.

```powershell
icacls D:\certs\ui.key /grant "NT SERVICE\runherd-server:R"
```

```yaml server.yaml
data_dir: /var/lib/runherd/server   # the database, the private CA and the master key

listen: ":7443"                     # machines, the command line and the GitLab plugin; always TLS

urls:                               # example. How machines reach this server, best first.
  - https://ci.example.com:7443     # Default: all its addresses in the LAN and its host name.

# With PostgreSQL, several servers can stand by for each other; see enterprise.md. Default: SQLite in data_dir.
database: postgres://runherd@db.example.com/runherd     # example
database_password_file: /etc/runherd/db-password        # example
revoked_agents: [agt-0123456789abcdef]                  # example. Keep these enrollment IDs removed after a restore.

master_key:                         # encrypts the secrets in the database
  file: /var/lib/runherd/server/master.key              # made on the first start
  # command: [vault, kv, get, -field=key, secret/runherd]   prints the key instead

proxy: http://proxy.example.com:3128                    # example. For the server itself. Default: as in the environment.
ca_file: /etc/ssl/company-ca.pem                        # example. Extra certificates for the server and Linux and macOS images.

log:
  level: info                       # debug, info, warn, error
  format: text                      # text, json
  file: /var/log/runherd/server.log # example. Default: what `runherd service status` shows.
```

`revoked_agents` lists exact enrollment IDs from an external record of machine removals. A normal leader removes
matching machines before opening its listeners. Use the same list on every server. Machine names and wildcards
are invalid. See [recovery with live agents](ha.md#recover-with-live-agents) before restoring an older backup.

### Sizes, images and warm VMs

A size is the shape of a VM. Its name is what people write after `runs-on`. If you list sizes, your list replaces the
default one:

| Size | System | CPUs | Memory | Disk |
|---|---|---|---|---|
| `runherd-linux` | Linux x64 | 4 | 8 GiB | 64 GiB |
| `runherd-linux-small` | Linux x64 | 2 | 4 GiB | 64 GiB |
| `runherd-linux-medium` | Linux x64 | 4 | 16 GiB | 64 GiB |
| `runherd-linux-large` | Linux x64 | 8 | 32 GiB | 64 GiB |
| `runherd-linux-arm64` | Linux arm64 | 4 | 8 GiB | 64 GiB |
| `runherd-linux-arm64-small` | Linux arm64 | 2 | 4 GiB | 64 GiB |
| `runherd-macos` | macOS arm64 | 4 | 8 GiB | 100 GiB |
| `runherd-macos-small` | macOS arm64 | 2 | 4 GiB | 100 GiB |
| `runherd-windows` | Windows x64 | 4 | 8 GiB | 100 GiB |

[install.md](install.md#memory-and-disk) says which of them fit on a computer with how much memory.
When the active image reports a virtual disk size, Runherd reserves at least that much space per VM, including warm
VMs. For example, an image with a 64 GiB virtual disk needs a reservation of 64 GiB even if its file takes only 2 GiB
and the size specifies `disk: 10GiB`.

Set `cpu_reserve` when different sizes share a host differently. It separates the vCPUs shown to the guest (`cpu`) from
the real CPU cores reserved against the machine's `room.cpu` (stored internally in integer millicores, rounded up).
Values must be finite numbers from `0.25` to `cpu`. For example, on an 8-core machine with the default `cpu_ratio: 2`,
one build VM (`cpu: 4, cpu_reserve: 4`) and four test VMs (`cpu: 4, cpu_reserve: 1`) together reserve 8.0 cores while
exposing 20 vCPUs. Image build VMs reserve 1.0 real core per CPU. Leaving `cpu_reserve` unset keeps the legacy
`cpu_ratio` accounting unchanged. On machines with `limits.cpu` (or `cpu_ratio: 1`), Runherd still enforces the host's
vCPU ceiling so `cpu_reserve` cannot bypass the owner's limit. Prometheus reports real-core reservations as
`runherd_machine_reserved_cpus` alongside the existing `runherd_machine_used_cpus` vCPU total.

The reservation also influences [relative CPU weights](cpu.md) when the host is busy. It does not pin physical cores.
Linux guests report average CPU usage in job logs. See [Usage](usage.md) for execution time and optional reference
rates, and [GPU passthrough](gpu.md) for host preparation and scheduling constraints.

`sizes.<name>.machines` restricts a size to machines carrying those labels. It is combined with `github[].machines`,
`gitlab.machines`, and `warm.<name>.machines` using AND semantics. Conflicting values for the same label key are
rejected by `runherd config check server` when they appear under `warm` or an explicit `github[].labels` entry;
otherwise the conflicting size is not offered for that target. Changing `cpu_reserve` or `sizes.<name>.machines` retires
idle warm VMs of that size.

```yaml server.yaml
sizes:                              # example
  runherd-linux: {}                 # everything has a default: linux, x64, 4 CPUs, 8GiB, 64GiB
  build-server:
    os: linux                       # linux, macos, windows
    arch: x64                       # x64, arm64
    cpu: 32
    cpu_reserve: 16                 # example. Real cores reserved per VM (0.25 to cpu). Default: cpu / machine cpu_ratio.
    memory: 64GiB
    disk: 200GiB
    image: linux-x64                # an entry of images
    machines: { tier: build }       # example. Only machines with these labels.
    gpu:                            # example. Dedicated Linux VFIO passthrough; see gpu.md.
      class: rtx-4090               # optional; empty matches any GPU class
      count: 1                      # 0 or 1 in v0.2

warm:                               # example. VMs that are booted already, so that jobs start at once. Default: none.
  runherd-linux:
    count: 2                        # minimum number of warm VMs
    max: 4                          # omit for a fixed pool
    idle_timeout: 10m               # required when max exceeds count
    hours: mon-fri 08:00-20:00      # only then; default: always
    machines: { team: web }         # preboot only on machines with these labels

images:                             # example. See images.md. Entries change the built-in ones or add new ones.
  linux-x64:
    os: linux
    arch: x64
    source: https://cloud-images.ubuntu.com/minimal/releases/noble/release/ubuntu-24.04-minimal-cloudimg-amd64.img
    provision: |                    # runs as root at the end of the build, for tools that all jobs need
      apt-get install -y postgresql-client
    rebuild: 7d                     # how old an image may get. Much more than two weeks is risky: GitHub gives no jobs to old runners.
    builders: { trusted: "yes" }    # only machines with these labels build it. Default: any machine.
```

During `hours`, Runherd keeps `count` VMs ready if there is room. It stops them outside those hours or while paused.
Jobs take priority over idle VMs. To grow the pool after a burst, set `max` above `count` and choose a positive
`idle_timeout`. Both counts are limited to 100.

For example, if three jobs overlap on eligible machines with the settings above, Runherd tries to keep three VMs
ready for the next burst. After ten minutes without another burst it returns to two. The target follows the highest
concurrency seen at placement during that interval, up to four. Jobs waiting for a machine do not count. Restarting
the server clears this history.

`machines` limits where Runherd preboots VMs and measures demand. Any job allowed to run on the machine can take
a matching VM. To restrict jobs to particular machines, also set `machines` under GitHub or GitLab. Runherd retires
idle VMs when the size definition or the required machine labels change.

### GitHub

`runherd github connect` stores the credentials of a GitHub App in the database, so nothing is needed here. An entry
with the App's name sets rules for it. An entry with a `client_id` brings an App that you made yourself.

```yaml server.yaml
github:                             # example
  - name: acme                      # as in `runherd github list`
    only: [acme, someone/dotfiles]  # accounts or repositories. Default: every one that the App is installed on.
    except: [acme/secret-project]
    labels: [runherd-linux]         # sizes to offer. Default: all that a machine can run.
    runner_group: default           # which repositories of an organization may use these runners, set at GitHub
    min_jobs: 2                     # give this App priority below two VMs
    max_jobs: 20                    # at the same time. Default: as many as fit.
    machines: { team: web }         # only machines with these labels
    allow_forks: false              # reject fork pull requests and workflow_run jobs from forks

  - name: internal
    url: https://github.example.com # GitHub Enterprise Server. Default: https://github.com
    client_id: Iv23liExample
    private_key_file: /etc/runherd/github.pem

  - name: with-a-hardware-key
    client_id: Iv23liExample2
    sign_command: [/usr/local/bin/sign-with-hsm]        # gets the bytes on standard input, prints the RS256 signature in base64
```

`min_jobs` gives an App priority for the next available matching machine while it has fewer than that many VMs
across its scale sets. The default is zero. Running jobs keep their VMs, and other Apps may use idle capacity.
If several Apps are below their minimum, they take turns in the usual queue order. The minimum cannot exceed
a configured `max_jobs`. A minimum does not guarantee capacity when too few machines match.

### Jobs and network

```yaml server.yaml
jobs:
  max_duration: 6h                  # how long a job may take; then its VM is destroyed
  boot_timeout: 5m                  # a VM that is not ready by then is replaced

network:
  allow_private:                    # example. Jobs reach the internet but nothing in your network, except for this.
    - 10.0.8.0/24                   # Default: nothing.
  block: [130.92.0.0/16]            # example. Networks of yours with public addresses, which look like the internet.
  proxy: http://10.0.5.20:3128      # example. How jobs and image builds reach the internet, if they need a proxy.
  allow_proxy: true                 # example. Allow TCP to just the configured IPv4 address and proxy port.
  no_proxy: [.example.com]          # example. Names that they reach without it, besides the addresses in allow_private.
```

`allow_proxy` defaults to false. Enable it for a private proxy using an HTTP or HTTPS URL with a literal IPv4
address. The exception permits TCP to the proxy port (80 or 443 by default). Choose a separate machine outside
the guest subnet and `network.block`. A broader `allow_private` entry still allows other ports. Remove any
such entry that you added solely for the proxy. Jobs can read credentials embedded in the URL. Restrict the
destinations at the proxy itself. See [enterprise networking](enterprise.md#networks).

### Cache

```yaml server.yaml
cache:
  disabled: false
  scope: repository                 # who may read what a default branch wrote: repository, group, organization
  groups:                           # example. For scope group.
    frontend: [acme/website, acme/shop]
  retention: 14d                    # entries that nobody used for this long are dropped
  max_size_per_repo: 50GiB          # beyond this, the ones not used for the longest time go
  max_entry_size: 20GiB
  write_events: [push, schedule, workflow_dispatch, repository_dispatch, release, merge_group, delete, create]
```

`write_events` are the events whose jobs may write to the cache of a branch. Pull requests always write to a cache of
their own. Be careful with `pull_request_target`, `issue_comment` and `workflow_run`: they often handle a stranger's
code in the name of the default branch.

### Usage and reference pricing

Reference pricing is off by default. Runherd ships no built-in vendor rates and no default currency. See
[usage and reference costs](usage.md) for measurement boundaries, rounding rules, and disclosures.

```yaml server.yaml
pricing:                            # example. Reference hosted-runner rates per minute; default: none.
  currency: USD                     # 3-letter uppercase ISO 4217 code (e.g. USD, JPY, EUR)
  round_to: 1m                      # per-job ceiling unit, whole seconds from 1s to 1h (default: 1m)
  min_duration: 1m                  # minimum billed duration per started job, 0s to 1h (default: round_to)
  exclude: [acme/public-docs]       # accounts or owner/repo excluded from cost
  rates:                            # per-minute rate by size name; unlisted sizes are unpriced
    runherd-linux: "0.016"
    build-server: "0.128"
```

### GitLab

```yaml server.yaml
gitlab:
  min_vms: 2                        # example. Give GitLab priority below two VMs.
  max_vms: 10                       # example. Default: as many as fit.
  machines: { team: web }           # example. Only machines with these labels.
```

`min_vms` works like GitHub’s `min_jobs` across all GitLab groups together. Its default is zero and it cannot
exceed a configured `max_vms`.

### People

Without any of this, whoever can become an administrator on the server's machine is an administrator of Runherd, and the
web interface opens with `runherd ui`. [enterprise.md](enterprise.md) shows how to connect single sign-on.

```yaml server.yaml
ui:
  listen: 127.0.0.1:7480            # "off" turns it off
  url: http://localhost:7480        # how browsers reach it
  urls:                             # example. Allowlisted HTTPS peer UI origins shown on standby pages.
    - https://runherd-1.example.com
    - https://runherd-2.example.com
  cert: /etc/runherd/ui.crt         # example. Needed for any address other than localhost,
  key: /etc/runherd/ui.key          # example. unless a proxy with TLS is in front.

auth:
  session: 12h                      # then people sign in again
  trusted_proxies: [127.0.0.1/32]   # example. Leave empty for direct connections.
  oidc:                             # example
    issuer: https://login.example.com
    client_id: runherd
    client_secret_file: /etc/runherd/oidc-secret
    groups_claim: groups
    scopes: [openid, email, profile]
    revalidate_every: 15m
    trusted_jwks_origins: [https://keys.example.com]
  roles:                            # example. The highest role that matches counts; nobody else gets in.
    - role: admin                   # viewer, operator, admin
      groups: [platform]
    - role: operator
      users: [aiko@example.com]
      targets: [acme, zed/site]     # only for these accounts or repositories

audit:
  retention: 400d
  file: /var/log/runherd/audit.jsonl                    # example. A copy of every new event for your log collector.

metrics:
  listen: 127.0.0.1:9464            # example. Prometheus, at /metrics and without sign-in. Default: off.
```

Runherd ignores `X-Forwarded-For` by default. Set `auth.trusted_proxies` to the addresses or networks of reverse
proxies that supply the client address. Include loopback only when a trusted proxy runs on the server itself.

For OpenID Connect, Runherd accepts a signing key URL on the issuer's origin. If your provider serves keys on another
origin, list that HTTPS origin in `trusted_jwks_origins`. Leave the list empty otherwise. Runherd checks sessions
against the provider's UserInfo endpoint every 15 minutes by default when the session supports it. A temporary
provider outage delays that check. The session lifetime still applies.

The server keeps the provider's access and refresh tokens in memory. After a restart or a change of leader,
the next server uses the last verified claims until the next check is due. The browser must then sign in again.
A change of issuer or client ID invalidates sessions bound to the previous provider. Back-channel logout also
works across a change of leader for sessions created by this version. Older sessions without a provider binding
require a fresh sign-in once the first check is due.

## Agent

The agent service requires absolute paths for `data_dir`, `vm_dir` and `log.file`. If you change `vm_dir` while VMs
remain in the previous directory (or while inspecting it fails), the agent keeps using the previous directory until
those VMs are gone. Stopping or removing the agent cleans both directories.

On Linux, use dedicated directories for the agent's data, VMs, cache tiers and logs. The CLI creates missing
directories before installing, starting or restarting the agent. Mount any separate disks first. After changing
a path, run `sudo runherd service restart agent` to update the systemd unit's list of writable directories.
The previous VM directory stays on that list while recorded, but the CLI leaves it alone if it is missing.
For example, put the log in `/var/log/runherd-agent/` so the rest of `/var/log` stays read-only.

On Windows, others who use the computer can often change what is in a new directory on another disk. Close one that you
name here, for the cache or for VMs, before Runherd uses it:

```powershell
icacls D:\runherd /inheritance:r /grant "*S-1-5-18:(OI)(CI)F" "*S-1-5-32-544:(OI)(CI)F"    # SYSTEM, administrators
```

```yaml agent.yaml
name: build-01                      # example. Default: the host name.
data_dir: /var/lib/runherd/agent
vm_dir: /var/lib/runherd/agent/vms  # the disks of running VMs; must be on an SSD

mode: dedicated                     # dedicated: always work, and never fall asleep
                                    # shared: only while nobody uses this computer
                                    # schedule: only during hours, and stay awake then
hours: mon-fri 19:00-08:00, sat-sun 00:00-24:00         # example. Default: always.
shared:
  idle_after: 5m                    # how long its owner must be away, also after it was switched on or has woken up
  on_battery: false                 # also work on battery power

limits:                             # what all VMs together may use
  cpu: 8                            # example. Default: all.
  memory: 16GiB                     # example. Default: all but a reserve for the system; in mode shared half of it,
                                    # or 8GiB if that is more.
  disk: 200GiB                      # example. Default: all but a reserve.
  vms: 4                            # example. Default: as many as fit.
cpu_ratio: 2                        # how many CPUs of VMs share a real one; jobs often wait for disk and network.
                                    # Default: 1 if there is a limits.cpu, otherwise 2.

cache:
  tiers:                            # example. Default: one directory in data_dir.
    - path: /var/lib/runherd/agent/cache
      kind: auto                    # auto, ssd, hdd
      max: 400GiB                   # Default: 40% of an SSD, 90% of an HDD; in mode shared 10%, at most 50GiB.
    - path: /mnt/hdd/runherd        # what nobody used for a while moves here; create this directory yourself
      kind: hdd
  demote_after: 3d                  # "a while"

peer:                               # other machines copy cached data and images from here
  listen: ":7444"                   # "off" turns it off
  url: https://build-01.example.com:7444                # example. Default: this machine's address in the LAN.

network:
  subnet: 10.213.0.0/16             # choose a range that does not overlap your network
  dns: [10.0.0.53]                  # example. Default: the servers this machine uses. On Macs, macOS decides about both.
  unprotected: false                # run VMs even if they cannot be kept away from the local network; Linux always can

nested: false                       # lets jobs run VMs themselves, such as the Android emulator. A hostile job gets
                                    # more to attack.

gpus:                               # example. Dedicated Linux QEMU/KVM VFIO passthrough; see gpu.md.
  - id: gpu0                        # optional stable local slot name (default: primary BDF)
    class: rtx-4090                 # matched by sizes.<name>.gpu.class
    devices:                        # every non-bridge PCI BDF in the same IOMMU group
      - "0000:01:00.0"
      - "0000:01:00.1"
    vendor_device: "10de:2684"      # optional guard against PCI renumbering (primary function)

proxy: http://proxy.example.com:3128                    # example. For downloads. Default: as in the environment.

log:
  level: info
  format: text
  file: /var/log/runherd-agent/agent.log  # example. Keep the agent's logs separate from the server's logs.
```

Before changing `network.subnet`, drain the machine, wait for its jobs to finish and stop any remaining
VMs. On Linux a subnet change can end running VMs. Hyper-V can keep VMs with addresses on the old
subnet, so make sure they have stopped before restarting the agent with the new subnet.

On a Mac, `network.subnet` and `network.dns` have no effect, because macOS decides about both.
`nested` is for Linux VMs only and needs an M3 or newer. Tart downloads the images for macOS, and it uses the proxy from
System Settings instead of `proxy`.
