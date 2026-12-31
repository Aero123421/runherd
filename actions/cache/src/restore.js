import * as core from '@actions/core'
import {besideVolumes, end, isAllowed, isSameKey, isTrue, readInputs, size} from './common.js'
import {classifyVolumePaths, isUnsupported, restoreVolume} from './volumes.js'

restore()
  .catch(error => core.setFailed(error.message))
  .finally(end)

// Extracts the readable scope order from ACTIONS_RUNTIME_TOKEN's `ac` claim,
// matching internal/cacheindex/token.go Readable(): write-permitted scopes
// first, then read-only scopes in GitHub's order.
function readableScopeRank() {
  const token = process.env.ACTIONS_RUNTIME_TOKEN
  if (typeof token !== 'string') return null
  const parts = token.split('.')
  if (parts.length !== 3 || !parts[1]) return null
  try {
    const payload = JSON.parse(Buffer.from(parts[1], 'base64url').toString('utf8'))
    if (!payload || typeof payload.ac !== 'string') return null
    const grants = JSON.parse(payload.ac)
    if (!Array.isArray(grants)) return null
    const own = []
    const others = []
    for (const g of grants) {
      if (!g || typeof g.Scope !== 'string' || !g.Scope || typeof g.Permission !== 'number') continue
      if ((g.Permission & 1) === 0) continue
      if ((g.Permission & 2) !== 0) own.push(g.Scope)
      else others.push(g.Scope)
    }
    const ranks = new Map()
    for (const scope of own.concat(others)) {
      if (!ranks.has(scope)) ranks.set(scope, ranks.size)
    }
    return ranks.size > 0 ? ranks : null
  } catch {
    return null
  }
}

// Reports whether an exact normal cache hit in normalScope should beat a
// prefix volume hit in volumeScope, respecting Runherd's scope priority
// (token readable order > shared other-repo "").
export function normalBeatsVolumePrefix(volumeScope, normalScope) {
  if (typeof volumeScope !== 'string' || typeof normalScope !== 'string') return false
  if (volumeScope === normalScope) return true
  if (normalScope === '') return false
  if (volumeScope === '') return true
  const ranks = readableScopeRank()
  if (ranks) {
    const normalRank = ranks.get(normalScope)
    const volumeRank = ranks.get(volumeScope)
    if (normalRank !== undefined && volumeRank !== undefined) {
      return normalRank <= volumeRank
    }
  }
  const currentRef = process.env.GITHUB_REF || ''
  if (currentRef && normalScope === currentRef) return true
  if (currentRef && volumeScope === currentRef) return false
  const base = process.env.GITHUB_BASE_REF
  if (base && normalScope === `refs/heads/${base}`) return true
  if (base && volumeScope === `refs/heads/${base}`) return false
  if (normalScope.startsWith('refs/pull/') && !volumeScope.startsWith('refs/pull/')) return true
  if (volumeScope.startsWith('refs/pull/') && !normalScope.startsWith('refs/pull/')) return false
  return false
}

async function restore() {
  const {key, restoreKeys, paths} = readInputs()
  const lookupOnly = isTrue('lookup-only')

  // Under which key each volume was found, and which paths cannot be volumes. The step
  // at the end of the job needs both.
  const volumes = Object.create(null)
  const volumeMeta = Object.create(null)
  const unfit = []
  let reusedRestKey
  let reusedRestLen
  if (isAllowed('read')) {
    const {volumes: candidates, skipped} = classifyVolumePaths(paths, {restoring: true})
    for (const s of skipped) {
      unfit.push(s.path)
      core.info(`${s.path}: using the normal cache, because ${s.reason}`)
    }
    // Look up volume candidates without transferring or mounting first so a
    // stale volume prefix cannot shadow an exact normal cache hit in the same
    // or a closer branch scope.
    await Promise.all(
      candidates.map(async p => {
        try {
          const found = await restoreVolume(p, key, restoreKeys, true)
          if (!found.hit) return
          volumeMeta[p] = {key: found.matched_key, scope: found.scope}
        } catch (error) {
          if (isUnsupported(error)) {
            unfit.push(p)
            core.info(`${p}: using the normal cache, because ${error.message}`)
          } else core.warning(`${p} was not restored: ${error.message}`)
        }
      }),
    )

    const foundVolumePaths = Object.keys(volumeMeta)
    const exactVolumes = new Set(foundVolumePaths.filter(p => isSameKey(volumeMeta[p].key, key)))
    const prefixVolumes = foundVolumePaths.filter(p => !exactVolumes.has(p))
    if (prefixVolumes.length > 0) {
      const nonExact = paths.filter(p => !exactVolumes.has(p))
      const checkPaths = nonExact.length < paths.length ? besideVolumes(nonExact) : nonExact
      const normalExact = await lookupNormal(checkPaths, key, [])
      if (
        normalExact &&
        isSameKey(normalExact.matchedKey, key) &&
        prefixVolumes.every(p => normalBeatsVolumePrefix(volumeMeta[p].scope, normalExact.scope))
      ) {
        for (const p of prefixVolumes) {
          delete volumeMeta[p]
        }
        if (lookupOnly) {
          reusedRestKey = normalExact.matchedKey
          reusedRestLen = nonExact.length
        }
      }
    }

    const chosen = Object.keys(volumeMeta)
    if (lookupOnly) {
      for (const p of chosen) {
        volumes[p] = volumeMeta[p].key
      }
    } else {
      await Promise.all(
        chosen.map(async p => {
          const start = Date.now()
          try {
            const found = await restoreVolume(p, volumeMeta[p].key, restoreKeys, false)
            if (!found.hit) return
            volumes[p] = found.matched_key
            core.info(`${p}: mounted ${size(found.size)} in ${Date.now() - start} ms`)
          } catch (error) {
            if (isUnsupported(error)) {
              unfit.push(p)
              core.info(`${p}: using the normal cache, because ${error.message}`)
            } else core.warning(`${p} was not restored: ${error.message}`)
          }
        }),
      )
    }
  }

  // What is no volume may still be in the normal cache: files, patterns, and what a
  // job stored on a machine that has no volumes.
  const rest = paths.filter(p => !Object.hasOwn(volumes, p))
  let restKey
  if (rest.length > 0) {
    if (reusedRestKey !== undefined && rest.length === reusedRestLen) {
      restKey = reusedRestKey
    } else {
      restKey = await restoreNormal(rest.length < paths.length ? besideVolumes(rest) : rest, key, restoreKeys, lookupOnly)
    }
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

async function lookupNormal(paths, key, restoreKeys) {
  const cache = await import('./cache.js')
  if (!cache.isFeatureAvailable()) {
    return undefined
  }
  return cache.lookupCache(paths, key, restoreKeys)
}

async function restoreNormal(paths, key, restoreKeys, lookupOnly) {
  const cache = await import('./cache.js')
  if (!cache.isFeatureAvailable()) {
    core.warning('This runner has no cache')
    return undefined
  }
  return cache.restoreCache(paths, key, restoreKeys, {lookupOnly})
}
