# Usage and reference costs

Runherd tracks completed GitHub Actions jobs, dedicated VM wall-time, warm-pool overhead, and GitLab VM-group usage over rolling `24h`, `7d`, and `30d` windows. It can also compute optional hosted-runner reference costs using rates that you configure explicitly in `server.yaml`.

## Dashboard, API, and CLI

- **Web UI**: open **Usage** (`#/usage`) to view totals, repository rankings, per-size breakdowns, and GitLab VM-group time. Click a repository to jump to its jobs in `#/jobs`. Open **Cache** (`#/cache`) and click a repository (`#/cache/<repo>`) to search cached keys by byte-exact prefix and optionally clear matching entries.
- **CLI**:
  ```sh
  runherd usage --window 7d --sort execution --limit 50
  runherd usage --window 30d --sort cost --json
  runherd cache list acme/web --prefix Linux-node-
  ```
- **API**:
  - `GET /api/v1/usage?window=7d&sort=execution&limit=50`
  - `GET /api/v1/cache/entries?repo=acme/web&prefix=Linux-node-&limit=100`

The API accepts `viewer`, `operator`, and `admin` roles. Target-scoped callers see only permitted repositories, totals recomputed exclusively from those repositories, permitted GitLab groups, and no fleet-wide warm/unassigned overhead or raw `pricing.exclude` patterns. `gitlab`-role tokens are denied (`403`).

## What is measured

- **GitHub job count and execution time**: completed jobs in `[from, to]`, preferring server-clock `vm.FinishedAt - vm.StartedAt` and falling back to GitHub-clock `job.FinishedAt - job.StartedAt` when clocks match and the job was not lost (`gone`). Inverted timestamps are clamped to `0`.
- **Dedicated VM time**: for each placed GitHub VM, `boot (ReadyAt - PlacedAt) + active (end - AssignedAt)`, where `end` is `GoneAt` when present and not before `FinishedAt`. Pre-assignment warm-pool idle time (`AssignedAt - ReadyAt`) is excluded from repository totals and reported under fleet overhead for unscoped callers.
- **Edge cases**:
  - Hook-refused fork jobs count under `refused_jobs` with `0` execution time, `0` billed time, and `0` cost; their VM time goes to unassigned overhead.
  - Unstarted canceled jobs count under `canceled_jobs` with `0` execution time and `0` cost.
  - Earlier failed VM attempts of a reopened job contribute to `vms` and `vm_seconds` for that repository without double-counting completed `jobs` or reference cost.
- **GitLab VMs**: `gitlab-runner` does not report project names or job boundaries to Runherd, so GitLab usage is reported strictly as VM count and total VM wall-time per `(group, size)`.
- **Retention and scan cap**: completed jobs and ended VMs are kept for 30 days. Each table scan is capped at `100,000` newest rows; if the cap is reached, `truncated: true` and `covered_from` are returned. Cache key/hit totals live on `#/overview` and `#/cache` because `cache_days` is bucketed by UTC calendar day rather than rolling windows.

## Optional reference costs

Reference pricing is **off by default**. Runherd ships no vendor pricing tables, no exchange rates, and no default currency, and makes no external billing API calls.

```yaml
# server.yaml
pricing:
  currency: USD
  round_to: 1m
  min_duration: 1m
  exclude: [acme/public-docs]
  rates:
    runherd-linux: "0.016"
    runherd-macos: "0.062"
```

- `currency`: required 3-letter uppercase ISO 4217 code (for example `USD`, `JPY`, `EUR`). Display rounding follows ISO 4217 minor units (`0` decimals for `JPY`, `3` for `KWD`, `2` otherwise).
- `rates`: per-minute rates by configured size name, parsed as exact fixed-point micro-units (up to 6 decimal places, max `10000` per minute, no `float64` parsing). An omitted size is treated as **unpriced** (`unpriced_jobs`); an explicit `"0"` is treated as **priced at 0**.
- `round_to`: per-job ceiling unit, whole seconds from `1s` to `1h` (default `1m`).
- `min_duration`: minimum billed duration per started job, whole seconds from `0s` to `1h` (default `round_to`; set `0s` to disable).
- `exclude`: case-insensitive `owner` or `owner/repo` entries omitted from cost calculations (raw entries are never exposed by the API to callers).

> **Important**: figures shown as *Hosted equivalent* / *Reference cost* multiply completed GitHub job execution durations by the rates you configure. They are **not** actual billing savings and do not account for free public repositories, included plan minutes, Enterprise discounts, or host hardware, power, and network costs.

## Performance and HA compatibility

- Runherd creates one leader-only partial index (`jobs_finished ON jobs (state, finished_at) WHERE finished_at > 0`) at server startup without bumping `schema_version`, keeping PostgreSQL standby upgrades and rollbacks compatible.
- Queries read plain columns and unmarshal minimal JSON projections in Go—never casting `doc` to `json`/`jsonb` on PostgreSQL (safe with `\u0000` escapes).
- Unfiltered window snapshots are cached in memory for 5 seconds and coalesced per window so concurrent dashboard tabs share a single database scan while applying per-caller scope filtering in memory.
