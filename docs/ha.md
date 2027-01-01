# PostgreSQL failover and recovery

[Configure the servers](enterprise.md#standby-servers) with the same database, master key and list of URLs.
Use session connections to the PostgreSQL primary. One dedicated connection holds an advisory lock for the
entire time a server leads. Other servers wait for that lock before accepting work.

## What happens during takeover

The leader uses a separate connection pool for normal queries. If the lock connection fails, those connections
can still be alive. Before accepting work, the new leader replaces a random token in the existing `kv` table.
Leave the `lead.token` entry under Runherd's control.

Each write transaction checks the token under a shared row lock (`FOR SHARE`). The new leader waits for earlier
transactions to finish before replacing it. Later writes from the former leader fail and Runherd stops that
server. Audit writers also take turns appending to the chain. Agent sync and peer membership checks verify
leadership before returning decisions, including decisions based on in-memory state.

These checks add database round trips. Keep PostgreSQL close to the servers and monitor write latency and lock
waits. Direct SQL writes, clients that skip leader election, responses already in transit and calls already
sent to external services are outside this protection. A client that receives `503 not_leader` can try another
server. If a request reports that a step already took effect or the connection broke during a change, check
the resulting state and audit log before repeating it.

Failover time depends on how quickly PostgreSQL detects broken connections and releases locks. Runherd requests
TCP keepalives on the leader and pooled connections. A frozen process can still acknowledge keepalives. Consider
setting `idle_in_transaction_session_timeout` for the Runherd database role to bound waits on idle transactions.

On a standby, local `runherd status` reports that role. With a remote access token the command tries
the configured servers and needs a response from the leader to report success. If some endpoints are
unreachable, check their connection errors even if another server has replied that it is standing by.

## Leader discovery and UI routing

Runherd intentionally keeps standbys thin: they do **not** proxy admin writes, forward `admin.sock` peer credentials,
or run an embedded consensus database in place of PostgreSQL.

When an upgraded server claims leadership on PostgreSQL, it atomically updates both `lead.token` (authoritative fence)
and `lead.info` (non-secret advisory metadata: hostname, matched API URL, UI URL, mode and start time) inside one
transaction while holding `lockLead`. On clean shutdown (when leadership has not been lost), it clears `lead.info`
before releasing the lock.

- **Local CLI discovery:** On a standby, `admin.sock` still requires verified local peer credentials and still returns
  `503 not_leader` for every admin endpoint except `GET /api/v1/leader`. Run `runherd leader` (or `runherd leader --json`)
  on either the leader or a standby. `runherd status` (human output), `runherd doctor`, and `runherd service status`
  also show the hint. On a local standby, `status` exits successfully after reporting the role.
  `status --json` exits with code 1 and leaves stdout empty because the standby has no overview.
  Use `runherd leader --json` to query the local role in scripts.
- **Stale and fallback hints:** `lead.info` stores an internal SHA-256 hash of `lead.token` (never exposed over the
  API or CLI). If an older server without `lead.info` support takes over by replacing only `lead.token`, standbys flag
  the hint as **stale** instead of blindly pointing operators at the old host. If no `lead.info` row exists yet (for
  example when an older server leads or a leader is still starting), `runherd leader` explains the fallback and points
  you to the configured `urls` or `runherd login`.
- **Recovery mode:** A foreground `--recovery` server records `mode: "recovery"` with an empty `ui_url` so standbys
  report recovery mode and never link browsers to it as if it were the normal web interface.
- **Web UI readiness (`GET /healthz`):** On `ui.listen`, the leader serves unauthenticated `GET`/`HEAD /healthz`
  returning `200 ok` (after checking `lead.token`) and `503 not_leader` if leadership was lost or the database check
  fails (`503 unavailable`). A standby also binds `ui.listen` (when not `"off"` and not in recovery mode) and serves
  `503 not_leader` on `/healthz`. `/healthz` accepts IP `Host` headers so load balancers and Kubernetes probes work
  without spoofing `ui.url`.
- **Direct standby page (no load balancer):** A standby's `ui.listen` serves a minimal `503` HTML page on `GET /`
  (never forwarding writes, `/api/v1/*`, or `/auth/*`). It renders a clickable HTTPS link to the leader **only** when
  the hint is fresh, not in recovery mode, and its origin matches `ui.urls` or an `https://` hostname in `urls`.
  With OIDC SSO, prefer a single shared `ui.url` behind a load balancer checking `/healthz`; per-host `ui.url`s require
  registering every server's `/auth/callback` at the identity provider and signing in again after failover.
- **Older peers:** Older standbys return `503 not_leader` for `GET /api/v1/leader`, and older leaders return `404`.
  `runherd leader` handles both cleanly and `runherd status` falls back to its existing standby message.

## Two-host co-located setup

Two always-on Linux runner machines (`rh1` and `rh2`) can each run both `runherd-server` and `runherd-agent` against
an external PostgreSQL primary. This avoids dedicated server-only hosts while preserving automatic server failover.
Runherd does not bundle an embedded Raft/SQLite HA store; if you run SQLite without PostgreSQL, use scheduled backups
and [recovery with live agents](#recover-with-live-agents) for cold DR.

1. **Prepare PostgreSQL and a shared master key.** Create a dedicated database/role reachable from both hosts over TLS
   and keep the same master key on both hosts (either via `master_key.command` or copying `master.key` from `rh1` to
   `rh2` with mode `0600` under `/var/lib/runherd/server/`).
2. **Write `server.yaml` on both hosts.** Always use **non-loopback** addresses in `urls` (if a co-located agent dials
   `127.0.0.1` or `localhost`, it will not advertise a peer cache URL on port `7444`; `runherd config check server`
   warns about this).

   ```yaml
   # server.yaml (same database, master_key and urls on rh1 and rh2)
   urls:
     - https://rh1.example.com:7443
     - https://rh2.example.com:7443
   database: postgres://runherd@db.example.com/runherd?sslmode=verify-full
   database_password_file: /etc/runherd/db-password
   ui:
     listen: 0.0.0.0:7480
     url: https://runherd.example.com   # shared LB URL (recommended for OIDC)
   auth:
     trusted_proxies: [10.0.0.10/32]   # replace with your LB IP/CIDR
   ```

   If you skip a load balancer and open each host directly over HTTPS instead, give each host its own `ui.url` (for
   example `https://rh1.example.com` on `rh1` and `https://rh2.example.com` on `rh2`), set `ui.cert`/`ui.key` on both,
   and list both origins under `ui.urls` so standby pages render a verified leader link.

   With a reverse proxy (for example Caddy, nginx or HAProxy), point the health check at `GET /healthz` on port `7480`
   over the server's private address:

   ```text
   backend runherd_ui
     option httpchk GET /healthz
     http-check expect status 200
     server rh1 10.0.0.11:7480 check inter 2s fall 2 rise 2
     server rh2 10.0.0.12:7480 check inter 2s fall 2 rise 2
   ```

3. **Set up `rh1` (first server + co-located agent).**

   ```bash
   sudo runherd config check server
   sudo runherd setup
   ```

   Wait until `sudo runherd leader` reports `This server leads.` and `sudo runherd status` shows `rh1` online. Create a
   join token for `rh2`'s agent and (optionally) a remote CLI token so your laptop fails over across `urls`:

   ```bash
   sudo runherd machine add
   sudo runherd token create ops --role admin --valid 90d
   ```

4. **Set up `rh2` (standby server + co-located agent).** Copy the same `server.yaml`, database password file and
   `master.key` (if file-based), then start the standby server:

   ```bash
   sudo runherd config check server
   sudo runherd setup --server-only --no-github
   sudo runherd leader
   ```

   `runherd leader` on `rh2` confirms it stands by and names `rh1` as the active leader. Now join `rh2`'s co-located
   agent using the token from step 3 (make sure `runherd-agent` uses non-loopback `urls` so port `7444` peer cache
   serving works):

   ```bash
   sudo runherd join -
   sudo runherd doctor
   ```

   `runherd-server` runs as user `runherd` (`system.slice`) on ports `7443`/`7480`, and `runherd-agent` runs in
   `runherd.slice` on ports `7444`/`7470` with its own data directory and logs.

5. **Verify failover.** Stop `runherd-server` on `rh1` (`sudo runherd service stop server`): running GitHub jobs on
   both hosts continue. Within seconds, `sudo runherd leader` on `rh2` reports `This server leads.`, and the load
   balancer stops routing to `rh1` (`503`) and routes to `rh2` (`200`). Start `runherd-server` back up on `rh1` and
   confirm `sudo runherd leader` on `rh1` now points to `rh2`.

## Upgrades

Back up the database and keep the matching master key and configuration separately. For SQLite, stop and
upgrade the single server. For PostgreSQL, upgrade the standbys, then stop and upgrade the old leader.
Keep older servers out of the election once an upgraded server leads.
Older versions neither check nor replace the leadership token. The first upgraded leader builds cache indexes
before serving requests. Allow extra startup time for large inventories. Standbys leave the indexes alone
and the database schema version stays the same.

Upgrade agents after the servers. An older server can mistake a startup probe for a complete, empty
inventory and discard assignments for running VMs. Upgraded agents ask the leader to check membership
before each peer download.
A server without that endpoint cannot authorize transfers. Older agents serving files still rely on certificate
expiry. Finish the rollout before relying on immediate removal for new transfers or on `network.allow_proxy`.

Each upgraded agent saves a startup counter with its identity. Once a server has seen a numbered report,
it rejects earlier generations and reports without a generation for that enrollment. Keep the current
agent data directory. If you restore an older identity or downgrade an agent while keeping the upgraded
servers, drain the machine first and rejoin it with a new enrollment after its jobs finish.

To roll back, stop all upgraded servers first. Check that the old version understands the configuration.
An older server cannot enforce `revoked_agents` or authorize upgraded agents' peer downloads. Keep removed
machines isolated and account for these differences before restarting an older release.

## Restore drill

Restore a backup into a fresh database or [SQLite directory](install.md#back-up-and-restore). Keep a drill
isolated from production agents, production servers and external integrations. Use the matching master key.
For SQLite, start just one server. For PostgreSQL, start one server and its standbys, then check
`runherd status` on each and confirm exactly one leader. Run `runherd audit verify`.
Reconnect a test agent and run a job. Check an existing cache entry if the original
agent disks are available. The database stores cache metadata. The bytes stay on the machines.

Include a machine that was enrolled at backup time. Rehearse the following cases with
test enrollment IDs. Check the restored machine list against the expected result in each case.

| Evidence since the backup | Decision to verify |
| --- | --- |
| Successful removal, including a successful retry after a failure | Revoke the old enrollment ID once, even if several audit events name it. |
| Failed removal with an audit event and a later inventory confirming the enrollment | Keep the verified enrollment unless you explicitly choose to revoke it. |
| No removal event and a current inventory confirming the enrollment | Keep the verified enrollment. |
| Original database unavailable and the records disagree or are incomplete | Record the uncertainty and the operator's decision. Rehearse revoking the old ID and rejoining the verified machine with a new token. |

## Recover with live agents

An older snapshot can omit entire machines or VMs that started after the backup. A normal server may tell
those machines they were removed or tell an agent to destroy an untracked VM. Use these steps for either
SQLite or PostgreSQL before allowing normal traffic.

1. Stop **all** Runherd servers, including standbys and automatic restarts. Preserve the original database.
   Point the recovery configuration at the fresh restore and the matching master key. Make sure the agents
   can reach the recovery server at a configured address.
2. Run one foreground server and inspect its logs.

   ```bash
   runherd server --config /path/to/server.yaml --recovery
   ```

   On Linux, run the foreground process as the service user with the same state directory as the
   service. For the default installation, with the recovery configuration pointing at the restore, run

   ```bash
   sudo -u runherd env STATE_DIRECTORY=/var/lib/runherd/server runherd server --config /etc/runherd/server.yaml --recovery
   ```

   Recovery logs include informational messages even when the configured log level is warning or error.
   This mode requires the existing schema, CA and signing key. It skips migrations and scheduling. On
   PostgreSQL it takes the leader lock and replaces `lead.token`. It records bounded inventory from machines
   with verifiable certificates and replies to sync with HTTP 503 and `Retry-After`. It issues no VM orders
   and grants no access to unknown machines. Enrollment, renewal, admin operations, cache access and the
   normal health endpoint are unavailable. Keep service managers from restarting the normal server.
3. Check the CA fingerprint and expected counts in `recovery mode active`. Compare the machines that report
   with your own inventory. Review unknown machines, newer certificates and the fields `untracked_vm_ids`,
   `ending_vm_ids`, `missing_vm_ids`, `advanced_vm_ids` and `vms_truncated`. A VM in `advanced_vm_ids` may
   have taken work since the snapshot, even if its ID matches a warm VM in the backup. When
   `inventory_incomplete` is true, wait for the hypervisor to recover and the agent to report a complete
   list before deciding which VMs are gone. An unknown machine may have joined after the backup
   or been removed earlier. Verify its identity independently. A silent machine may still be running jobs.
4. Let active jobs finish where possible, or stop them out of band. Recovery mode cannot reconstruct lost
   assignments, renew certificates or keep a job alive past its own timeout. If a more current database is
   available, prefer that state. Never run two normal fleets against different copies of the database.
5. Reconcile removals since the backup by enrollment ID. Runherd writes `machine.remove` to the audit log
   **before** it changes the registration. An entry records an attempt. Even a verified audit chain cannot
   tell you whether the removal succeeded. Compare exported events with the last confirmed machine list,
   command results and an independent inventory. If the original database is gone and the outcome is
   uncertain, document the decision for each affected ID. When in doubt, revoke the old enrollment
   and rejoin the machine after verifying its identity.

   Put the exact IDs you decided to revoke in `revoked_agents` on **every** server before normal startup. Normal leadership
   applies and audits these removals before serving. Recovery mode only observes. Separately account for tokens
   and other credentials restored from the backup, and restrict access until you have revoked any that are stale.
6. Stop the foreground process with SIGINT or SIGTERM. Point the normal service configuration at the
   database and master key you verified. Start one normal server (`sudo runherd service restart server`
   on Linux), verify its audit chain and compare the machine list with your decisions from step 5.
   Then start any PostgreSQL standbys.
   Rejoin verified post-snapshot machines with new join tokens.

## Recover from a lost enrollment response

`POST /agent/v1/enroll` consumes a join token use, creates the machine record and appends a `machine.join`
audit event in one transaction. If the connection drops, the server stops, or a concurrent write fences the
leader with an uncertain commit outcome after that transaction commits and before the response reaches the
agent, the machine does not save its identity while the server already holds the enrollment.

Runherd **never** automatically reissues an agent certificate based on machine name or CSR alone. Retrying
with the same name returns a conflict (`409`), and retrying with an exhausted single-use token is rejected
(`401`). When a join fails without saving an identity or reports an uncertain outcome:

1. If the server reported an uncertain commit outcome or lost leadership, wait for failover or restart so
   you inspect the active leader's committed state rather than a fenced server.
2. Check whether the machine was registered and inspect the audit log on the leader:

   ```bash
   runherd machine list
   runherd machine show NAME
   runherd audit list
   ```

   Look for the machine record and a `machine.join` event naming `NAME` (with its enrollment `id` and `token`).
3. If the machine was **already registered** and never saved its identity:
   - Independently verify the machine's identity before replacing it.
   - Remove the unreceived enrollment on the leader (its unused certificate stops working at once):

     ```bash
     sudo runherd machine remove NAME
     ```

   - Confirm `NAME` no longer appears in `runherd machine list`, issue a fresh join token with
     `sudo runherd machine add`, and run `runherd join -` on the machine.
4. If **no** machine record and **no** `machine.join` event exist (and the machine did not save an identity),
   verify the machine's identity and retry with a valid join token.
