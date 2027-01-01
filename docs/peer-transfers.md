# Peer Transfers and Wire Delta Reuse

This document describes Runherd's foreground machine-to-machine blob transfer protocol on the mTLS peer listener (`7444/tcp`), covering bounded parallel HTTP `Range`, adaptive peer selection, FastCDC recipe wire delta reuse, and coexistence with `v0.1.x` agents.

## Scope & Storage Contract

- **Flat on-disk storage**: Blobs stay flat at `blobs/ab/<hex>` (and `.new`). No physical `chunks/` CAS migration is performed.
- **Sidecar recipes**: For blobs `>= 1 MiB` (`blob.MinChunkedBlob`), agents lazily or asynchronously compute Normalized FastCDC recipes (`Min=256 KiB`, `Avg=1 MiB`, `Max=2 MiB`) and store them as sidecars at `manifests/ab/<hex>`. Sidecar bytes are not counted in logical `BlobState.Size` or physical `TierState.Used`. Orphan/corrupt manifests are removed on startup and when their parent blob is deleted or evicted.
- **Zero DB schema changes**: The server database continues to store only whole-blob digests (`cache_entries`, `cache_blobs`, `images`).
- **Background copies**: [Replication](replication.md) uses a single low-priority stream so foreground transfers can take precedence.

After a burst of uploads, each disk flushes pending writes before indexing one file at a time.
This limits how much space deleted files can occupy while a scan still has them open.
A peer requesting a recipe can start it immediately or join a scan already in progress.

## Peer Endpoints (`7444/tcp`, TLS 1.3 mTLS)

All endpoints enforce live membership verification (`POST /agent/v1/cache/peer` via `allowPeer`) **before** claiming a transfer slot and fail closed (`403` / `503`) on revoked machines, expired certificates, or server outages. Client requests pin the expected peer agent ID and require `ExtKeyUsageServerAuth` via `pki.PinPeerTLS`.

Every `2xx` and `503` response sets `X-Runherd-Peer-Load: <active>/<max>`.

| Endpoint | Slot | Description |
|---|---|---|
| `GET /peer/v1/blobs/{digest}` | Yes (`32` max) | Existing whole-blob and HTTP `Range` serving via `OpenDirect`. |
| `GET /peer/v1/blobs/{digest}/recipe` | No (5s write deadline) | Returns binary `RHM1` recipe (`application/vnd.runherd.recipe.v1`, `<= 2.5 MiB`) from disk, lazy singleflight indexing, or an active in-flight transfer. Returns `404` for unknown or `< 1 MiB` blobs. |
| `GET /peer/v1/blobs/{digest}/have` | No (5s write deadline) | Returns an MSB-first bitfield of verified chunks for an active transfer (`200 OK`), or `204 No Content` with `X-Runherd-Have: all` when committed locally. |
| `POST /peer/v1/chunks` | Yes (`32` max) | Accepts JSON `{"blob":"sha256:...", "chunks":["sha256:...", ...]}` (`1..16` chunks). Streams frames `[status uint8 (1=ok,0=missing)][digest 32B][size uint32 BE][bytes if ok]` using pooled `256 KiB` buffers and `steady` write deadlines. |

## Binary Recipe Format (`RHM1`)

- Header (`16 bytes`): `Magic "RHM1"` (4 bytes) + `Version uint32 BE = 1` (4 bytes) + `TotalSize int64 BE` (8 bytes).
- Entries (`N * 36 bytes`, `N <= 65,536`): `SHA256 [32]byte` + `Size uint32 BE` (`1..8 MiB`).
- `DecodeRecipe` validates magic, version, alignment, chunk bounds, count cap, and overflow-free cumulative size matching the expected blob size.

## Transfer Modes & Fallback

For blobs `< 1 MiB`, Runherd uses the existing sequential transfer path.

For blobs `>= 1 MiB`:

1. **Delta Chunk Assembly (`blob.Store.Assemble`)**:
   - Fetches an `RHM1` recipe from the best full source (validating `Content-Type: application/vnd.runherd.recipe.v1` and decoding immediately).
   - Scans the bounded in-memory donor index (`donors`, capped at `262,144` entries) and copies any matching chunks locally from existing flat blobs (`pread` + SHA-256 verification). Unchanged blocks from prior VM images or cache versions transfer **0 network bytes**.
   - Fetches only missing chunks across full and active partial peers using up to `4` workers per transfer, at most `2` workers per peer (when `>= 2` peers hold needed chunks), and a global outbound cap of `16` streams per agent.
   - **Non-streaming (`Cache.Bring`)**: Missing chunk indices are shuffled per transfer so concurrent receivers fetch disjoint chunks and relay them via `/have` + `POST /peer/v1/chunks`.
   - **Streaming (`Cache.open`)**: Uses a sliding window `[firstMissing, firstMissing+32)` after fetching the first missing chunk on its own to start the reader promptly.
   - **Whole-blob verification**: Streaming readers only observe contiguous verified chunks up to `size - 64 KiB` (`heldBack`). The final `64 KiB` is released only after the flat whole-blob SHA-256 matches `digest`. A forged recipe whose chunks pass individually but fail the whole-blob hash is rejected, blacklisted for that peer, and never published.
   - **Straggler hedging**: When `<= 2` chunks remain in flight and one exceeds `max(3 * median, 1.5s)`, one hedged request is sent to an idle alternate peer.
2. **Bounded Parallel HTTP `Range` Fallback (`blob.Store.FetchParallel`)**:
   - Triggered automatically when all peers return `404`/`405`/`501` (or non-`RHM1` content type) on `/recipe`, or after blacklisting a forged recipe.
   - Stripes `1 MiB` (`< 16 MiB` blobs) or `4 MiB` (`>= 16 MiB` blobs) `Range` requests across full seeds with the same concurrency and streaming `heldBack` guarantees.
   - If a peer ignores `Range` and replies `200 OK` with the full length, falls back cleanly to the original sequential `Fetch`.
3. **Mixed `v0.1.x` + New Fleets**:
   - If a new peer serves `/recipe` while a `v0.1.x` peer returns `404`/`405` on `POST /peer/v1/chunks`, the receiver seamlessly switches that `v0.1.x` peer to single-chunk `GET /peer/v1/blobs/{digest}` with `Range: bytes=off-end`.
   - Old `v0.1.x` agents continue reading `GET /peer/v1/blobs/{digest}` (with or without `Range`) unchanged.

## Adaptive Peer Selection

- **Server hints (`internal/server/peer_hints.go`)**:
  - `api.BlobSource` carries optional `mode`, `same_subnet` (literal IP `/24` IPv4 or `/64` IPv6 match, no DNS), `load_pct` (`0..100` from `Used.CPU/Room.CPU` plus `+35` while building), and `partial`.
  - Full sources are pre-sorted by `(tier=ssd, mode=dedicated, same_subnet, load_pct)`.
  - For cache entries `>= 1 MiB`, a bounded in-memory `swarmTracker` (`1024` digests × `16` peers, `2m` TTL) appends up to `4` active `partial` receivers.
  - For VM images `>= 1 MiB`, `imagesPart` appends up to `4` deterministic overlay-ring `partial` neighbors (`+1, +2, +4, +8 mod N` over sorted online peer-capable lacking machines) so `SyncResponse.Revision` does not flap.
- **Agent EWMA scorer (`internal/cache/peerstats.go`)**:
  - Bounded to `64` peers (`2m` TTL). Passively records header RTT, body throughput (`>= 256 KiB` samples), and `X-Runherd-Peer-Load` (decayed linearly over `15s`).
  - Ranks peers by estimated service cost combining RTT, throughput, remote stream load, local in-flight streams, `load_pct`, tier penalty (`+25 ms` HDD), and mode penalty (`+5 ms` schedule, `+40 ms` shared).
  - Applies exponential cooldown (`2s` up to `30s`) on failures/`503` and skips cooled-down peers whenever healthy peers remain.

## Known Limitations

- **On-disk deduplication is not enabled**: Flat storage keeps both v1 and v2 blobs on disk in full; delta savings apply to **wire transfer bytes** only.
- **Compressed archives**: Low cross-version overlap on `.tar.zst`/`.tgz` reduces FastCDC chunk reuse, though parallel transfer and peer scoring still apply.
- **Donor index cap**: The in-memory donor index is capped at `262,144` entries (plus a bounded reverse index for eviction) with at most `2` flat blob locations per chunk digest.
- **Server `same_subnet` uses literal IPs**: DNS hostnames in `peer.url` skip subnet matching to avoid DNS lookups in the lookup hot path.
