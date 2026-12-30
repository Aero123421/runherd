# GitLab

GitLab's own program `gitlab-runner` takes the jobs. A plugin lets it run them on the machines of Runherd, each in a
fresh VM, from the same pool as the jobs of GitHub.

## Set up

1. Create a runner in GitLab under *Settings → CI/CD → Runners* of a project or group, or in the admin area for
   everybody. Give it a tag, such as `runherd-linux`, and keep its token, which starts with `glrt-`.

2. [Install gitlab-runner](https://docs.gitlab.com/runner/install/) on a Linux computer that is always on. Runherd's
   server is a good place: gitlab-runner only passes the jobs on.

3. On the same computer, the program `fleeting-plugin-runherd` has to be in the path. Runherd's `.deb` and `.rpm`
   packages contain it. Without them:

   ```bash
   sudo curl -fsSL -o /usr/local/bin/fleeting-plugin-runherd \
     https://github.com/runherd/runherd/releases/latest/download/fleeting-plugin-runherd-linux-x64
   ```

   ```bash
   sudo chmod +x /usr/local/bin/fleeting-plugin-runherd
   ```

4. On Runherd's server, print a configuration:

   ```bash
   sudo runherd gitlab config --group linux --size runherd-linux
   ```

   Put it into `/etc/gitlab-runner/config.toml`, fill in the address of your GitLab and the token of step 1, and restart:

   ```bash
   sudo systemctl restart gitlab-runner
   ```

   The file contains secrets and must stay readable for root only.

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

## More sizes

One gitlab-runner serves any number of sizes. For each, create another runner in GitLab, and add the `[[runners]]`
section of

```bash
sudo runherd gitlab config --group mac --size runherd-macos
```

to the same file. Every section needs a `--group` name of its own.

## How many VMs

- `max_instances` in `config.toml` is the most that one section uses. `concurrent`, at the top of the file, counts for all
  sections together.
- `gitlab.max_vms` in `server.yaml` is the most that all of GitLab gets, so that something is left for GitHub.
- `[[runners.autoscaler.policy]]` says how many VMs wait for jobs, and when. `warm` in `server.yaml` is only for GitHub.

If the machines are full, gitlab-runner waits. After `instance_acquire_timeout` (15 minutes unless you change it) it
fails the job, which GitLab can [repeat](https://docs.gitlab.com/ci/yaml/#retry).

## Updates

gitlab-runner steers every job over a connection that leads through Runherd's server to the machine. When either restarts,
the job breaks off. So let running jobs finish before an update:

```bash
sudo runherd pause --reason update
```

`runherd vm list` shows when they are done. After the update, `sudo runherd resume` goes on.

## When something does not work

`runherd vm list` shows the VMs of GitLab, and `sudo journalctl -u gitlab-runner` what gitlab-runner has to say. The
access token in the configuration is good for a year. To replace it, print the configuration again and copy the new one.
