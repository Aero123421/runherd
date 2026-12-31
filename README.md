# Runherd

Runherd runs the jobs of GitHub Actions and GitLab CI on your own Mac, Windows and Linux machines. Every job gets a
virtual machine of its own that is thrown away afterwards, and what jobs cache stays on fast disks right next to them.

[日本語](README.ja.md)

```yaml
jobs:
  test:
    runs-on: runherd-linux   # instead of ubuntu-latest
```

- **One pool out of many machines.** Servers, Macs, the PC under your desk: one program on each. They only make outgoing
  connections to one server in your network, so there is nothing to open and no shared storage.
- **A clean VM for every job.** Nothing is left for the next one. Jobs reach the internet, but nothing in your network.
- **The cache is next door.** `actions/cache` and everything built on it work unchanged. SSDs hold what is in use, hard
  disks the rest, and machines copy from each other. Each repository has a cache of its own unless you decide otherwise.
- **Everyday computers are welcome.** They can take jobs only while nobody uses them, or only at night, with as many
  CPUs and as much memory as you like to give.
- **Personal accounts and organizations** on GitHub, GitHub Enterprise Server, and GitLab, from the same pool.
- **What companies need:** single sign-on, roles, an audit log that shows tampering, keys in a KMS or HSM, standby
  servers with PostgreSQL, Prometheus metrics.

> [!NOTE]
> Runherd is new. See [what has been tried so far](#what-has-been-tried-so-far) before you rely on it.

## Start

On the first machine, Linux or Mac:

```bash
curl -fsSL https://raw.githubusercontent.com/Aero123421/runherd/main/install.sh | sh
```

```bash
sudo runherd setup   # on a Mac without sudo
```

That starts the server, lets this machine run jobs, and prints an address where you connect GitHub. In the end it shows
what to write after `runs-on` in a workflow. With 12 GB of memory that can be `runherd-linux` or `runherd-macos`, with
8 GB `runherd-linux-small` or `runherd-macos-small`. The first job waits a few minutes, because an image is being built.

[Installation](docs/install.md) covers Windows, packages and what each system needs.

### More machines

On the server:

```bash
sudo runherd machine add
```

It prints a command to run on the new machine. For somebody's own computer, add how much it should give:

```bash
sudo runherd join TOKEN --shared --cpu 4 --memory 8GiB
```

## Everyday use

There is not much to do: results are where they always are, in the job's log at GitHub or GitLab. When you want to look:

| | |
|---|---|
| `runherd status` | what runs, what waits, and what needs attention with how to fix it |
| `runherd job show ID` | why a job waits |
| `runherd machine drain NAME` | let a machine finish its jobs before you work on it |
| `runherd pause` | start nothing new anywhere; running jobs go on |
| `runherd doctor` | find out what is wrong with this machine |
| `runherd ui` | the same in a browser |

Every command prints JSON with `--json`, for scripts and AI agents.

![The web interface: running jobs, and three machines, one of which is in use by its owner](docs/overview.png)

## What each machine runs

| Machine | Needs | Runs |
|---|---|---|
| Linux, x64 or arm64 | KVM and QEMU | Linux |
| Mac with Apple silicon | [Tart](https://tart.run) | macOS and Linux |
| Windows 11 Pro or Server, x64 | Hyper-V | Windows and Linux |

VMs come in [sizes](docs/configuration.md#sizes-images-and-warm-vms), and you can define your own.

## What has been tried so far

| | |
|---|---|
| Tried, on Linux | whole jobs in real virtual machines, with cache, volumes, Docker, and restarts of every part in between; installing and updating. `actions/cache`, BuildKit and gitlab-runner were the real ones, GitHub and GitLab themselves were stand-ins |
| Not tried yet | jobs from the real GitHub and GitLab; Macs; Windows; the server in Kubernetes; how fast it is on real hardware |

Please [open an issue](https://github.com/Aero123421/runherd/issues) when something does not work, and also when it does.

## Documentation

- [Installation](docs/install.md), updates, backups, removal
- [GitHub](docs/github.md): accounts, organizations, forks, GitHub Enterprise Server
- [GitLab](docs/gitlab.md)
- [Cache](docs/cache.md): what to expect, faster `node_modules`, hard disks, sharing
- [Images](docs/images.md): your own tools, macOS, Windows
- [Companies](docs/enterprise.md): sign-in, roles, audit, keys, standby servers, networks
- [Configuration](docs/configuration.md): every option
- [Architecture](docs/architecture.md) and [threat model](docs/threat-model.md)

## Licence

[Apache 2.0](LICENSE). On Macs, Runherd starts Tart, a separate program with its own
[licence](https://github.com/openai/tart/blob/main/LICENSE) that you install yourself.
