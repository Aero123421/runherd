# Installation

Runherd consists of one server and any number of machines that run jobs. The server can be one of these machines. A Mac
mini, a small PC or a VM that is always on makes a good server; it needs little.

## What each system needs

### Linux (x64, arm64)

- Hardware virtualization: `/dev/kvm` must exist. In a VM, turn on nested virtualization for it.
- QEMU 8.2 or newer and nftables:

  | | |
  |---|---|
  | Debian, Ubuntu (x64) | `sudo apt install qemu-system-x86 nftables` |
  | Debian, Ubuntu (arm64) | `sudo apt install qemu-system-arm qemu-efi-aarch64 nftables` |
  | Fedora, RHEL | `sudo dnf install qemu-kvm nftables` |
  | Arch | `sudo pacman -S qemu-base nftables` |

- systemd, for `runherd setup` and `runherd join`. Without it, let your service manager run `runherd server` and
  `runherd agent`.

### macOS (Apple silicon)

- macOS 26 or newer. VMs also run on macOS 14 and 15, but nothing keeps their jobs away from your network there, so you
  have to agree to that with `network: { unprotected: true }` in the agent's [configuration](configuration.md).
- [Tart](https://tart.run) and Softnet: `brew install openai/tools/tart openai/tools/softnet`
  (a Mac without `brew` needs [Homebrew](https://brew.sh) first).
- Softnet keeps VMs away from your network and needs administrator rights for that. Give them to it now, and again after
  every update of Softnet:

  ```bash
  sudo chown root "$(brew --prefix)/bin/softnet"
  sudo chmod u+s "$(brew --prefix)/bin/softnet"
  ```

- Runherd runs as a program of the signed-in user, because macOS VMs need a user's session and an unlocked keychain. On a
  Mac without a person in front of it, turn on automatic login in System Settings → Users & Groups.
- macOS asks once whether Runherd may find devices on the local network. Allow it, otherwise the VMs cannot be reached.
  If the firewall of macOS is on, let it accept connections for `runherd`.
- Apple allows two macOS VMs at a time per Mac. Linux VMs do not count.

A Mac that works in a corner by itself needs this as well:

- FileVault is off (System Settings → Privacy & Security), because otherwise there is no automatic login. Whoever
  carries this Mac away gets at everything on it, so keep nothing else there.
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
  Enable-WindowsOptionalFeature -Online -FeatureName Microsoft-Hyper-V -All
  ```

- Linux jobs work right away. Windows jobs need an image that you make once, see [images.md](images.md#windows).

## Install the program

Linux and macOS:

```bash
curl -fsSL https://raw.githubusercontent.com/runherd/runherd/main/install.sh | sh
```

Windows, in a terminal with administrator rights:

```powershell
irm https://raw.githubusercontent.com/runherd/runherd/main/install.ps1 | iex
```

Both check the download against the checksums of the release. The [releases](https://github.com/runherd/runherd/releases)
also contain `.deb` and `.rpm` packages, and every file carries a signed statement about where it was built:

```bash
gh attestation verify runherd-linux-x64 --repo runherd/runherd
```

## The first machine

```bash
sudo runherd setup
```

On a Mac leave out `sudo`, also in all other commands of `runherd`; on Windows use a terminal with administrator rights.

`setup` starts the server, lets the machine run jobs, and connects GitHub in your browser. It can be repeated: what is
done already is left alone. `--server-only` keeps jobs off this machine, `--no-github` skips GitHub.

If the server has no browser, `setup` prints an address. Forward the port from your computer as it explains, or run
`runherd github connect` there after `runherd login`.

## More machines

On the server:

```bash
sudo runherd machine add
```

It prints a command to run on the new machine, with a token that works once and for an hour. Add options to that command
to say how much the machine gives:

| | |
|---|---|
| `--shared` | only take jobs while nobody uses this computer |
| `--hours "mon-fri 19:00-08:00"` | only at these times |
| `--cpu 4`, `--memory 8GiB` | no more than this for all VMs together |
| `--name NAME` | instead of the host name |

They are written to `agent.yaml`, where [more is possible](configuration.md#agent).

When somebody returns to a computer that joined with `--shared`, jobs that run already go on with low priority, and no new
ones start.

For many machines at once, `sudo runherd machine add --uses 50 --valid 7d` makes one token for all of them. Let your
deployment tool run `runherd join -` and write the token to its standard input: arguments of a command can be seen by
everybody on the machine while it runs.

### Ports

| From | To | Port | |
|---|---|---|---|
| machines, command line, GitLab plugin | server | 7443/tcp | always needed |
| machines | machines | 7444/tcp | copies of cached data and images; without it every machine fetches for itself |
| server and machines | internet | 443/tcp | GitHub or GitLab, images |

`runherd setup` and `join` do not touch the firewall of the machine itself. The web interface only listens on the server's
own `localhost:7480` until you [change that](enterprise.md#web-interface).

## Update

Run the installer again on every machine, the server first. The parts that run go on with the new version, and jobs of
GitHub do not notice. Jobs of [GitLab](gitlab.md#updates) would break off, so let them finish first. Machines may lag
behind the server by a minor version.

## Back up and restore

The server's data directory holds everything: the database, the private CA and the master key.

```bash
sudo runherd backup /var/backups/runherd.db
```

copies the database while the server runs. Keep a copy of `master.key` somewhere else: without it the secrets in the
database cannot be read, and with both, somebody has all of them. With PostgreSQL use `pg_dump`.

To restore, install the program, put the copy back as `runherd.db` together with `master.key` into the data directory,
and run `runherd setup`. Machines find the server again if it has the same address. Tokens and machines that you removed
after the copy was made are back, so remove them again. Cached data is on the machines and needs no backup.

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
firewall rules named `runherd`. IP forwarding stays on, because others may use it by now.

The data stays in the directories named in [configuration.md](configuration.md) until you delete them.

## When something does not work

```bash
sudo runherd doctor
```

checks the machine it runs on and says how to fix what it finds. `runherd status` on the server does the same for
everything else, `runherd job show ID` explains why a job waits, and `runherd service status` shows where the logs are.

A job that stays queued at GitHub without appearing in `runherd job list` never reached Runherd: check that the
repository is in `runherd target list` and that `runs-on` names one of the sizes shown there.
