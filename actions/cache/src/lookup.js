import {AsyncLocalStorage} from 'node:async_hooks'

// Header understood by Runherd's agent cache endpoints to return metadata
// without materializing a blob, holding it, or starting a peer transfer.
export const LOOKUP_ONLY_HEADER = 'X-Runherd-Lookup-Only'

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
