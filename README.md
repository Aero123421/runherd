<div align="center">

<img src="docs/images/logo.svg" width="88" alt="">

# Runherd

**Run GitHub Actions and GitLab CI on your own machines.**<br>Every job gets a fresh VM. The next job can reuse its cache, even on another machine.

[![Latest release](https://img.shields.io/github/v/release/Aero123421/runherd?color=ffc60a)](https://github.com/Aero123421/runherd/releases/latest)
[![CI](https://github.com/Aero123421/runherd/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Aero123421/runherd/actions/workflows/ci.yml)
[![Apache 2.0](https://img.shields.io/badge/license-Apache%202.0-17171a)](LICENSE)

[Quick start](#quick-start) · [How it works](#how-it-works) · [Test coverage](#test-coverage) · [Documentation](#documentation) · <a href="README.ja.md" lang="ja">日本語</a>

</div>

![Runherd dashboard showing four running jobs, three machines and their CPU and memory usage](docs/images/overview.png)

In this example, `rack-01` runs the build and two tests while `mac-mini` builds the iOS app.
Runherd pauses new jobs on `office-pc` while someone is using it.

## Quick start

[Runherd v0.2.0](https://github.com/Aero123421/runherd/releases/tag/v0.2.0) is an evaluation release.
Start with one Linux machine that runs both the server and the jobs. See [what we've tested](#test-coverage).

### 1. Install Runherd

For the `runherd-linux` example, use an x64 Linux host with at least 12 GB of RAM, systemd, KVM (`/dev/kvm`),
QEMU 8.2 or later and nftables. Check the [disk and package requirements](docs/install.md#what-each-system-needs) first.

```bash
curl -fsSL https://raw.githubusercontent.com/Aero123421/runherd/main/install.sh | sh
```

<details>
<summary>Host requirements and guest operating systems</summary>

| Host | Requirements | Guest OS |
|---|---|---|
| [Linux x64 or arm64](docs/install.md#linux-x64-arm64) | KVM, QEMU and nftables | Linux |
| [Mac with Apple silicon](docs/install.md#macos-apple-silicon) | macOS 26 or later, Tart and Softnet | macOS and Linux |
| [Windows x64](docs/install.md#windows-x64) | Hyper-V | Linux and [Windows (bring your own image)](docs/images.md#windows) |

On a Mac, use the same installer as on Linux. On Windows, read the [known limitations](#test-coverage) before running the [installer](docs/install.md#install-the-program) in an elevated 64-bit PowerShell session.
Omit `sudo` from Runherd commands on both platforms.

A [server that only schedules jobs](docs/install.md#the-first-machine) needs no virtualization. Use `runherd setup --server-only` and [add another machine](#add-a-machine) to run jobs.

</details>

### 2. Connect GitHub or GitLab

Run `runherd setup --check` to check virtualization, disk space and memory before signing in.
It makes no changes. Add `--server-only` on a host that won't run jobs.

**GitHub Actions** · Run `sudo runherd setup` and open the URL it prints to create and install your [GitHub App](docs/github.md#connect).
Choose a size listed by setup, then change `runs-on` in an existing workflow under `.github/workflows/`.

```diff
 jobs:
   test:
-    runs-on: ubuntu-latest
+    runs-on: runherd-linux
```

**GitLab CI** · If you only use GitLab, start with `sudo runherd setup --no-github`.
[Configure GitLab Runner and the Runherd plugin](docs/gitlab.md#set-up). This `.gitlab-ci.yml` example assumes you registered the runner with the tag `runherd-linux`.

```yaml
test:
  tags: [runherd-linux]
  image: node:24
  script: npm ci && npm test
```

### 3. Follow the first job

Trigger the workflow or pipeline as usual. The first job may wait a few minutes while Runherd prepares the VM image.
On the server, check the queue and get a one-time link to the dashboard.

```bash
sudo runherd status
sudo runherd ui
```

The dashboard shows which machine picked up the job. Follow the logs in GitHub or GitLab.

<details>
<summary>Commands for troubleshooting and maintenance</summary>

| Task | Command |
|---|---|
| See why a job is waiting | `sudo runherd job show ID` |
| Check which VM sizes your machines can run | `sudo runherd size list` |
| See job counts and execution time over the past week | `sudo runherd usage --window 7d` |
| Find the active server in an HA setup | `sudo runherd leader` |
| Diagnose the local machine | `sudo runherd doctor` |
| Let a machine finish its jobs before maintenance | `sudo runherd machine drain NAME` |
| Put it back into service | `sudo runherd machine resume NAME` |
| Pause or resume new jobs across the pool | `sudo runherd pause` or `sudo runherd resume` |

For scripts, request JSON with `sudo runherd status --json`.

</details>

## How it works

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/how-en-dark.svg">
  <img src="docs/images/how-en-light.svg" width="100%" alt="The Runherd server assigns jobs to a Linux server, a Mac mini and an idle PC. Each job gets a separate VM. The machines share cached data.">
</picture>

- **Scheduling.** The server picks a machine that can run the requested [VM size](docs/configuration.md#sizes-images-and-warm-vms). Its agent starts a fresh VM and removes it when the job finishes.
- **Caching.** Each machine stores [cache entries](docs/cache.md) on disk. By default, each repository has its own cache. A job can read an entry while another machine sends it. This works with `actions/cache`, `setup-node`, BuildKit's `type=gha` and GitLab's `cache:`.
- **Networking.** You don't need to open a port to the internet. Machines connect to the server and to each other over your [private network](docs/install.md#ports).

### Add a machine

[Install Runherd](docs/install.md#install-the-program) on the new machine and run `runherd join --check` to check its prerequisites.
Then run `sudo runherd machine add` on the server to get a single-use token.
For a Linux workstation, run the command below and paste the token into standard input.

```bash
sudo runherd join - --shared --cpu 4 --memory 8GiB
```

This caps all VMs together at four CPUs and 8 GiB of RAM. With [`--shared`](docs/install.md#a-computer-that-somebody-works-with), the machine takes jobs after five idle minutes.
When you return, the workstation stops accepting new jobs. Running jobs continue at low priority.

## Test coverage

- **Linux.** We ran jobs in real VMs against simulated GitHub and GitLab services. We also tested cache transfers and server failover across two Linux machines.
- **Windows.** The executable is unsigned. [CI](https://github.com/Aero123421/runherd/actions/workflows/ci.yml) tests service setup, local CLI access, restart and removal on Windows Server 2025.
- **Still untested.** Jobs from live GitHub or GitLab, VM jobs on macOS and Windows hosts, passthrough on physical GPUs, and Kubernetes deployments.

## Documentation

| Task | Guides |
|---|---|
| Install and maintain Runherd | [Downloads and verification](docs/releases/v0.2.0.md) · [Installation](docs/install.md) · [Upgrades](docs/install.md#update) · [Backups](docs/install.md#back-up-and-restore) |
| Configure jobs | [GitHub Actions](docs/github.md) · [GitLab CI](docs/gitlab.md) · [VM images](docs/images.md) · [Cache volumes on Linux](actions/cache/README.md) |
| Plan capacity | [CPU reservations and weights](docs/cpu.md) · [GPU passthrough](docs/gpu.md) · [Usage and reference costs](docs/usage.md) |
| Transfer data | [Parallel and delta transfers](docs/peer-transfers.md) · [Background cache replication](docs/replication.md) |
| Operate a pool | [Configuration](docs/configuration.md) · [Single sign-on and roles](docs/enterprise.md) · [High availability](docs/ha.md) |
| Understand the design | [Architecture](docs/architecture.md) · [Threat model](docs/threat-model.md) |

[Build and test Runherd](CONTRIBUTING.md) · [Report an issue](https://github.com/Aero123421/runherd/issues) · [Report a security issue privately](SECURITY.md)

Runherd uses the [Apache 2.0 license](LICENSE). On macOS, you install Tart separately under [its own license](https://github.com/openai/tart/blob/main/LICENSE).
