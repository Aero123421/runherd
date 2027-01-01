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
5. Reconcile removals since the backup using an external record, such as exported `machine.remove` audit events.
   Put the exact enrollment IDs in `revoked_agents` on **every** server before normal startup. Normal leadership
   applies and audits these removals before serving. Recovery mode only observes. Separately account for tokens
   and other credentials restored from the backup, and restrict access until you have revoked any that are stale.
6. Stop the foreground process with SIGINT or SIGTERM. Point the normal service configuration at the
   database and master key you verified. Start one normal server (`sudo runherd service restart server`
   on Linux), verify its audit chain and machine list, then start any PostgreSQL standbys.
   Rejoin verified post-snapshot machines with new join tokens.
