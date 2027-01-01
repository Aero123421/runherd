# Usage and reference costs

Runherd tracks completed GitHub Actions jobs, dedicated VM wall-time, warm-pool overhead, and GitLab VM-group usage over rolling `24h`, `7d`, and `30d` windows. It can also compute optional hosted-runner reference costs using rates that you configure explicitly in `server.yaml`.

## Dashboard, API, and CLI

- **Web UI**: open **Usage** (`#/usage`) to view totals, repository rankings, per-size breakdowns, and GitLab VM-group time. Click a repository to jump to its jobs in `#/jobs`, filtered by both its normalized GitHub origin host and repository (the active host filter is shown and can be cleared). Open **Cache** (`#/cache`) and click a repository (`#/cache/<repo>`) to search cached keys by byte-exact prefix and optionally clear matching entries.
- **CLI**:
  ```sh
  runherd usage --window 7d --sort execution --limit 50
  runherd usage --window 30d --sort cost --json
  runherd cache list acme/web --prefix Linux-node-
  ```
- **API**:
  - `GET /api/v1/usage?window=7d&sort=execution&limit=50`
  - `GET /api/v1/jobs?repo=acme/web&host=https://github.com&limit=100`
  - `GET /api/v1/cache/entries?repo=acme/web&prefix=Linux-node-&limit=100`

The API accepts `viewer`, `operator`, and `admin` roles. Target-scoped callers see only permitted repositories, totals recomputed exclusively from those repositories, permitted GitLab groups, and no fleet-wide warm/unassigned overhead or raw `pricing.exclude` patterns. `gitlab`-role tokens are denied (`403`).

The optional `host` parameter on `GET /api/v1/jobs` accepts a normalized `http(s)` origin (default ports `:80`/`:443` stripped) and applies the origin predicate in SQL before `LIMIT`, strictly within the caller's existing authorization scope. Multiple targets (including retired targets) on the same origin are grouped together; legacy jobs with an empty `TargetID` match only when that origin is the installation's sole GitHub origin host. Each `api.Job` includes its normalized `host` when its target record exists.

## What is measured

- **GitHub job count and execution time**: completed jobs in `[from, to]`, preferring server-clock `vm.FinishedAt - vm.StartedAt` and falling back to GitHub-clock `job.FinishedAt - job.StartedAt` when clocks match and the job was not lost (`gone`). Inverted timestamps are clamped to `0`. Completed jobs whose VMs are still `running` or `ending` (or older than the instance scan window) are still joined against live in-memory and stored instance records so refusals, `StartLocal` durations, and available VM end times are reflected before teardown completes.
- **Dedicated VM time**: for each placed GitHub VM, `boot (ReadyAt - PlacedAt) + active (end - AssignedAt)`, where `end` is `GoneAt` when present and not before `FinishedAt`. Pre-assignment warm-pool idle time (`AssignedAt - ReadyAt`, or `end - ReadyAt` when unassigned) is excluded from repository totals and reported under fleet `overhead.warm_idle_seconds` for unscoped callers.
- **Edge cases**:
  - Hook-refused fork jobs count under `refused_jobs` with `0` execution time, `0` billed time, and `0` cost; any pre-assignment warm idle goes to `warm_idle_seconds`, and boot/active time goes to `unassigned_vm_seconds`.
  - Unstarted canceled or `gone` jobs count under `canceled_jobs` with `0` execution time and `0` cost. Repositories with only refused or unstarted jobs (`jobs == 0 && vms == 0`) are omitted from `repos` and `total.repos` while keeping `total.refused_jobs` and `total.canceled_jobs` accurate.
  - Earlier failed VM attempts of a reopened job contribute to `vms` and `vm_seconds` for that repository without double-counting completed `jobs` or reference cost, matching by `Report.Repository` or by the loaded job's `JobID` when the agent exited before reporting `JobReport`.
  - Legacy jobs without `TargetID` merge with the installation's GitHub origin host when only one GitHub host is configured, and remain separate when multiple hosts exist. The dashboard labels unresolved rows “unknown host” and omits the Jobs link to avoid mixing history from different hosts.
- **GitLab VMs**: `gitlab-runner` does not report project names or job boundaries to Runherd, so GitLab usage is reported strictly as VM count and total VM wall-time per `(group, size)`.
- **Retention and scan cap**: completed jobs and ended VMs are kept for 30 days. Each table scan is bounded to `[from, to]` (or `[createdFrom, to]` for instances, excluding future-clock rows) and capped at `100,000` newest rows; if the cap is reached, `truncated: true` and `covered_from` are returned. When the global scan hits the cap, target-scoped callers re-query using SQL scope predicates matching `#/jobs` (`jobs_target` expressions) so another tenant's traffic cannot starve their history or leak global truncation metadata. Cache key/hit totals live on `#/overview` and `#/cache` because `cache_days` is bucketed by UTC calendar day rather than rolling windows.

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
- `rates`: per-minute rates by configured size name, parsed as exact fixed-point micro-units (up to 6 decimal places, max `10000` per minute, no `float64` parsing). An omitted size or a started job with unknown execution duration is treated as **unpriced** (`unpriced_jobs`); an explicit `"0"` is treated as **priced at 0**. Repository rows, the `Other` aggregate (`other_repos.excluded_jobs`), and per-size breakdowns (`priced_jobs`, `unpriced_jobs`, `excluded_jobs`) distinguish exact zero, partial totals, all-unpriced, and all-excluded rows separately from whether a rate is configured (`priced` / `rate`). Setting `currency`, `round_to`, `min_duration`, or `exclude` without `rates` is rejected by configuration validation.
- `round_to`: per-job ceiling unit, whole seconds from `1s` to `1h` (default `1m`).
- `min_duration`: minimum billed duration per started job (including started jobs with known zero duration such as same-second timestamps), whole seconds from `0s` to `1h` (default `round_to`; set `0s` to disable).
- `exclude`: case-insensitive `owner` or `owner/repo` entries omitted from cost calculations (raw entries are never exposed by the API to callers).

> **Important**: figures shown as *Hosted equivalent* / *Reference cost* multiply completed GitHub job execution durations by the rates you configure. They are **not** actual billing savings and do not account for free public repositories, included plan minutes, Enterprise discounts, or host hardware, power, and network costs.

## Performance and HA compatibility

- Runherd creates one leader-only partial index (`jobs_finished ON jobs (state, finished_at) WHERE finished_at > 0`) at server startup without bumping `schema_version`, keeping PostgreSQL standby upgrades and rollbacks compatible.
- Queries read plain columns and unmarshal minimal JSON projections in Go—never casting `doc` to `json`/`jsonb` on PostgreSQL (safe with `\u0000` escapes).
- Unfiltered window snapshots are cached in memory for 5 seconds and coalesced per window so concurrent dashboard tabs share a single database scan while applying per-caller scope filtering in memory.
