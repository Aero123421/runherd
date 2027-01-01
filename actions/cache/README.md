# Cache for directories

Caches directories such as `node_modules` without packing and unpacking them. On a Runherd machine the cached directory
is mounted, which is equally quick for every size, and only the files that a job reads are loaded. Everywhere else, and
for everything that is not a directory, the action does what [actions/cache](https://github.com/actions/cache) does. The
same workflow runs on all runners.

```yaml
steps:
  - uses: actions/checkout@v7
  - uses: Aero123421/runherd/actions/cache@v0
    id: cache
    with:
      path: node_modules
      key: node-${{ runner.os }}-${{ runner.arch }}-${{ hashFiles('package-lock.json') }}
      restore-keys: node-${{ runner.os }}-${{ runner.arch }}-
  - if: steps.cache.outputs.cache-hit != 'true'
    run: npm ci
```

At the end of a job that has succeeded, the action saves what is not there yet under exactly this key.

| Input | |
|---|---|
| `path` | Directories, files and patterns, one per line. Relative ones begin at the workspace, `~` is the home directory. |
| `key` | The key to restore from and to save under. |
| `restore-keys` | Beginnings of other keys to restore from, one per line. |
| `fail-on-cache-miss` | `true`: the step fails if something was not found. |
| `lookup-only` | `true`: only look, restore nothing. |

The output `cache-hit` is `true` if everything was found under exactly this key, `false` if it was found under another
one or only in part, and empty if nothing was found.

## Good to know

- For a normal archive, restore checks the requested paths, including `!` exclusions. The limits are 500,000
  distinct entries, 16 GiB of file data and 17 GiB of decompressed tar data. Above 64 MiB, the decompressed
  stream must also fit within 100 times the archive size. Split a larger cache into separate keys.
- After an upgrade, a cache that mixes volumes and normal files can miss once. Its key now works across
  runners with different temporary directories.
- Runherd compares cache keys byte-for-byte, unlike GitHub's hosted cache which is case-insensitive.
- `lookup-only: true` uses a metadata-only lookup on Runherd without downloading or mounting blobs or starting peer
  transfers.
- When restoring a mix of volumes and normal cache entries, an exact hit in the normal cache beats a prefix-matched
  volume hit in the same or a closer branch scope. Runherd checks metadata before transferring or mounting a shadowed
  volume.
- Volume paths must resolve strictly inside the real workspace with no symlinks along the path and no overlapping glob
  patterns, and at most 12 distinct volumes are mounted per job. Ineligible paths and top-level symlinks use the normal
  cache, and if saving a directory as a volume fails (for reasons other than the key already existing), the post step
  falls back to the normal cache.
- Use the action after `actions/checkout`, which would otherwise try to remove the directory again.
- Whatever is in the directory can be changed, renamed and deleted. The directory itself is a mount point: `rm -rf`
  empties it, but then says that it is busy.
- Directories that are not empty before they are restored, that have patterns in their paths or that only exist inside a
  job container use the normal cache. The log says so. A job container shares the workspace and the home directory with
  its machine, so mounting works there.
- Files keep the numbers of their owners. A container that runs as root does not get what another user has saved.
- Only Linux can mount such directories.

## Changing the action

GitHub runs what is in `dist`, so that has to be committed. `npm ci && npm run build` makes it from `src`.
