# Cache

Runherd keeps caches on the disks of your own machines. A machine that does not have something copies it from one that
does, and the job can start reading before the copy finishes. For entries of at least 1 MiB, Runherd can
[reuse matching chunks and fetch the rest in parallel](peer-transfers.md). When only shared workstations have a copy,
an idle dedicated machine can [replicate the entry in the background](replication.md).

## What gets faster without any change

| In the workflow | |
|---|---|
| `actions/cache` | same action, same keys; the data stays in your network |
| `setup-node`, `setup-go`, `setup-python`, `setup-java` … with their cache | the same |
| `docker/build-push-action` with `cache-to: type=gha` | layers are kept here instead of at GitHub |
| `cache:` in GitLab | after the setup in [gitlab.md](gitlab.md) |

At GitHub, the end of the job's log says what was restored, from where, and how long it took. A cache that cannot be
reached never fails a job; it only costs the time to do the work again. `docker build` would fail when it cannot save
its cache, so it goes on as if it had, and the end of the job's log says that it has not.

## Directories with many small files

Unpacking `node_modules` often takes longer than fetching it. On Linux, this action does not unpack: it plugs the saved
directory into the VM as a disk.

```yaml
- uses: actions/checkout@v7
- uses: Aero123421/runherd/actions/cache@v0
  id: modules
  with:
    path: node_modules
    key: modules-${{ hashFiles('package-lock.json') }}
- if: steps.modules.outputs.cache-hit != 'true'
  run: npm ci
```

Jobs can change the directory as usual. It is saved again when the key is new. A Linux VM can attach up to
12 distinct cache volumes. Beyond that the action falls back to the regular cache. On Macs, on Windows and on GitHub's own
runners the action does the same as `actions/cache`, so the workflow runs everywhere. Its
[README](../actions/cache/README.md) has the details.

## Who can read what

The rules are GitHub's. A job reads what its own branch, the base of its pull request and the default branch have
written. A pull request writes only for itself, so it cannot slip something into the cache of `main`.

Every repository has its own cache. Repositories that trust each other can share:

```yaml
# server.yaml
cache:
  scope: group                      # or organization, for all repositories of the same owner
  groups:
    frontend: [acme/website, acme/shop]
```

Jobs can then also read what the *default branch* of the other repositories has written. Nothing makes a job write into
another repository's cache. The [threat model](threat-model.md) explains how this is enforced.

## Disks

```yaml
# agent.yaml
cache:
  tiers:
    - path: /var/lib/runherd/agent/cache     # an SSD
      max: 400GiB
    - path: /mnt/hdd/runherd                 # a hard disk
```

Create the directory on a further disk yourself. Runherd does not: when it is missing, the disk is not mounted, and the
data would land on the wrong one. The machine then works without that disk.

New data goes to the SSD. What nobody used for three days (`demote_after`) moves to the hard disk, and back when
somebody needs it. Only what is smaller than 1 MiB stays. When a disk is full, what was not used for the longest time
goes first. Runherd finds out by itself which kind of disk it is; set `kind` if it is wrong, for example behind a RAID
controller.

The cache may share its disk with the VMs and everything else. It leaves a tenth of the disk free, at most 40 GiB, and
gives way as soon as something else needs the space, so a full cache keeps no job from running.

Memory needs no setting. The system keeps what was read lately in free memory, so a server with a lot of it answers from
there.

When a machine saves an Actions or volume cache for a GitHub scale set, or confirms on lookup that it already holds a
matching entry locally, Runherd keeps a bounded, in-memory hint (no keys or contents, up to 4 machines per scale set and
1024 scale sets, expiring after 2 hours without another save or confirmed local lookup). Cold placement for that scale
set prefers these machines when loads are comparable. Remote lookups leave the hints unchanged. The preference
applies only to new GitHub VMs and respects explicit placement preferences, load and available capacity.

All limits are in [configuration.md](configuration.md#cache).

## Look and clean up

```bash
sudo runherd cache show
```

```bash
sudo runherd cache list acme/website    # --limit N (1 to 1000, default 100)
```

```bash
sudo runherd cache clear acme/website --prefix modules-
```

Jobs stop finding it at once. The space on the disks is free again after one to three hours.

To keep lookups quick, hits and misses appear up to a minute late, and the time of the last use can be an hour too old.

## Misses that surprise

- The machine that has the data is switched off. The server notices after about a minute. From then on, a restore key
  finds the newest entry on the machines that are on.
- Port 7444 between the machines is closed. The log of the machine that ran the job says so:
  `sudo journalctl -u runherd-agent`.
- The key differs in letter case: Runherd compares cache keys byte-for-byte, unlike GitHub's hosted cache.
- The key contains something that changes with every run.
- What other repositories share is only found once GitHub has told the server that the job is running. If that takes too
  long, the server's log says so.
- The job was started by an event that may not write, such as `workflow_run`. See `write_events` in
  [configuration.md](configuration.md#cache).
- Nobody used the entry for two weeks (`retention`).
- An action that brings a container of its own (`uses: docker://…`, or one with a Dockerfile) talks to GitHub's cache
  instead.
