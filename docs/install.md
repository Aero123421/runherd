# Installation

Runherd consists of one server and any number of machines that run jobs. The server can be one of these machines. A Mac
mini, a small PC or a VM that is always on makes a good server; it needs little.

## What each system needs

### Memory and disk

A job gets a VM of a fixed [size](configuration.md#sizes-images-and-warm-vms), and the machine keeps a few GB for
itself:

| Memory of the machine | Jobs that it can run |
|---|---|
| 8 GB | `runherd-linux-small`, `runherd-linux-arm64-small`, `runherd-macos-small` |
| 12 GB or more | also `runherd-linux`, `runherd-linux-arm64`, `runherd-macos`, `runherd-windows` |
| 24 GB or more | also `runherd-linux-medium` |
| 48 GB or more, 8 CPUs | also `runherd-linux-large` |

Leave 60 GB of the disk free for Linux jobs, or 150 GB for jobs on macOS and Windows. `runherd setup` and `runherd join`
end with the sizes that fit on the machine, and say what is in the way of the others.

### Linux (x64, arm64)

- Hardware virtualization: `/dev/kvm` must exist. In a VM, turn on nested virtualization for it.
- QEMU 8.2 or newer and nftables:

  | | |
  |---|---|
  | Debian, Ubuntu (x64) | `sudo apt install qemu-system-x86 nftables` |
  | Debian, Ubuntu (arm64) | `sudo apt install qemu-system-arm qemu-efi-aarch64 nftables` |
  | Fedora, RHEL (x64) | `sudo dnf install qemu-kvm nftables` |
  | Fedora, RHEL (arm64) | `sudo dnf install qemu-kvm edk2-aarch64 nftables` |
  | Arch (x64) | `sudo pacman -S qemu-base nftables` |
  | Arch (arm64) | `sudo pacman -S qemu-base edk2-aarch64 nftables` |

- systemd, for `runherd setup` and `runherd join`. Without it, let your service manager run `runherd server` and
  `runherd agent`.

### macOS (Apple silicon)

- macOS 26 or newer.
- [Tart](https://tart.run) and Softnet: `brew install openai/tools/tart openai/tools/softnet`
  (a Mac without `brew` needs [Homebrew](https://brew.sh) first).
- Softnet keeps VMs away from your network and needs administrator rights for that. Give them to it now, and again after
  every update of Softnet:

  ```bash
  sudo chown root "$(brew --prefix)/bin/softnet"
  sudo chmod u+s "$(brew --prefix)/bin/softnet"
  ```

- Runherd runs as the signed-in user because macOS VMs need a user's session and an unlocked keychain.
- macOS asks whether Runherd may find devices on the local network, and does so [again after every update](#update).
  Allow it, otherwise this Mac reaches no server on another machine, and jobs of GitLab do not start on it. If the
  firewall of macOS is on, let it accept connections for `runherd`.
- Apple allows two macOS VMs at a time per Mac. Linux VMs do not count.

A Mac that works in a corner by itself needs this as well:

- With FileVault enabled, a user needs to unlock the Mac after a restart before the agent can run jobs.
- `sudo pmset -a sleep 0 autorestart 1` keeps it from falling asleep and switches it on again after a power cut.
- With Screen Sharing (System Settings → General → Sharing) you can log in and answer what macOS asks from another
  computer. SSH alone is not enough: `runherd setup` and `runherd join` need a user who is logged in at the screen.
- If the firewall is on, let connections to Runherd in when it is installed, and again after every update:

  ```bash
  sudo /usr/libexec/ApplicationFirewall/socketfilterfw --add /usr/local/bin/runherd
  sudo /usr/libexec/ApplicationFirewall/socketfilterfw --unblockapp /usr/local/bin/runherd
  ```

A MacBook runs jobs only while you are logged in. Logging out breaks off those that run, and so does closing the lid
unless power and a display are connected. Time Machine leaves out the agent's directory, where the disks of VMs are.

### Windows (x64)

- Windows 11 Pro, Enterprise or Education, or Windows Server 2022 or newer, with Hyper-V. Turn it on in a terminal with
  administrator rights and restart:

  ```powershell
  Enable-WindowsOptionalFeature -Online -FeatureName Microsoft-Hyper-V -All    # Windows 11
  ```

  ```powershell
  Install-WindowsFeature -Name Hyper-V -IncludeManagementTools                 # Windows Server
  ```

- Linux jobs work right away. Windows jobs need an image that you make once, see [images.md](images.md#windows).
- The Windows executable in this release is unsigned. [Smart App Control](https://learn.microsoft.com/en-us/windows/apps/develop/smart-app-control/overview)
  or your organization's application policy may block it. Use an evaluation host where the executable is permitted.
  Keep endpoint protection enabled.
- If a policy of your domain lists who may *Log on as a service*, the list needs `NT SERVICE\ALL SERVICES` for Runherd's
  server and `NT VIRTUAL MACHINE\Virtual Machines` for the VMs.
- For commands that these guides show with `sudo`, use a terminal with administrator rights and leave out `sudo`.

## Install the program

Linux and macOS:

```bash
curl -fsSL https://raw.githubusercontent.com/Aero123421/runherd/main/install.sh | sh
```

Windows, in a terminal with administrator rights:

```powershell
irm https://raw.githubusercontent.com/Aero123421/runherd/main/install.ps1 | iex
```

Both check the download against the checksums of the release and enforce HTTPS with TLS 1.2 or newer on downloads and
redirects. On Linux and macOS, `install.sh` downloads and verifies the binary as the invoking user in a private temporary
directory (preserving proxy and CA environment variables without running `curl` as root), validates `RUNHERD_VERSION`
and `RUNHERD_DIR` (absolute path with no `..`, control characters or backslashes, refusing to install into a symlink
with administrator rights), stages and re-verifies the checksum before replacing the binary atomically, and restarts
running services via `systemctl` or `launchctl`. On Windows, `install.ps1` requires 64-bit PowerShell and
administrator rights on AMD64, verifies ownership and DACLs of the target and parent directories (rejecting reparse
points, untrusted owners, null or empty DACLs, and non-administrator write rights). Both scripts keep the previous
binary if running `runherd version` on the new one fails.

The [releases](https://github.com/Aero123421/runherd/releases) also contain `.deb` and `.rpm` packages, and every file
carries a signed statement about where it was built:

```bash
gh attestation verify runherd-linux-x64 --repo Aero123421/runherd
```

## The first machine

Before making changes, you can check virtualization dependencies, disk space, memory, and required packages (no root
access or GitHub login required; add `--json` for scripts):

```bash
runherd setup --check
```

On Linux, re-run with `sudo` to also verify KVM, `/dev/vhost-net`, `/dev/net/tun`, nftables rules, and root-only
configuration or data directories (without root, those checks report warnings instead of failing). On a Mac, run
`--check` without `sudo`.

Add `--server-only` to skip virtualization checks on a machine that will only run the server.

```bash
sudo runherd setup
```

On a Mac leave out `sudo`, also in all other commands of `runherd`; on Windows use a terminal with administrator rights.

`setup` starts the server, lets the machine run jobs, and prints an address where you connect GitHub; on a Mac and on
Windows it also opens your browser. In the end it shows what to write into a workflow. You can repeat it: what is done
already is left alone. `--server-only` keeps jobs off this machine, `--no-github` skips GitHub.

If your browser is on another computer, forward a port as `setup` explains. Or install the program there, sign in, and
connect GitHub from there:

```bash
sudo runherd token create NAME --role admin    # on the server; prints a token
```

```bash
runherd login             # on your computer; asks for the token
runherd github connect
```

## More machines

On the server:

```bash
sudo runherd machine add
```

It prints a command to run on the new machine, with a token that works once and for an hour. Add options to that command
to say how much the machine gives:

| | |
|---|---|
| `--shared` | only take jobs while [nobody uses this computer](#a-computer-that-somebody-works-with) |
| `--hours "mon-fri 19:00-08:00"` | only take jobs at these times |
| `--cpu 4`, `--memory 8GiB` | no more than this for all VMs together |
| `--name NAME` | instead of the host name |

They are written to `agent.yaml`, where [more is possible](configuration.md#agent).

On the new machine, you can check virtualization dependencies, disk space, and memory first without a join token:

```bash
runherd join --check
```

For many machines at once, `sudo runherd machine add --uses 50 --valid 7d` makes one token for all of them. Let your
deployment tool run `runherd join -` and write the token to its standard input: arguments of a command can be seen by
everybody on the machine while it runs, and passing a token as an argument prints a warning.

### A computer that somebody works with

With `--shared`, a computer takes jobs once nobody has used it for five minutes. The same time has to pass after it was
switched on or has woken up. What counts as using it:

| | |
|---|---|
| Linux | keyboard, mouse, terminals (also over SSH), sound that plays on a sound card |
| macOS | keyboard, mouse, a program that keeps the display on, such as a film or a video call |
| Windows | keyboard, mouse, a program that fills the screen, such as a film, a game or a presentation |

If a computer with Linux never takes a job, something may keep its sound card open without a sound. Then this command
prints `RUNNING` in silence too:

```bash
grep state /proc/asound/card*/pcm*p/sub*/status
```

When somebody returns, no new jobs start, and those that run go on with low priority. The same happens when the times of
`--hours` end. Jobs get half of the memory at most, or 8 GiB if that is more.

While a job runs and nobody is there, the computer does not fall asleep by itself. Between jobs it does, as usual.
Whoever uses it can always send it to sleep, and then the job fails. To have the whole computer back at once:

```bash
sudo runherd service stop agent     # ends its jobs; "start" or the next start of the computer brings it back
```

GitHub jobs continue through an agent restart or update. GitLab jobs depend on an SSH tunnel that closes when
the agent or server restarts. To let a machine finish its jobs first, run `runherd machine drain NAME` on the server,
wait for the jobs to finish, then restart or update the agent. Run `runherd machine resume NAME` afterwards.

### Ports

| From | To | Port | |
|---|---|---|---|
| machines, command line, GitLab plugin | server | 7443/tcp | always needed |
| machines | machines | 7444/tcp | copies of cached data and images. Without it, Linux and Windows images have no automatic self-fetch fallback: import images on each machine that needs them or provide another source. (macOS machines prepare their own image.) |
| server and machines | internet | 443/tcp | GitHub or GitLab, images |

On Linux and macOS, `runherd setup` and `join` do not touch the firewall of the machine itself. On Windows they let
these connections in with a rule named `runherd-server` or `runherd-agent` (scoped to the Domain and Private profiles
and the configured ports, falling back to `7443` or `7444` if the configuration cannot be loaded). Updating a service
applies changes to those ports while keeping other changes you made to the rule; if you delete it, it comes back. Where
a policy makes Windows ignore it, the policy has to allow the same: TCP for the program
`C:\Program Files\Runherd\runherd.exe`.

Inside a VM, the guest cache forwarder listens on port `7471` by default and falls back to another free port if it is
already taken; the runner launcher reads the actual address automatically.

Hyper-V guests also need access to the agent's guest port (7470/tcp) and DNS (UDP and TCP port 53) on the host's
internal switch. Scope those rules to the guest subnet and the host's address on that switch. For image
builds, allow DHCP requests from UDP port 68 to UDP port 67 on that adapter. Keep these rules off the
external network.

The web interface only listens on the server's own `localhost:7480` until you
[change that](enterprise.md#web-interface).

## Update

Use the same installation method for updates. If you installed a `.deb` or `.rpm`, upgrade it with the package
manager. The package installs into `/usr/bin` while the script defaults to `/usr/local/bin`. Mixing them can leave
the service running a different version from the one your shell finds.

For multiple servers, follow the [upgrade order](ha.md#upgrades). Run the installer on servers before machines. The parts that run go on with the new version, and jobs of
GitHub do not notice. Jobs of [GitLab](gitlab.md#updates) would break off, so let them finish first. Machines may lag
behind the server by a minor version.

On Linux and macOS, if the shell installer cannot restart a service, check the service logs, fix the cause
and run the installer again. It remembers pending restarts in `.runherd-recovery/pending` in the installation
directory and keeps the previous executable as `.runherd-recovery/runherd.old` until they succeed.
Services that were stopped before the update and have no pending restart stay stopped. A restart failure
does not trigger an automatic downgrade. Check database compatibility before restoring an older version.

macOS takes the new version for another program, so it asks again whether Runherd may find devices on the local network.
Until somebody clicks *Allow* on its screen, this Mac does not reach a server on another machine. Where nobody sits in
front of it, allow your network once for all programs, with the addresses that you use, and restart the Mac:

```bash
sudo defaults write com.apple.network.local-network AllowedEthernetLocalNetworkAddresses -array "192.168.0.0/16"
sudo defaults write com.apple.network.local-network AllowedWiFiLocalNetworkAddresses -array "192.168.0.0/16"
```

[Apple describes](https://developer.apple.com/documentation/technotes/tn3179-understanding-local-network-privacy) these
two settings. They are for Ethernet and Wi-Fi. Whether they also cover the network of the VMs has not been tried.

## Back up and restore

With SQLite, the managed server service refuses to start if `runherd.db` or the master key is missing (for example,
when `data_dir` is unmounted), rather than initializing a fresh database and identity. Choose a new filename for each
snapshot. Runherd checks the copy with `PRAGMA quick_check` and checks for CA and signing records before publishing it.
Existing files stay untouched. Keep snapshots outside the database directory. SQLite reserves the names
`runherd.db-wal`, `runherd.db-shm` and `runherd.db-journal` beside the database even when it is closed.
Use the server account so SQLite creates any temporary WAL files with the right owner,
even if the backup is interrupted.

On a Linux service installation, create a private backup directory once and run both commands as `runherd`.

```bash
sudo install -d -m 0700 -o runherd -g runherd /var/backups/runherd
sudo -u runherd env STATE_DIRECTORY=/var/lib/runherd/server runherd backup /var/backups/runherd/snapshot.db
sudo -u runherd env STATE_DIRECTORY=/var/lib/runherd/server runherd backup verify /var/backups/runherd/snapshot.db
```

Keep the matching master key and configuration separately. Verification loads the configured key and checks
the CA and signing key on a private temporary copy. Allow temporary space for one extra copy. Use a standalone
backup file without WAL or journal files beside it. Pass `--config` if you use a different server configuration.
With PostgreSQL, use `pg_dump` and a [restore drill](ha.md#restore-drill). A database backup includes the cache
index. Cached data and image files remain on the machines.

To restore SQLite, stop all servers. Preserve the original directory, including `runherd.db`, `runherd.db-wal`
and `runherd.db-shm` together. Put the verified snapshot in an empty, private directory as `runherd.db` and
set `data_dir` to that directory. Restore the matching `master.key` there if you use the default key location.
Make the directory and files accessible to the server account. Keep the original address so machines can reconnect.

**Before restarting normally**, follow [recovery with live agents](ha.md#recover-with-live-agents) if any machine
or VM may have changed since the snapshot. Review removed machines and tokens even when all machines are offline.
Starting normally can terminate VMs missing from the restored database.

## Remove

```bash
sudo runherd machine remove NAME     # on the server; the machine's certificate stops working at once
```

```bash
sudo runherd service remove agent    # on the machine; "server" for the server
```

Removing the agent ends its VMs and takes back what they needed on the machine: on Linux the nftables tables
`inet runherd` and `arp runherd`, the address 10.213.0.1 of the interface `lo`, the iptables rules with the comment
`runherd` and the interfaces `rh+` in firewalld's zone `trusted`; on Windows the virtual switch, the NAT network and the
firewall rules `runherd-guests`, `runherd-builds`, `runherd-dns-udp` and `runherd-dns-tcp`.
IP forwarding stays on until the next start of the machine, because others may use it by
now.

The data, the settings and the program stay. To have nothing left, delete these as well, together with the directories
that you named in `server.yaml` or `agent.yaml`. If it is the server, [disconnect GitHub](github.md#connect) first.

- Linux, after `sudo apt remove runherd` or `sudo dnf remove runherd` if it came as a package:

  ```bash
  sudo rm -rf /var/lib/runherd /etc/runherd /usr/local/bin/runherd /usr/bin/runherd
  ```

  ```bash
  sudo userdel runherd    # the user that the server ran as
  ```

- macOS: `~/Library/Application Support/Runherd`, `~/Library/Logs/Runherd` and `/usr/local/bin/runherd`. For Tart and
  Softnet there is `brew uninstall tart softnet`.
- Windows: `C:\ProgramData\Runherd`, `C:\Program Files\Runherd`, and that folder in the environment variable `Path`.

## When something does not work

```bash
sudo runherd doctor
```

checks the machine it runs on and says how to fix what it finds. `runherd status` on the server does the same for
everything else, `runherd job show ID` explains why a job waits, and `runherd service status` shows where the logs are.

A job that stays queued at GitHub without appearing in `runherd job list` never reached Runherd: check that the
repository is in `runherd target list` and that `runs-on` names one of the sizes shown there.

VMs are deleted when they fail, so the agent's log on their machine keeps the last words: those of GitHub's runner, and
on Linux also the end of the VM's console.
