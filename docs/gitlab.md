# GitLab

GitLab's own program `gitlab-runner` takes the jobs. A plugin lets it run them on the machines of Runherd, each in a
fresh VM, from the same pool as the jobs of GitHub.

## Set up

The generated configuration gives GitLab Runner a shared S3 key. Each runner that holds it can read and write
**all GitLab caches on this Runherd server**. The group limits which VMs the runner can manage. Cache paths
keep projects with the same ID on different GitLab instances apart during normal use. Use separate Runherd
deployments for runner administrators who must not have access to one another's caches.

1. Create a runner in GitLab under *Settings → CI/CD → Runners* of a project or group, or in the admin area for
   everybody. Give it a tag, such as `runherd-linux`, and keep its token, which starts with `glrt-`.

2. [Install gitlab-runner](https://docs.gitlab.com/runner/install/) on a Linux computer that is always on. Runherd's
   server is a good place: gitlab-runner only passes the jobs on.

3. On the same computer, the program `fleeting-plugin-runherd` has to be in the path. Runherd's `.deb` and `.rpm`
   packages contain it. Without them:

   ```bash
   sudo curl -fsSL -o /usr/local/bin/fleeting-plugin-runherd \
     https://github.com/Aero123421/runherd/releases/latest/download/fleeting-plugin-runherd-linux-x64
   ```

   ```bash
   sudo chmod +x /usr/local/bin/fleeting-plugin-runherd
   ```

4. On Runherd's server, print a configuration:

   ```bash
   sudo runherd gitlab config --url https://gitlab.example.com --group linux --size runherd-linux
   ```

   Leave out `--url` for gitlab.com. `--url` must use `https://` unless you pass `--allow-insecure-http` (only on a
   trusted private network; tokens and job data are then sent unencrypted and a warning is printed). `--group` takes up
   to 100 letters, digits, dots, dashes, underscores and slashes, starting with a letter or digit; Runherd matches
   GitLab group names exactly (without GitHub account/repository case-folding) and derives a valid token name (up to
   63 characters) automatically. `runherd size list` shows which sizes your machines can run. Put the configuration into
   `/etc/gitlab-runner/config.toml`, fill in the token of step 1, and restart:

   ```bash
   sudo systemctl restart gitlab-runner
   ```

   The file contains secrets and must stay readable for root only. If you store the Runherd access token separately via
   `access_file` in `plugin_config`, on Unix it must be a regular file owned by the user running `gitlab-runner` and
   not accessible to group or others (`chmod 600`).

Jobs load their code from GitLab. If its address is private or in the network of your machines, name it in
[`network.allow_private`](configuration.md#jobs-and-network) in `server.yaml`, or they cannot reach it.

## Use

```yaml
# .gitlab-ci.yml
test:
  tags: [runherd-linux]
  image: node:24
  services: [postgres:17]
  cache:
    key: { files: [package-lock.json] }
    paths: [.npm/]
  script:
    - npm ci --cache .npm
    - npm test
```

On Linux a job runs in the container that `image:` names, on a Docker of its own, and `cache:` is kept by
[Runherd's cache](cache.md). On macOS and Windows a job runs directly in the VM.

Runherd ends a VM six hours after its job began, even if GitLab gives the job more time. `jobs.max_duration` in
[`server.yaml`](configuration.md#jobs-and-network) changes that.

## More sizes

One gitlab-runner serves any number of sizes. For each, create another runner in GitLab, and add the `[[runners]]`
section of

```bash
sudo runherd gitlab config --url https://gitlab.example.com --group mac --size runherd-macos
```

to the same file. Every section needs a `--group` name of its own. A group belongs to one `gitlab-runner` at a time:
while another runner holds an active SSH tunnel in that group (or requests VMs with a different key), Runherd refuses
takeover with a conflict error until it stops or disconnects. After changes to the file, restart gitlab-runner: it
reads the part about VMs only when it starts.

## How many VMs

- `max_instances` in `config.toml` is the most that one section uses. `concurrent`, at the top of the file, counts for
  all sections together.
- `gitlab.max_vms` in `server.yaml` is the most that all of GitLab gets, so that something is left for GitHub.
- `[[runners.autoscaler.policy]]` says how many VMs wait for jobs, and when. `warm` in `server.yaml` is only for GitHub.

If the machines are full or Runherd is paused, gitlab-runner waits for up to three times `instance_acquire_timeout`,
which is 45 minutes unless you change it. Then the job fails. GitLab can
[repeat](https://docs.gitlab.com/ci/yaml/#retry) it.

## Faster jobs

A fresh VM has no container images, so every job would load its `image:` from the internet, and GitLab's own helper
image as well. Put the ones you use often into [an image of your own](images.md):

```yaml
# server.yaml
images:
  linux-gitlab:
    provision: |
      docker pull node:24
      docker pull registry.gitlab.com/gitlab-org/gitlab-runner/gitlab-runner-helper:x86_64-v19.7.0
sizes:
  runherd-linux: { image: linux-gitlab }
```

The version is that of your gitlab-runner. Docker still asks the registry whether an image has changed, and loads only
what has.

gitlab-runner looks for jobs, and then for a VM, only every second or two. A job that finds a waiting VM saves most of
that and the start of the VM: set `idle_count` in `[[runners.autoscaler.policy]]` to 1 or more.

## Updates

gitlab-runner steers every job over a connection that leads through Runherd's server to the machine. When one of the
three restarts, the job breaks off. So let running jobs finish before an update:

```bash
sudo runherd pause --reason update
```

`runherd vm list` shows when they are done. After the update, `sudo runherd resume` goes on.

## When something does not work

`runherd vm list` shows the VMs of GitLab, and `sudo journalctl -u gitlab-runner` what gitlab-runner has to say. The
access token in the configuration is good for a year. To replace it, print the configuration again and copy the new one.
