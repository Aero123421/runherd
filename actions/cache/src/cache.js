// A bundle of its own, because it takes a while to load and is not always needed.
import {isFeatureAvailable, restoreCache as upstreamRestoreCache, saveCache} from '@actions/cache'
import {withLookup} from './lookup.js'
import {withRestorePaths} from './safe-tar.js'

export function restoreCache(paths, primaryKey, restoreKeys, options, enableCrossOsArchive) {
  const lookup = options?.lookupOnly && process.env.RUNHERD_URL ? {scope: undefined} : null
  return withRestorePaths(paths, () =>
    withLookup(lookup, () =>
      upstreamRestoreCache(paths, primaryKey, restoreKeys, options, enableCrossOsArchive),
    ),
  )
}

export async function lookupCache(paths, primaryKey, restoreKeys, enableCrossOsArchive) {
  const lookup = process.env.RUNHERD_URL ? {scope: undefined} : null
  const matchedKey = await withRestorePaths(paths, () =>
    withLookup(lookup, () =>
      upstreamRestoreCache(paths, primaryKey, restoreKeys, {lookupOnly: true}, enableCrossOsArchive),
    ),
  )
  if (matchedKey === undefined) return undefined
  return {matchedKey, scope: lookup?.scope}
}

export {isFeatureAvailable, saveCache}
