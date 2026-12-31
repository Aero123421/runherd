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
