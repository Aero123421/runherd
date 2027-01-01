import {AsyncLocalStorage} from 'node:async_hooks'
import path from 'node:path'

// Header understood by Runherd's agent cache endpoints to return metadata
// without materializing a blob, holding it, or starting a peer transfer.
export const LOOKUP_ONLY_HEADER = 'X-Runherd-Lookup-Only'

// Stable placeholder used in @actions/cache version hashing so different
// RUNNER_TEMP directories produce the same version when the marker is present.
export const MARKER_VERSION_TOKEN = '__runherd_cache_marker__'

const lookupStore = new AsyncLocalStorage()

export function withLookup(meta, fn) {
  return lookupStore.run(meta, fn)
}

export function isRunherdLookupOnly() {
  return lookupStore.getStore() != null
}

export function recordLookupScope(scope) {
  const meta = lookupStore.getStore()
  if (meta && typeof scope === 'string') {
    meta.scope = scope
  }
}

export function normalizeCacheVersionPaths(paths) {
  if (!Array.isArray(paths)) return paths
  const runnerTemp = process.env.RUNNER_TEMP
  if (!runnerTemp) return paths.slice()
  const markerPath = path.resolve(runnerTemp, 'runherd-cache')
  const markerCmp = process.platform === 'win32' ? markerPath.toLowerCase() : markerPath
  return paths.map(p => {
    if (typeof p !== 'string') return p
    const resolved = path.resolve(p)
    const cmp = process.platform === 'win32' ? resolved.toLowerCase() : resolved
    return cmp === markerCmp ? MARKER_VERSION_TOKEN : p
  })
}
