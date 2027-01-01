# Images

An image is what a VM boots from. Runherd takes care of the ones for Linux and macOS. An image for Windows has to be
made by you, because nobody may hand out copies of Windows.

```bash
sudo runherd image list
```

Every image contains GitHub's runner, and GitHub gives no more jobs to a runner when a newer version has been out for 63
days, or for 30 with GitHub Enterprise Server. So images are made new every week (`rebuild`). The machine that made the
previous one keeps it for a rollback, unless a new image needs the room: `runherd image list` shows what can be
activated, and `runherd image activate ID` goes back to it.

Runherd picks the previous build by activation order rather than wall-clock time. If a database from an older version
already holds multiple retired builds without that order, it keeps them until the next activation records which build
was active last.

## Linux

One of your machines builds the image, starting from Ubuntu 24.04, and the others copy it. It contains what most jobs on
`ubuntu-latest` need: Git, Docker with Buildx and Compose, Node.js, Python, a C toolchain, `gh`, `jq` and so on. It does
not contain every tool that GitHub installs; the `setup-…` actions fetch theirs as usual, and you can add your own:

```yaml
# server.yaml
images:
  linux-x64:
    provision: |                    # runs as root at the end of the build
      apt-get update
      apt-get install -y postgresql-client imagemagick
```

After `runherd service restart server` a new image is built. Jobs run with the old one until it is ready. To build one
right now:

```bash
sudo runherd image build linux-x64
```

If the script fails, the old image stays in use, and `runherd status` shows the end of its output.

The build runs in a VM with up to 4 CPUs and 4 GiB of memory, but never more than the machine's `limits`. It does not
wait for jobs that run there already, and new ones only get what it leaves. A machine where VMs may use less than 2 CPUs
or 2 GiB cannot build. A build also takes 20 GiB of free disk space, besides the twentieth of the disk, at most 20 GiB,
that always stays free. What the cache can give back counts as free.

A job that installs packages itself needs `sudo apt-get update` before `sudo apt-get install`, because the image has no
lists of packages. They would soon be out of date.

Every VM starts without container images. A job with `postgres` as a service downloads it each time, and Docker Hub
limits how often one address may do that. Put the ones that you use a lot into the image:

```yaml
# server.yaml
images:
  linux-x64:
    provision: |
      docker pull postgres:17
      docker pull node:24
```

If you have a registry mirror of your own, write it to `/etc/docker/daemon.json` in the same way.

The machine that builds the image decides what is in it. If you do not trust all machines alike, choose the builders:

```yaml
# server.yaml
images:
  linux-x64:
    builders: { trusted: "yes" }    # set with: runherd machine label build-01 trusted=yes
```

Runherd selects an online machine that supports the platform, accepts work and matches the `builders` labels.
Drained machines and machines already building another image are ineligible. Among eligible machines, the
following preferences apply in order.

1. Machines with enough room to build (at least 2 CPUs and 2 GiB of memory).
2. Machines that did not fail the previous attempt and are not resting.
3. Dedicated or scheduled machines (`mode: dedicated` or `mode: schedule`) over shared workstations (`mode: shared`). A
   single shared workstation can still build an image when it is the only eligible machine.
4. Machines with no running VMs.
5. Machines with a usable peer URL (`peer.listen` / `peer.url`) so other machines can copy the image.
6. Machines using the QEMU backend.

If other online machines need the image but none of its online holders can serve it, a 15-minute timer starts.
It resets when a holder advertises a usable peer URL or the demand disappears. Once the timer expires, Runherd
can rebuild an automatically built image on a machine with a peer URL. It waits for a busy dedicated builder
when appropriate. A manual rebuild of an image in this state also favors a machine that can serve its peers.

Check `runherd status` if no eligible machine can serve the image. An imported image or a missing `source`
requires operator action.

For another image next to the standard one, add an entry with a name of your own and use it in a size:

```yaml
# server.yaml
images:
  linux-browsers:
    provision: |                    # jobs run as the user runner, so it is the one who needs the browsers
      sudo -iu runner npx --yes playwright install --with-deps
sizes:
  runherd-linux: {}
  runherd-linux-browsers: { image: linux-browsers }
```

A list of `sizes` replaces the default one, so repeat those that you still want.

You can also bring a complete image: a QCOW2 file with
[what an image provides](architecture.md#what-an-image-provides). Import and activate it as described for
[Windows](#windows). Runherd never puts a build of its own in its place, so it is up to you to renew it every month.
`runherd image build linux-x64` goes back to the one that Runherd makes.

## macOS

Every Mac prepares the image for itself, from the images that Cirrus Labs publishes for Tart. The first download has
more than 25 GB. The default one contains macOS and Homebrew. For apps take one with Xcode:

```yaml
# server.yaml
images:
  macos-arm64:
    source: ghcr.io/cirruslabs/macos-tahoe-xcode:latest
```

`provision` works as for Linux. The VM that prepares the image has up to 4 CPUs and 8 GiB of memory, and at least 2 CPUs
and 4 GiB. What the image needs is described in [images/macos](../images/macos/README.md).

## Windows

You need installation media and a licence for Windows 11 or Windows Server, and a machine with Hyper-V. On that machine,
download *Source code (zip)* of the newest [release](https://github.com/Aero123421/runherd/releases/latest), unpack it, and
open PowerShell as an administrator in its folder `images\windows`. Then it is one script, which runs for an hour or two
without questions:

```powershell
powershell -ExecutionPolicy Bypass -File build.ps1 -Iso D:\windows-server-2025.iso -Output D:\windows.vhdx
```

```powershell
runherd image import windows-x64 D:\windows.vhdx
```

This takes free disk space for two more copies of the file, one of them only for a moment.

An imported image is only used after an administrator has agreed, because it decides what runs in every job. On the
server:

```bash
sudo runherd image list
```

```bash
sudo runherd image activate ID
```

**Do this again every month.** GitHub stops giving jobs to old runners, and Runherd cannot make the new image for you.
`runherd status` reminds you in time. The [README of the script](../images/windows/README.md) explains the details.
