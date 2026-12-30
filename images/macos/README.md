# macOS images

Every Mac prepares its macOS image by itself: it downloads an image for [Tart](https://github.com/openai/tart), boots
it, runs [`provision.sh`](provision.sh) and then your own script in it as root, shuts it down and clones it for every
job. It does so again when you change something below or when the image gets too old (`rebuild`), and keeps using the old
one until the new one is ready.

The default source is `ghcr.io/cirruslabs/macos-tahoe-base:latest`, which has Homebrew and the usual command line tools
but no Xcode. `provision.sh` adds what Runherd needs and leaves alone what is there already.

## Another source and more tools

In the server's configuration:

```yaml
images:
  macos-arm64:
    source: ghcr.io/cirruslabs/macos-tahoe-xcode:latest # any image in a registry that Tart can pull
    provision: |
      #!/bin/sh
      set -eu
      sudo -H -u "$SUDO_USER" /opt/homebrew/bin/brew install swiftlint
```

The script may be in any language that its first line names. `$SUDO_USER` is the user that jobs run as; Homebrew refuses
to run as root. When a script fails, the state of the image shows why, and `logs/` in the agent's directory for VMs has
all of its output.

Images with Xcode are large: expect a download of 50 GB or more, and twice as much on the disk. For a registry that asks
for a password, run `tart login` once on each Mac, as the user that the agent runs as.

## What a source has to bring along

- macOS 15.5 or newer for Apple silicon. A Mac may be unable to start a macOS that is newer than its own.
- A user that is logged in automatically and may use `sudo` without a password.
- [Tart's guest agent](https://github.com/openai/tart-guest-agent), through which the scripts get into the VM, and which
  makes the file system as large as the disk.
- `jq` and access to the internet.
- System integrity protection should be off, because macOS then lets `provision.sh` grant permissions to jobs. Otherwise
  it asks on the screen, where nobody answers, when a job wants to take a screenshot, for example.

The `macos-*-base` and `macos-*-xcode` images of [Cirrus Labs](https://github.com/cirruslabs/macos-image-templates) have
all of this. The `macos-*-vanilla` images have not.

## What is in the finished image

- GitHub's runner in `/opt/runherd/runner`, with its version in `runherd-version`, and `gitlab-runner`.
- `dev.runherd.guest`, a launch agent that waits for the folder `/Volumes/My Shared Files/runherd` and starts the program
  in it, which runs the job. Its output is in `/opt/runherd/state/guest.log`.
- Jobs get the environment that `~/.zprofile` sets, as in a terminal, and may use `sudo` without a password.
- An SSH server that is off and takes no passwords. It is started for jobs of GitLab only.
- No screen lock, no sleep, no software updates and no Spotlight.
