<div align="center">

<img src="docs/images/logo.svg" width="88" alt="">

# Runherd

**Run GitHub Actions and GitLab CI on your own Mac, Windows and Linux machines.<br>A fresh VM for every job. The cache right next to it.**

[![CI](https://github.com/Aero123421/runherd/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Aero123421/runherd/actions/workflows/ci.yml)
[![Licence: Apache 2.0](https://img.shields.io/badge/license-Apache%202.0-17171a)](LICENSE)

[Quick start](#quick-start) · [Documentation](#documentation) · [Status](#status) · [日本語](README.ja.md)

</div>

```diff
 jobs:
   test:
-    runs-on: ubuntu-latest
+    runs-on: runherd-linux
```

That is the whole change to a workflow. Results stay where they are, in the job's log at GitHub or GitLab.

## How it works

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/how-en-dark.svg">
  <img src="docs/images/how-en-light.svg" width="100%" alt="The Runherd server in your network asks GitHub and GitLab for jobs and hands them out to your machines. Each job runs in a VM of its own. Every machine keeps a cache, and machines copy from each other.">
</picture>

1. The server gets a job from GitHub. For GitLab, `gitlab-runner` passes the jobs on to it.
2. A machine with room starts a new VM, which runs this one job.
3. The VM is thrown away. What the job cached stays on the machine's disks for the next one.

The server only makes outgoing connections to GitHub, and so do the machines to the server. Nothing in your network has to
be opened to the internet.

## Why Runherd

- **All your machines are one pool.** Servers, Macs and the PC under your desk need one program each.
- **Jobs cannot leave a mess.** Every job starts in a clean VM. It reaches the internet, but nothing in your network
  unless you allow it.
- **Caches do not cross the internet.** `actions/cache`, the caches of `setup-node` and others, and Docker layers with
  `type=gha` work unchanged. SSDs hold what is in use, hard disks the rest. Each repository has a cache of its own.
- **Your PC stays yours.** It can take jobs only while nobody uses it, or only at night, with as many CPUs and as much
  memory as you want to give.
- **It fits one person and a company.** Personal accounts, organizations, GitHub Enterprise Server and GitLab share the
  pool. Single sign-on, roles, a tamper-evident audit log, keys in a KMS or HSM, standby servers and Prometheus metrics
  are there [when you need them](docs/enterprise.md).

The end of a job's log at GitHub says what happened. For example:

```text
Runherd: runherd-linux with 4 CPUs and 8 GiB of memory, started for this job only.
Runherd: the job used up to 3.2 of 8 GiB of memory.
Runherd: restored "npm-3f9a1c" (512 MiB) from this machine's SSD in 0.4 s.
```

## Quick start

> [!NOTE]
> [Runherd v0.1.0](https://github.com/Aero123421/runherd/releases/tag/v0.1.0) is the first release for evaluation.
> The [release notes](docs/releases/v0.1.0.md) cover downloads, verification and testing limits.

**1. Check what the first machine needs.** To run jobs, Linux needs KVM, QEMU and nftables, a Mac needs Tart and
Softnet, and Windows needs Hyper-V. A server without an agent needs none of these.
See the [requirements for your system](docs/install.md#what-each-system-needs).

**2. Install.** On Linux or a Mac:

```bash
curl -fsSL https://raw.githubusercontent.com/Aero123421/runherd/main/install.sh | sh
```

On Windows, use 64-bit PowerShell as administrator. The executable is unsigned. Check your [application policy](docs/install.md#windows-x64) first.

```powershell
irm https://raw.githubusercontent.com/Aero123421/runherd/main/install.ps1 | iex
```

**3. Set up.** Run `sudo runherd setup` on Linux or `runherd setup` on a Mac or in an elevated Windows terminal.
This starts the server, prepares the local agent if virtualization is available, and prints the URL for connecting
GitHub. Use `--server-only` to keep jobs off this machine.

**4. Change `runs-on`.** The setup ends with the names that fit on your machine. With 12 GB of memory that can be
`runherd-linux` or `runherd-macos`, with 8 GB `runherd-linux-small` or `runherd-macos-small`. The first job waits a few
minutes, because an image is being built.

### Add more machines

On the server, this prints a command to run on the new machine:

```bash
sudo runherd machine add
```

On somebody's own computer, add how much it should give:

```bash
sudo runherd join - --shared --cpu 4 --memory 8GiB
```

On macOS and Windows, omit `sudo`. On Windows, enable Hyper-V before joining and use an elevated terminal.
Paste the join token on standard input so it does not appear in process lists.

## What runs where

| Machine | Needs | VMs |
|---|---|---|
| Linux, x64 or arm64 | KVM and QEMU | Linux |
| Mac with Apple silicon | [Tart](https://tart.run) | macOS and Linux |
| Windows 11 Pro or Server, x64 | Hyper-V | Windows and Linux |

There are ready-made [sizes](docs/configuration.md#sizes-images-and-warm-vms), and you can define your own with the CPUs,
memory and disk that you want.

## Look inside

![The web interface: running jobs, and three machines, one of which is in use by its owner](docs/images/overview.png)

| | |
|---|---|
| `runherd status` | what runs, what waits, and how to fix what needs attention |
| `runherd job show ID` | why a job waits |
| `runherd machine drain NAME` | let a machine finish its jobs before you work on it |
| `runherd pause` | start nothing new anywhere; running jobs go on |
| `runherd doctor` | find out what is wrong with this machine |
| `runherd ui` | the web interface |

Every command prints JSON with `--json`, for scripts and AI agents.

## Status

Runherd is at `v0.1.0`, an initial evaluation release, and nobody has used it in production yet.

| | |
|---|---|
| **Tried on Linux** | whole jobs in real VMs with cache, volumes and Docker; restarts of every part in between; installing, updating and removing. `actions/cache`, BuildKit and gitlab-runner were the real ones, GitHub and GitLab were stand-ins |
| **Automatic tests only** | macOS and Windows. End-to-end jobs in VMs on these hosts are still untested |
| **Not tried** | jobs from the real GitHub and GitLab, the server in Kubernetes, speed on real hardware |

If you try it, please [tell us how it went](https://github.com/Aero123421/runherd/issues), also when everything works.

## Documentation

| | |
|---|---|
| [Release notes (v0.1.0)](docs/releases/v0.1.0.md) | downloads, verification, Windows flow, known limitations |
| [Installation](docs/install.md) | every system, updates, backups, removal |
| [GitHub](docs/github.md) | accounts, organizations, forks, GitHub Enterprise Server |
| [GitLab](docs/gitlab.md) | setting up `gitlab-runner` |
| [Cache](docs/cache.md) | what gets faster, faster `node_modules`, hard disks, sharing |
| [Images](docs/images.md) | your own tools, macOS, Windows |
| [Companies](docs/enterprise.md) | sign-in, roles, audit, keys, standby servers, networks |
| [Configuration](docs/configuration.md) | every option |
| [Architecture](docs/architecture.md) | how the parts work together |
| [Threat model](docs/threat-model.md) | what is protected from whom, and what is not |

## Contributing

[CONTRIBUTING.md](CONTRIBUTING.md) says how to build and test. Please report security problems
[in private](SECURITY.md).

## Licence

[Apache 2.0](LICENSE). On Macs, Runherd starts Tart, a separate program with its own
[licence](https://github.com/openai/tart/blob/main/LICENSE) that you install yourself.
