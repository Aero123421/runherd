# Background cache replication

When a cache entry lives only on `mode: shared` workstations, sleeping or powering off those machines turns the next
job's lookup into a miss. Runherd avoids that automatically by copying one replica of each shared-only cache blob to
an idle `mode: dedicated` machine in the background.

No configuration is required, and no database schema changes are introduced. When `cache.disabled: true` is set on the
server, replication is paused and any pending replica assignments are cleared.

## How it works

Replication uses pull-based desired state carried over the normal agent `Sync` loop (`Settings.Replicate`):

1. **Server planning (`15s` interval on the leader).**
   - Exits immediately without querying the database when `cache.disabled` is true, when no online peer-capable
     `shared` workstation exists, or when no idle `dedicated` target has eligible per-tier headroom.
   - Queries `SharedOnlyBlobs` for live cache entries (`lost_since = 0`) held by at least one online
     peer-capable `shared` machine and zero enrolled `dedicated` machines (including temporarily offline `dedicated`
     machines, avoiding redundant re-replication during brief restarts), filtering to `MAX(size)` within the largest
     remaining target headroom before applying `LIMIT` (`<= 32`), newest `used_at` first.
   - Picks one online, undrained, accepting `dedicated` machine that is not building an image, has CPU load `<= 25%`
     (preferring `Instances == 0`), and has room for the replica. After deducting existing assignments, the machine
     must have at least twice the blob size and at least `20%` of its total cache capacity free. An individual disk
     must also retain `20%` free capacity after the transfer. If the machine has SSDs, only those disks qualify.
   - If assigning replicas reduces the largest remaining target headroom during a pass, performs bounded follow-up
     queries (up to `8` passes and `32` inspected blobs total) so oversized candidates for fuller targets do not starve
     smaller eligible targets.
   - Prefers targets that share an active scale-set cache hint (`fleet.cacheHints`) or `/24` IPv4 / `/64` IPv6 subnet
     with a `shared` holder, tie-breaking deterministically with FNV-64a and keeping each assignment sticky for `5m`
     so plans do not flap.
   - Assigns at most `2` replicas per target agent at a time and calls `fleet.Refresh()` only when an agent's
     `Replicate` slice changes.
   - Recomputes each spec's sorted `Sources` slice on every tick so changing or departing `shared` holders propagate
     automatically.

2. **Agent execution (single-flight background worker).**
   - Runs at most `1` background replica pull at a time using the existing `Cache.Bring` path and marks peer requests
     with `X-Runherd-Priority: background`.
   - Checks local presence with `blob.Store.Hold` before fetching so blobs already on disk (including HDD) are skipped
     without triggering HDD-to-SSD promotion.
   - Cancels an active pull immediately when the server removes the digest from `Settings.Replicate`, updates its
     `Sources` (resetting retry backoff for the new source list), or when local foreground peer traffic starts.
   - Backs off exponentially (`5s` to `5m`) after failed pulls such as a sleeping peer or busy `503`.
   - Leaves completed replicas unpinned so normal cache eviction, VM disk space reclamation (`Idle`), and server
     garbage collection (`UnusedBlobs`) handle them like any other cached blob.
   - Reports the completed blob on the agent's normal `3s` `/agent/v1/cache/inventory` delta; the next server tick
     sees a `dedicated` holder and removes the spec from `Settings.Replicate`.

## Load bounds, politeness, and safety

- **Inbound peer slot isolation.** `ServePeers` enforces live membership and certificate serial checks
  (`POST /agent/v1/cache/peer`) before claiming a stream slot. Requests carrying `X-Runherd-Priority: background`
  are rejected with `503 Service Unavailable` whenever `8` or more total inbound peer streams are active, reserving
  the remaining `24` of `32` slots strictly for foreground jobs and VM image rollouts.
- **Foreground preemption.** Active outbound foreground peer transfers or inbound foreground peer streams pause
  background replication and cancel any in-flight replica pull immediately without counting as a retry failure.
- **Headroom floor and eviction safety.** Before starting a pull, the agent requires at least `20%` free capacity to
  remain on the target tier after storing the blob without evicting existing entries.
- **No wake locks.** Serving a background peer read on a `shared` workstation does not affect `host.watch` or
  `stayAwake`; the owner's machine may sleep at any time, and the dedicated target aborts cleanly and retries later.

## Compatibility

- Older `v0.1.x` servers omit `Settings.Replicate`; newer agents treat that as an empty desired set.
- Older `v0.1.x` agents ignore the unknown `replicate` field in `SyncResponse`.
- Older `v0.1.x` peers ignore the unknown `X-Runherd-Priority` HTTP header and serve normally.
- Newer peers treat requests without `X-Runherd-Priority` as foreground requests up to `32` streams.

## Current scope and limitations

- Replication uses the existing whole-blob `Cache.Bring` transfer path (chunk deduplication and parallel swarm
  transfer are implemented separately).
- The planner conservatively subtracts bytes already assigned to a machine from each eligible disk's free space.
  The agent prefers the disk with the most room above the `20%` floor and checks again when reserving space,
  including bytes held by other transfers. If no disk qualifies, replication waits. Background copies never
  evict existing blobs or spill onto HDDs on a mixed SSD and HDD machine.
- `Settings.Replicate` is reconstructed in memory on the leader every `15s`; after a leader restart or failover,
  planning resumes automatically from `cache_entries`, `cache_blobs`, and live agent state.
