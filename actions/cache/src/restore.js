import * as core from '@actions/core'
import {besideVolumes, end, isAllowed, isSameKey, isTrue, readInputs, size} from './common.js'
import {classifyVolumePaths, isUnsupported, restoreVolume} from './volumes.js'

restore()
  .catch(error => core.setFailed(error.message))
  .finally(end)

async function restore() {
  const {key, restoreKeys, paths} = readInputs()
  const lookupOnly = isTrue('lookup-only')

  // Under which key each volume was found, and which paths cannot be volumes. The step
  // at the end of the job needs both.
  const volumes = Object.create(null)
  const unfit = []
  if (isAllowed('read')) {
    const {volumes: candidates, skipped} = classifyVolumePaths(paths)
    for (const s of skipped) {
      unfit.push(s.path)
      core.info(`${s.path}: using the normal cache, because ${s.reason}`)
    }
    await Promise.all(
      candidates.map(async p => {
        const start = Date.now()
        try {
          const found = await restoreVolume(p, key, restoreKeys, lookupOnly)
          if (!found.hit) return
          volumes[p] = found.matched_key
          if (!lookupOnly) core.info(`${p}: mounted ${size(found.size)} in ${Date.now() - start} ms`)
        } catch (error) {
          if (isUnsupported(error)) {
            unfit.push(p)
            core.info(`${p}: using the normal cache, because ${error.message}`)
          } else core.warning(`${p} was not restored: ${error.message}`)
        }
      }),
    )
  }

  // What is no volume may still be in the normal cache: files, patterns, and what a
  // job stored on a machine that has no volumes.
  const rest = paths.filter(p => !Object.hasOwn(volumes, p))
  let restKey
  if (rest.length > 0) {
    restKey = await restoreNormal(rest.length < paths.length ? besideVolumes(rest) : rest, key, restoreKeys, lookupOnly)
  }
  core.saveState('found', {key, paths, volumes, unfit, rest, restKey})

  const found = Object.values(volumes).concat(restKey ?? [])
  const complete = rest.length === 0 || restKey !== undefined
  if (!complete && isTrue('fail-on-cache-miss')) {
    throw new Error(`Failed to restore ${rest.join(', ')}, and fail-on-cache-miss is set. Input key: ${key}`)
  }
  if (found.length === 0) {
    // cache-hit stays empty then, as with actions/cache.
    core.info(`Cache not found for input keys: ${[key, ...restoreKeys].join(', ')}`)
    return
  }
  core.setOutput('cache-hit', String(complete && found.every(k => isSameKey(k, key))))
  const keys = [...new Set(found)].join(', ')
  core.info(lookupOnly ? `Cache found and can be restored from key: ${keys}` : `Cache restored from key: ${keys}`)
}

async function restoreNormal(paths, key, restoreKeys, lookupOnly) {
  const cache = await import('./cache.js')
  if (!cache.isFeatureAvailable()) {
    core.warning('This runner has no cache')
    return undefined
  }
  return cache.restoreCache(paths, key, restoreKeys, {lookupOnly})
}
