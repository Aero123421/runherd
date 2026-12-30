# Runherd build plan (for review before writing code)

User's latest instruction: build it; do not spend effort verifying what cannot be verified here
(Mac, Windows, real KVM speed, real GitHub/GitLab). Normal unit/integration tests that run here stay.

## Shape
One Go module, three binaries:
- `runherd`: `server`, `agent`, admin CLI, `doctor`, `backup`, `service install`
- `runherd-guest`: static helper inside every VM (also acts as the node launcher and job hooks, multi-call)
- `fleeting-plugin-runherd`: GitLab
Plus a JS action `action/` (runherd cache) and image build scripts.

## Control plane
- Server = single active leader. State in SQL: SQLite default, PostgreSQL for HA (lease row + epoch
  fencing in every write tx; standby answers 503 except health). Agents know several server URLs.
- Agents dial out only, mTLS (internal CA, single-use join token carrying CA fingerprint, 24 h certs auto-renewed).
- One level-triggered long-poll endpoint: agent posts full observed state (facts, VMs, capacity), gets the full
  desired state (VMs that should exist + settings). No message ordering problems, safe over restarts.
- Instance state machine lives in the server; every transition stored.

## GitHub
- App → installations discovered automatically. Org installation = org-level scale sets; user installation =
  one scale set per repo × label. Labels come from `sizes`.
- JobAvailable is stored, AcquireJobs called only when a machine can take it. Reconcile against
  statistics.TotalAssignedJobs. JIT config generated only when a VM is ready to receive it.
- fork PR: refused in job-started hook (event payload), before any repo code. Watchdogs: boot timeout → retry on
  another machine; registered-but-idle timeout; runner lost; never re-run a started job.
- App key only on server; or exec signer (`sign_command`) for KMS/HSM. GHES: custom CA/proxy, cache v1 protocol.

## Machines
- Backend interface: Create/Start(spec)/Stop/Destroy/List/AttachDisk/DetachDisk/Capabilities.
- qemu (Linux): KVM, qcow2 overlay on SSD, spare pcie-root-ports, QMP socket, each VM in a transient systemd unit
  (survives agent restart, cgroup weight/limits, unprivileged uid); fallback direct child process.
- Network on Linux: one routed tap per VM (/30, no bridge), nftables table: anti-spoof, VM→host only DNS+cache port,
  VM→RFC1918/link-local/CGNAT/other VMs dropped, IPv6 dropped, masquerade out. DNS forwarder in agent.
- tart (macOS, external user-installed CLI, max 2 macOS VMs, softnet required unless isolation disabled explicitly).
- hyperv (Windows, PowerShell with JSON in/out, differencing VHDX, own NAT switch + port ACLs for LAN block).
- Bootstrap: per-VM read-only config disk (ISO; tart: shared dir) with agent URL + per-VM token only.
  Guest long-polls the agent for its assignment, so warm VMs are unregistered.
- Modes: dedicated / shared (owner activity, battery, memory pressure → stop taking jobs, throttle running ones) / schedule.
- Image: built on a Linux agent from checksum-verified Ubuntu cloud image + runner tarball; manifest signed by server;
  distributed as blobs over the same peer path; weekly rebuild, smoke check, previous kept for rollback.

## Cache (own implementation)
- Agent holds content-addressed blobs in tiers: SSD (landing + serving) and HDD (large sequential blobs only,
  limited concurrent streams, promoted to SSD on hit with hash verification). HDD auto-detected or declared.
  HDD-only machines work (no promotion). Watermark LRU demotion/eviction. Startup recovery scan.
- Server holds the index: (repo, ref scope, key, version) → digest, locations, sizes, last used; retention, quotas.
  Miss locally → whole blob from a peer agent over mTLS (streamed to the guest while being stored).
- Identity of a cache request = per-VM token (which VM) + GitHub's JobStarted (which repo/event) +
  GitHub-signed ACTIONS_RUNTIME_TOKEN (JWKS verified; `ac` claim gives readable/writable ref scopes).
  Same scope model as GitHub, plus: writes to a branch scope only from allowlisted events.
  Group/org sharing = more read sources (other repos' default-branch scope), never more write targets.
- Front ends: (a) actions/cache v2 twirp + Azure block-blob subset (and v1 for GHES); (b) S3 presigned subset for
  gitlab-runner's distributed cache; (c) Runherd volume API.
- Redirect: node launcher in runner externals rewrites ACTIONS_RESULTS_URL to a forwarder in the guest;
  the forwarder sends CacheService to the agent and everything else (artifacts) straight to GitHub.
- Volume cache (action `runherd/cache`): restore = hot-plug read-only EROFS blob + overlayfs at the path; save =
  mkfs.erofs onto a hot-plugged blank disk; host never parses it. Without hot-plug/EROFS (mac, windows,
  GitHub-hosted) the same action falls back to tar.zst through @actions/cache.

## GitLab
- fleeting plugin → server API (scoped token); instances = same VMs with purpose=gitlab; ConnectInfo points to a
  local forwarder in the plugin that tunnels to agent → VM ssh with a short-lived server-signed ticket.
- `runherd gitlab config` prints a ready config.toml incl. S3 cache section.

## Enterprise
- OIDC SSO for UI, one-time login link from CLI (no passwords at all), API tokens (hashed, scoped, expiring),
  roles viewer/operator/admin optionally limited to targets, audit log hash-chained + export, secrets sealed with a master
  key (file or command), backup/restore, Prometheus metrics, health/ready, emergency stop, custom CA/proxy, pools
  (targets pinned to machine labels), per-target concurrency caps.
- UI: separate listener, localhost by default, server-rendered, strict CSP, Host allowlist, CrossOriginProtection.
  Pages: overview, machines, jobs, cache, audit. Actions: drain/resume, kill, pause all, purge cache.
- Packaging: goreleaser, deb/rpm, systemd/launchd/Windows service, container image for server, SBOM + signing, CI.

## Not included (told user)
prediction, size learning, MCP, mDNS, chunked P2P, test splitting, Cloudflare UI, passkeys, cloud burst.

## How it gets built
1. I write docs/architecture.md, docs/threat-model.md and contract packages (api types, interfaces, config schema,
   store schema) + pinned go.mod, commit.
2. Workflow A: ~8 implementers, disjoint directories, each only depends on contract packages; unit tests + race.
3. I wire the server/agent/guest together; Workflow B: integration tests with a fake scale-set service, fake VM backend
   (guest helper as a local process), real @actions/cache client, real PostgreSQL, nft rules in netns, Playwright UI.
4. Workflow C: adversarial review by dimension (security, concurrency/crash, GitHub protocol, cache correctness, simplicity,
   docs vs. code) → batch verify → fix.
5. Docs, packaging, honest status table (built but not run on: Mac, Windows, real KVM, real GitHub/GitLab).

## Points I am least sure about
- acking a message without acquiring its JobAvailable and acquiring later (runner-up does it)
- transient systemd units vs. own supervisor process
- volume cache hot-plug as v1 scope vs. later
- S3 subset for GitLab vs. documenting MinIO/Garage
- overall size: this is ~30k lines; is anything here still over-building for "enterprise-level, but not over-done"?
