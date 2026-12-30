# Architecture

Runherd runs CI jobs for GitHub Actions and GitLab on your own machines, each job in a VM of its own. This document
describes the parts, what they may rely on, and why they are built this way. Read it before changing anything that
crosses a package boundary. [threat-model.md](threat-model.md) covers what is protected from whom.

## The parts

```
 GitHub ──long poll──┐                      ┌── agent (Linux: QEMU)   ── VM ── VM
 GitLab ──plugin───► server ◄──mTLS, dial-in┼── agent (macOS: Tart)   ── VM ── VM
 people ──CLI/UI───► (one leads)            └── agent (Windows: Hyper-V)── VM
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
   GitHub's counters say how many VMs are needed. After a crash or a lost message the next exchange repairs things;
   there is no recovery code.
2. **Persist before acting on it.** A runner's name is stored before GitHub learns it, a message from GitHub before it is
   acknowledged, a VM's record before the VM starts.
3. **One VM, one job.** VMs are never reused. A job that started is never started again by Runherd.
4. **The cache never fails a job.** An error or timeout anywhere on the cache path is a miss.
5. **Credentials stay on the server.** Agents and guests only get what one job needs.

## A GitHub job, step by step

1. The controller (`internal/github`) keeps one *runner scale set* per target and label. A target is an organization, or
   a single repository for personal accounts. A label is a size from `server.yaml`, such as `runherd-linux`.
2. A worker long-polls each scale set. `Scale` stores the message, takes the offered jobs and starts VMs through
   `fleet.Launch`. `reconcile` compares GitHub's number of assigned jobs with the VMs there are, and runs again on every
   change and every ten seconds.
3. The fleet (`internal/fleet`) places VMs with `internal/scheduler`, taking a warm one if there is one. Everyone waiting
   gets a turn before anyone gets a second.
4. The agent learns about the VM in the answer to its open `POST /agent/v1/sync`, starts it, and reports it ready when the
   guest says hello.
5. Only now the worker registers a runner (JIT configuration) and hands it to the VM as an assignment. GitHub gives a job
   to *any* idle runner of the scale set, so which job runs where is only known once it starts.
6. GitHub's runner calls the job-started hook before any code from the repository. The hook reports repository, event and
   fork; the agent refuses forks unless `allow_forks` is set and prints the banner into the job's log.
7. The runner exits, the guest reports it, the agent reports it, the server drops the VM from the desired state, the agent
   destroys it. GitHub's *job completed* message settles the books.

Instance states: `pending → booting → ready → assigned → running → ending → gone`. A VM that fails before a job started is
replaced, and its machine rests for a while (1, 2, 4 … 15 minutes) so that the replacement goes elsewhere.

## Packages

| Package | Job |
|---|---|
| `internal/api` | Every message that crosses a process boundary. No behaviour. |
| `internal/config` | `server.yaml` and `agent.yaml`: types, defaults, checks. |
| `internal/store` | SQLite/PostgreSQL. The only package with SQL. |
| `internal/secrets`, `internal/pki` | Sealing with the master key; the private CA, join and access strings, image signatures. |
| `internal/scheduler` | Pure functions: which machine takes a VM, how many fit, why not. |
| `internal/fleet` | Life of every VM, agent sync, tunnels into guests. |
| `internal/github` | App credentials, discovery, scale sets, one worker per target and label. `githubtest` is a fake GitHub. |
| `internal/server` | HTTP listener and the parts built on the fleet: `admin.go`, `cache.go`, `images.go`, `gitlab.go`. |
| `internal/cacheindex` | Who may read and write which cache entry; retention; S3 signatures; runtime tokens. |
| `internal/auth` | Users, roles, OIDC, sessions, API tokens. |
| `internal/agent` | Sync loop, VM life cycle on a machine, the interface for guests. |
| `internal/vm` | The backend contract. `qemu`, `tart`, `hyperv` and the fake `vmtest` implement it. |
| `internal/netiso` | Linux: addresses, routes, firewall and DNS for guests. |
| `internal/blob` | Content-addressed files on SSD and HDD tiers. |
| `internal/cache` | Cache protocols for guests, on top of `blob`; copies from other agents. |
| `internal/image` | Builds Linux images and distributes them. |
| `internal/guest` | The guest helper: assignment, hooks, cache forwarder, node launcher, volumes. |
| `internal/presence`, `internal/hostinfo` | Is the owner using this machine; what is this machine. |
| `internal/service` | Installs server and agent as services on each OS. |
| `internal/cli`, `internal/client` | The `runherd` command and its client for the admin API. |
| `internal/ui` | The web interface, a thin layer over the admin API. |

## Agent and server

All endpoints are on the server's `listen` address, TLS 1.3, certificate from the server's private CA. Agents authenticate
with a client certificate that lives for 48 hours and renews itself. Bodies are JSON (`internal/httpjson`); errors are
`api.Error`.

| Endpoint | Purpose |
|---|---|
| `POST /agent/v1/enroll` | join token → certificate |
| `POST /agent/v1/renew` | next certificate |
| `POST /agent/v1/sync` | complete state in both directions, held for up to 25 s |
| `GET /agent/v1/tunnels/{id}` | upgrade to raw bytes; joins a guest's port to a server-side caller (`fleet.Dial`) |
| `POST /agent/v1/cache/lookup`, `reserve`, `commit`, `abort` | cache index |
| `POST /agent/v1/cache/object` | the same for a presigned S3 request |
| `POST /agent/v1/cache/inventory` | which blobs a machine has; the answer lists blobs to delete |
| `POST /agent/v1/images/built` | result of an image build |

Sync has two properties worth knowing. The *revision* is a hash of the desired state, so it means the same before and
after a server restart. And an agent that cannot reach the server keeps its VMs running.

## Agent and guest

The agent listens on port 7470 of an address that only its guests can reach. `/guest/v1/…` needs the VM's token, as
`Authorization: Bearer` or, when that header is taken, `X-Runherd-Token`.

| Endpoint | Purpose |
|---|---|
| `POST /guest/v1/hello` | the VM is up |
| `GET /guest/v1/assignment` | held until there is one; 204 means ask again |
| `POST /guest/v1/authorized` | GitLab's SSH key is accepted |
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
first SSD tier. What nobody used for a while moves to an HDD tier, where large files are read sequentially by few readers
at a time; a hit moves it back. The server knows which entry (`repository, scope, key, version`) has which digest and
which machines hold it.

A lookup goes guest → agent → server. The server checks the job's own proof and answers with a digest. If the agent does
not have the bytes, it copies them from another agent (`GET /peer/v1/blobs/{digest}` on port 7444, mTLS) and streams them
to the guest while they arrive. The peer port is optional: an unreachable peer is a miss.

**Who may read and write.** For GitHub, two things must agree: GitHub's signed runtime token of the job
(`ACTIONS_RUNTIME_TOKEN`, checked against GitHub's keys), which lists the scopes the job may use, and the repository the
job-started hook reported. Writing to a branch's scope also needs an event from `cache.write_events` and GitHub's own
*job started* message. With `cache.scope: group` or `organization`, jobs can also read what the default branch of other
repositories wrote. Nothing makes a job write into another repository's cache.

**Protocols.**
- GitHub's cache service v2 (Twirp plus Azure block blobs) and v1 for GitHub Enterprise Server. Nothing changes in the
  workflow: the guest helper replaces `externals/node*/bin/node` with a launcher that points `ACTIONS_RESULTS_URL` and
  `ACTIONS_CACHE_URL` at a forwarder in the VM. The forwarder sends cache calls to the agent and everything else, such as
  artifacts, straight to GitHub.
- Volumes, through the `runherd/cache` action: the saved directory is an EROFS image that the agent plugs into the VM as
  a read-only disk and the guest mounts with an overlay. Nothing is unpacked, so the size of the directory hardly
  matters. Where this is not possible the action falls back to the normal cache.
- S3 with presigned addresses for `gitlab-runner`. The signature is checked by the server, which is the only one to know
  the key.

## Images

Linux images are built by one agent from a cloud image: boot it once with a provisioning script, install GitHub's runner
and the usual tools, shut down. The result is a blob. The server signs its manifest, and the other agents copy the blob
from each other and check digest and signature. macOS machines derive their image from a Tart registry image. Windows
images are made once with the script in `images/windows`, because Windows cannot be redistributed.

GitHub refuses runners that are more than about a month behind a release, so images are rebuilt every week. The previous
build stays for a rollback.

## Things that were left out on purpose

Prediction of load, per-job size learning, chunked peer-to-peer transfer, automatic discovery of servers in the LAN,
running VMs in a public cloud. Each would add moving parts for a small gain. Numbers and test reports stay where people
look: in the job's log.
