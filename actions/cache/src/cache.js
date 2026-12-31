// A bundle of its own, because it takes a while to load and is not always needed.
import {isFeatureAvailable, restoreCache as upstreamRestoreCache, saveCache} from '@actions/cache'
import {withRestorePaths} from './safe-tar.js'

export function restoreCache(paths, primaryKey, restoreKeys, options, enableCrossOsArchive) {
  return withRestorePaths(paths, () =>
    upstreamRestoreCache(paths, primaryKey, restoreKeys, options, enableCrossOsArchive),
  )
}

export {isFeatureAvailable, saveCache}
