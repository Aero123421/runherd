import * as core from '@actions/core'
import {lstatSync, writeFileSync} from 'node:fs'
import {besideVolumes, end, isAllowed, isSameKey, marker, size} from './common.js'
import {isUnsupported, saveVolume, toAbsolute, volumePaths} from './volumes.js'

// Nothing here is worth failing a job for that has done its work.
process.on('uncaughtException', error => core.warning(error.message))
save()
  .catch(error => core.warning(error.message))
  .finally(end)

async function save() {
  const state = core.getState('found')
  if (!state) return // The first step did not get that far.
  // The key and paths were computed before the job ran. Files they depend on may have changed since.
  const {key, paths: savedPaths, volumes, unfit, rest, restKey} = JSON.parse(state)
  const paths = Array.isArray(savedPaths) ? savedPaths : core.getMultilineInput('path', {required: true})
  const volumeHits = Object.assign(Object.create(null), volumes)

  // Every directory becomes a volume, also if the normal cache had it: that is faster next time.
  const done = new Set(Object.keys(volumeHits).filter(p => isSameKey(volumeHits[p], key)))
  const isDirectory = p => lstatSync(toAbsolute(p), {throwIfNoEntry: false})?.isDirectory()
  const fits = p => !done.has(p) && !unfit.includes(p) && isDirectory(p)
  const directories = isAllowed('write') ? volumePaths(paths).filter(fits) : []
  await Promise.all(
    directories.map(async p => {
      const start = Date.now()
      try {
        const answer = await saveVolume(p, key)
        const took = ((Date.now() - start) / 1000).toFixed(1)
        if (answer.saved) {
          core.info(`${p}: saved ${size(answer.size)} in ${took} s with key: ${key}`)
          done.add(p)
        } else {
          core.info(`${p} was not saved: ${answer.message}`)
          // Older guest helpers only reported the conflict in their message.
          if (answer.already_exists || /already exists|exists already|entry exists|with this key already|saved already|is saving this key/i.test(answer.message || '')) {
            done.add(p)
          }
        }
      } catch (error) {
        if (isUnsupported(error)) return
        core.warning(`${p} was not saved: ${error.message}`)
      }
    }),
  )

  let normal = paths.filter(p => !done.has(p))
  const sameRest =
    Array.isArray(savedPaths) &&
    Array.isArray(rest) &&
    normal.length === rest.length &&
    normal.every((p, i) => p === rest[i])
  if (normal.length === 0 || (isSameKey(restKey, key) && sameRest)) {
    if (!directories.some(p => done.has(p))) core.info(`Cache hit occurred on the primary key ${key}, not saving cache.`)
    return
  }
  if (normal.length < paths.length) {
    normal = besideVolumes(normal)
    writeFileSync(marker(), '')
  }
  const cache = await import('./cache.js')
  if (!cache.isFeatureAvailable()) return
  // It says itself why it does not save something.
  if ((await cache.saveCache(normal, key)) !== -1) core.info(`Cache saved with key: ${key}`)
}
