# Architecture

Runherd runs CI jobs for GitHub Actions and GitLab on your own machines, each job in a VM of its own. This document
describes the parts, what they may rely on, and why they are built this way. Read it before changing anything that
crosses a package boundary. [threat-model.md](threat-model.md) covers what is protected from whom.

## The parts

```
 GitHub ──long poll──┐                      ┌── agent (Linux: QEMU)     ── VM ── VM
 GitLab ──plugin───► server ◄──mTLS, dial-in┼── agent (macOS: Tart)     ── VM ── VM
 people ──CLI/UI───► (one leads)            └── agent (Windows: Hyper-V)── VM ── VM
                                                  └──── blobs, agent to agent ────┘
```

- **Server** (`runherd server`): knows the jobs, places VMs, keeps the cache index, holds all credentials. State is in
  SQLite, or in PostgreSQL when several servers stand by for each other. Exactly one leads; the others wait for a lock.
- **Agent** (`runherd agent`): one per machine. Runs VMs, stores cached bytes, serves its guests. It dials the server
  and never the other way round, so machines behind NAT or a firewall work.
- **Guest helper** (`runherd-guest`): one per VM, delivered by the agent on a read-only disk. Reports that the VM is up,
  receives one assignment, runs it.
- **GitLab plugin** (`fleeting-plugin-runherd`): runs next to `gitlab-runner` and asks the server for VMs.

## Rules everything follows

1. **States, not events.** Agents report everything they have, the server answers with everything they should have.
   GitHub's counters say how many VMs are needed. After a crash or lost message, the next exchange reconciles state.
   [Restoring an older database](ha.md#recover-with-live-agents) needs a separate check for missing assignments.
2. **Persist before acting on it.** A runner's name is stored before GitHub learns it, a message from GitHub before it
   is acknowledged, a VM's record before the VM starts.
3. **One VM, one job.** VMs are never reused. A job that started is never started again by Runherd.
4. **The cache never fails a job.** An error or timeout anywhere on the cache path is a miss.
5. **Credentials stay on the server.** Agents and guests only get what one job needs.
6. **Clocks may be wrong**, and jump when somebody sets them. The limits of a job therefore count from the last start of
   the server or agent at the earliest (`fleet.Since`), and a certificate that begins in the future is valid.

## A GitHub job, step by step

1. The controller (`internal/github`) keeps one *runner scale set* per target and label. A target is an organization, or
   a single repository for personal accounts. A label is a size from `server.yaml`, such as `runherd-linux`.
2. A worker long-polls each scale set and stores every message before it acknowledges it. `reconcile` takes the offered
   jobs, compares GitHub's number of assigned jobs with the VMs there are, and starts or ends VMs. It runs again on
   every change and every ten seconds.
3. The fleet (`internal/fleet`) places VMs with `internal/scheduler`, taking a matching warm VM when available.
   By default, everyone waiting gets a turn before anyone gets a second. Optional `min_jobs` and `gitlab.min_vms`
   give priority to pools below their minimum. Only VMs with a machine count toward the minimum and maximum.
   Among equally loaded machines the scheduler can prefer one with a recent cache hit for the same scale set.
4. The agent learns about the VM in the answer to its open `POST /agent/v1/sync`, starts it, and reports it ready when
   the guest says hello.
5. Only now the worker registers a runner (JIT configuration) and hands it to the VM as an assignment. GitHub gives a
   job to *any* idle runner of the scale set, so which job runs where is only known once it starts.
6. GitHub's runner calls the job-started hook before any code from the repository. The hook reports repository, event
   and fork; the agent refuses forks unless `allow_forks` is set and prints the banner into the job's log. When a job is
   refused, the hook tells the runner to stop: the error alone would not keep steps with the condition `always()` from
   running.
7. The runner exits, the guest reports it, the agent reports it, the server drops the VM from the desired state, the
   agent destroys it. GitHub's *job completed* message settles the books.

The agent destroys a VM that is over by itself if the server says nothing for two seconds. That goes for a job that has
used up its time as well, and for the VM that has written the most when the machine's disk is almost full.

Instance states: `pending → booting → ready → assigned → running → ending → gone`. What can go wrong on the way:

- A VM or its runner ends before a job has started. It is replaced, and its machine rests for 1, 2, 4, 8 and then 15
  minutes, so that the replacement goes elsewhere. This begins anew once a job has started there. VMs that fail
  together count once.
- A runner has no job for ten minutes although some wait. The server takes it away at GitHub, which refuses if it has
  one after all, and replaces the VM. Its machine rests only if the runner never said that it listens for jobs. Then
  `runherd status` shows that VMs there do not get through to GitHub, until one does.
- A machine does not answer for 90 seconds. Its VMs without a job are given up, and the server takes their runners away
  at GitHub. Until that has worked the machine keeps them when it comes back. If a job has started in one, it stays.

## Packages

| Package | Job |
|---|---|
| `internal/api` | Every message that crosses a process boundary. No behaviour. |
| `internal/config` | `server.yaml` and `agent.yaml`: types, defaults, checks. |
| `internal/store` | SQLite/PostgreSQL. The only package with SQL. |
| `internal/secrets`, `internal/pki` | Sealing with the master key; the private CA, join and access strings, image signatures. |
| `internal/scheduler` | Pure functions: which machine takes a VM, and why the others do not. |
| `internal/fleet` | Life of every VM, agent sync, tunnels into guests. |
| `internal/github` | App credentials, discovery, scale sets, one worker per target and label. `githubtest` is a fake GitHub. |
| `internal/gitlab` | The fleeting plugin for gitlab-runner (`cmd/fleeting-plugin-runherd`), and the section it needs in `config.toml`. |
| `internal/server` | HTTP listener and the parts built on the fleet: `admin.go`, `apps.go`, `cache.go`, `images.go`, `gitlab.go`. Access checks are in `access.go`. |
| `internal/cacheindex` | Who may read and write which cache entry; retention; S3 signatures; runtime tokens. |
| `internal/auth` | Users, roles, OIDC, sessions, API tokens. |
| `internal/agent` | Sync loop, VM life cycle on a machine, the interface for guests. |
| `internal/vm` | The backend contract. `qemu`, `tart`, `hyperv` and the fake `vmtest` implement it. |
| `internal/netiso` | Linux: addresses, routes, firewall and DNS for guests. |
| `internal/blob` | Content-addressed files on SSD and HDD tiers. |
| `internal/cache` | Cache protocols for guests, on top of `blob`; copies from other agents. |
| `internal/image` | Builds Linux images; distributes and imports images. |
| `internal/disk`, `internal/iso` | Disk image formats (QCOW2, VHDX, raw); the small CDs that VMs are born with. |
| `internal/guest` | The guest helper: assignment, hooks, cache forwarder, node launcher, volumes. |
| `internal/presence`, `internal/hostinfo` | Is the owner using this machine; what is this machine. |
| `internal/service` | Installs server and agent as services on each OS. |
| `internal/host` | Puts the agent of a machine together: backend, cache, images, what the machine and its owner are doing. |
| `internal/guestbin` | The guest helpers that an agent carries with it; `scripts/build.sh` puts them there. |
| `internal/private`, `internal/logging`, `internal/httpjson` | Files for nobody else, log files that rotate, JSON over HTTP. |
| `internal/cli`, `internal/client` | The `runherd` command and its client for the admin API. |
| `internal/ui` | The web interface, a thin layer over the admin API. |

## Agent and server

All endpoints are on the server's `listen` address, TLS 1.3, certificate from the server's private CA. Agents
authenticate with a client certificate that lives for 48 hours and renews itself. Bodies are JSON (`internal/httpjson`);
errors are `api.Error`.

| Endpoint | Purpose |
|---|---|
| `POST /agent/v1/enroll` | join token → certificate |
| `POST /agent/v1/renew` | next certificate |
| `GET /agent/v1/whoami` | the machine's name and room, and all sizes; also checks the connection |
| `POST /agent/v1/sync` | complete state in both directions, held for up to 25 s |
| `GET /agent/v1/tunnels/{id}` | upgrade to raw bytes; joins a guest's port to a server-side caller (`fleet.Dial`) |
| `POST /agent/v1/cache/lookup`, `reserve`, `commit`, `abort` | cache index |
| `POST /agent/v1/cache/object` | the same for a presigned S3 request |
| `POST /agent/v1/cache/peer` | check the enrollment and certificate serial of a machine requesting a blob |
| `POST /agent/v1/cache/inventory` | which blobs a machine has; the answer lists blobs to delete |
| `POST /agent/v1/images/built` | result of an image build |

Sync has two properties worth knowing. The *revision* is a hash of the desired state, so it means the same before and
after a server restart. And an agent keeps its VMs running whatever goes wrong with the server. It ends them only when
the server has said three times in a row that it does not know this machine, because somebody has removed it.

## Agent and guest

The agent listens on port 7470 of an address that only its guests can reach. `/guest/v1/…` needs the VM's token, as
`Authorization: Bearer` or, when that header is taken, `X-Runherd-Token`.

| Endpoint | Purpose |
|---|---|
| `POST /guest/v1/hello` | the VM is up |
| `GET /guest/v1/assignment` | held until there is one; 204 means ask again |
| `POST /guest/v1/listening` | GitHub's runner waits for jobs, or GitLab's SSH key is accepted |
| `POST /guest/v1/job-started`, `job-completed` | hooks; the first report counts |
| `POST /guest/v1/exited` | the runner ended |
| `POST /guest/v1/attach` | plug in a cached volume |
| `/guest/v1/cache/…` | cache protocols, see below |
| everything else | signed addresses: `/blobs/…` and S3 |

The VM is born with a read-only disk (or shared folder) labelled `RUNHERD` that holds `bootstrap.json` and the guest
helper. Images only contain a tiny service that finds the disk and starts the helper, so helper and agent always match
and images need no rebuild when Runherd is updated.

## Cache

Bytes live on the agents, content-addressed (`sha256:…`), each machine with one or more *tiers*. New data lands on the
first SSD tier. What nobody used for a while moves to an HDD tier, where large files are read sequentially by few
readers at a time; a hit moves it back. The server knows which entry (`repository, scope, key, version`) has which
digest and which machines hold it.

A lookup goes guest → agent → server. The server checks the job's own proof and answers with a digest. If the agent does
not have the bytes, it requests them from other agents over mTLS on port 7444. For blobs of at least 1 MiB,
a [chunk recipe](peer-transfers.md) lets the agent reuse verified data from local files and fetch missing chunks
from several machines. Older peers can serve HTTP ranges. The guest can read the verified prefix while the rest
arrives. The agent holds back the final 64 KiB until it verifies the complete digest. Idle dedicated machines can
[replicate caches](replication.md) that would otherwise disappear when a shared workstation goes offline.

Before each peer read, the serving agent checks the requesting certificate's
machine ID and serial with the leader. This applies to images as well as job caches. If the leader cannot confirm
membership, the peer sends no bytes. Removing a machine blocks subsequent reads and leaves transfers already
authorized in progress. An unreachable peer can lead to a cache miss.

**Who may read and write.** For GitHub, two things must agree: GitHub's signed runtime token of the job
(`ACTIONS_RUNTIME_TOKEN`, checked against GitHub's keys), which lists the scopes the job may use, and the repository the
job-started hook reported. A job writes only for the branch or tag that it runs on, and only after an event from
`cache.write_events` and GitHub's own *job started* message. With `cache.scope: group` or `organization`, jobs can also
read what the default branch of other repositories wrote. Nothing makes a job write into another repository's cache.
Entries belong to the repository's ID on its GitHub server, not to its name, so a new repository with an old name starts
empty. Shared entries never cross GitHub servers, and forks never read them. An entry that no online machine can deliver
does not count: a lookup goes on to the next best one, and the key may be saved again. Unused bytes, and entries whose
bytes are lost, are removed one to two hours after that is noticed.

**Protocols.**
- GitHub's cache service v2 (Twirp plus Azure block blobs) and v1 for GitHub Enterprise Server. Nothing changes in the
  workflow: the guest helper replaces `externals/node*/bin/node` with a launcher that points `ACTIONS_RESULTS_URL` and
  `ACTIONS_CACHE_URL` at a forwarder in the VM. The forwarder sends cache calls to the agent and everything else, such
  as artifacts, straight to GitHub. BuildKit fails the build when it cannot save something, so the agent, and the
  forwarder when no agent answers, throw away what cannot be saved and tell BuildKit that all is well.
- Volumes, through the action in `actions/cache`: the saved directory is an EROFS image that the agent plugs into the VM
  as a read-only disk and the guest mounts with an overlay. Nothing is unpacked, so the size of the directory hardly
  matters. Where this is not possible the action falls back to the normal cache.
- S3 with presigned addresses for `gitlab-runner`. The signature is checked by the server, which is the only one to know
  the key.

## Images

Every machine runs Linux VMs. Macs also run macOS VMs and Windows machines Windows VMs.

| Image | Kept as | Where it comes from |
|---|---|---|
| Linux | QCOW2 blob | One agent builds it from a cloud image: boot it once with a provisioning script, install GitHub's runner and the usual tools, power off. |
| Windows | VHDX blob | A person makes it with the [script in `images/windows`](../images/windows/README.md), because Windows cannot be redistributed, and imports it on one machine. |
| macOS | Tart VM | Each Mac derives it from a Tart registry image with a provisioning script. |

Blobs are copied from machine to machine. The server signs a manifest with the digest, and every agent checks both
before it uses an image. Backends that cannot boot QCOW2 convert the file once (`internal/disk`).

GitHub gives no jobs to a runner when a newer version has been out for 63 days, or 30 with GitHub Enterprise Server, so
images are rebuilt every week. The build before the one in use stays on the machine that made it, for a rollback, until
a newer image needs the room; elsewhere the cache may drop it. An imported image is only used after an administrator has
activated it: whoever controls one machine must not be able to hand an image to all others. From then on Runherd builds
none in its place.

### What an image provides

Runherd builds Linux and macOS images itself. An image made by hand has to offer the same:

- Something that finds the medium labelled `RUNHERD` and runs `runherd-guest run --bootstrap <medium>/bootstrap.json`
  from it. Nothing else about Runherd is in the image.
  - Linux: a service that runs as root at boot, with `--user runner`. The medium is a CD or a disk with the file system
    of one, so look for the label.
  - Windows: a task that runs with the highest privileges when the user `runner` is logged on automatically, so that
    jobs can open windows. The medium is a CD.
  - macOS: a launch agent of the user that is logged in automatically, so that simulators and interface tests work. The
    medium is the shared folder `/Volumes/My Shared Files/runherd`. macOS keeps such programs away from private
    addresses, the agent's included, until the image allows them (`com.apple.network.local-network`, see
    `images/macos/provision.sh`).
- No network configuration except DHCP. The guest helper sets addresses and DNS when the bootstrap file has them, and
  keeps systemd-networkd away with a file of its own. The image's file for DHCP must have a name that sorts after
  `00-runherd.network`.
- GitHub's runner, unpacked and writable for the user, with its version in a file `runherd-version` next to it. Linux
  and macOS: `/opt/runherd/runner`; Windows: `C:\runherd\runner`.
- The right to become root without a password (`sudo` on Linux and macOS) or a local administrator (Windows) for the
  user that runs jobs, as on GitHub's own machines.
- An SSH server that is installed but not started, without password logins, and `gitlab-runner` in the path for caches
  and artifacts. Only GitLab jobs use them.
- On Linux, `/etc/environment` holds what jobs find in their environment. The helper adds the proxy there, if there is
  one.
- For volumes on Linux: `mkfs.erofs`, and EROFS and overlayfs in the kernel.
- A Linux disk with an ext4 root file system on its last partition, whatever the partition's number. The helper grows it
  when a size asks for more.

## Inside a guest

The helper serves port 7471, on Linux on all addresses of the VM, so that job containers reach it as well, and elsewhere
only on 127.0.0.1. The node launcher takes the place of `node` in the runner's `externals`, with the real one next to it
as `node-original`.

| Path | Purpose |
|---|---|
| `POST /_runherd/upstream` | the node launcher says where GitHub's own services are |
| `PUT /_runherd/cache/nowhere` | where BuildKit uploads to while the agent does not answer |
| `POST /_runherd/volumes/restore`, `save` | used by the action in `actions/cache`. The error code `unsupported` tells it to use the normal cache. |
| `/twirp/github.actions.results.api.v1.CacheService/…` | to the agent: `/guest/v1/cache/actions/twirp/…` |
| `/_apis/artifactcache/…` | to the agent: `/guest/v1/cache/actions/_apis/artifactcache/…` |
| everything else | to GitHub, unchanged |

Volumes are saved with the same Twirp calls below `/guest/v1/cache/volume/twirp/…`. In JavaScript actions the variable
`RUNHERD_URL` holds the helper's address; its absence tells the action that it runs somewhere else.

## Admin API

The command line, the web interface and the GitLab plugin use the same API below `/api/v1/`. Callers send
`Authorization: Bearer <token>` to the `listen` address. On the server itself, whoever may open the socket `admin.sock`
in the data directory is an administrator without a token; a standby answers `GET /api/v1/leader` locally and returns
`not_leader` for other admin requests. See [leader discovery](ha.md) for the web and CLI behavior. The web interface calls the handlers directly with the identity of the signed-in person, so it can never
do more than the API allows. It can do less: it refuses `POST tokens`, `POST join`, `POST login-link` and everything
below `gitlab/`, so that nobody gets a secret or a shell out of a browser.

The web interface also has the pages for signing in: `GET /auth/login`, `/auth/start`, `/auth/callback` and
`/auth/link`, `POST /auth/link` and `/auth/logout`. Without a session, the API answers 401 there. Requests that a page
sends by itself have the header `X-Runherd-Background`; they do not keep a session alive.

It speaks English and Japanese: whichever the browser prefers, or what was chosen on the page, which the cookie
`runherd-lang` remembers. The API answers in English. `internal/ui/static/ja.js` has the Japanese for the pages and for
the answers that people see often; other answers stay in English. A test fails when a text lacks its translation.

| Endpoint | Role | Body → answer (`internal/api`) |
|---|---|---|
| `GET whoami` | any | `WhoAmI` |
| `GET overview` | viewer | `Overview` |
| `GET machines`, `machines/{id or name}` | viewer | `[]Machine`, `Machine` |
| `PATCH machines/{id or name}` | operator to drain, admin for labels | `UpdateMachineRequest` → `Machine` |
| `DELETE machines/{id or name}` | admin | |
| `POST join` | admin | `CreateJoinRequest` → `CreateJoinResponse` |
| `GET targets` | viewer | `[]Target` |
| `PATCH targets/{id or name}` | operator | `UpdateTargetRequest` → `Target` |
| `GET jobs?state=&repo=&limit=`, `jobs/{id}` | viewer | several states with commas; 100 jobs, or up to 1000 → `[]Job`, `JobDetail` |
| `POST jobs/{id}/stop` | operator | `ReasonRequest` |
| `GET vms` | viewer | `[]Instance` |
| `POST vms/{id}/stop` | operator | `ReasonRequest` |
| `POST pause`, `resume` | operator | `ReasonRequest` |
| `GET sizes` | viewer | `[]Size` |
| `GET images` | viewer | `[]Image` |
| `POST images/{name}/build` | admin | |
| `POST images/{id}/activate` | admin | `Image` |
| `GET cache` | viewer | `CacheSummary` |
| `GET cache/entries?repo=` | viewer | `[]CacheEntry` |
| `DELETE cache/entries?repo=&prefix=` | operator | `PurgeResponse`; `all=true` instead of `repo` for everything |
| `GET tokens`, `POST tokens`, `DELETE tokens/{id}` | admin | `CreateTokenRequest` → `CreateTokenResponse` |
| `GET audit?after=&limit=`, `GET audit/verify` | admin | `[]AuditEvent`, `AuditVerifyResponse` |
| `GET apps`, `POST apps`, `DELETE apps/{id}` | admin | `ConnectGitHubRequest` → `App` |
| `POST login-link` | admin | `LoginLinkResponse` |
| `GET gitlab/cache` | admin | `GitLabCacheResponse` |
| `POST gitlab/instances` | gitlab | `GitLabInstancesRequest` → `[]GitLabInstance`. With `count` 0, a plugin that has just started ends what its predecessor left. |
| `GET gitlab/instances?group=` | gitlab | `[]GitLabInstance` |
| `DELETE gitlab/instances/{id}` | gitlab | |
| `GET gitlab/instances/{id}/ssh` | gitlab | upgrade to raw bytes, as for tunnels |

Every change is written to the audit log before it happens. Jobs and their VMs are daily work, not changes: they are
kept for 30 days after their end. Images are served by `images.go`, apps by `apps.go`, `gitlab/instances` by
`gitlab.go`, `gitlab/cache` by `cache.go`, everything else by `admin.go`.

## Scheduling and usage

The scheduler uses configured [CPU reservations](cpu.md) and machine constraints. It does not learn sizes or change
reservations from observed usage. [Usage reports](usage.md) aggregate job and VM time and can apply operator-supplied
reference rates. Test reports and job logs remain with the CI provider. Servers are configured explicitly and VMs
run on enrolled machines.
