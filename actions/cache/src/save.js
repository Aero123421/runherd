import * as core from '@actions/core'
import {statSync, writeFileSync} from 'node:fs'
import {besideVolumes, end, isAllowed, isSameKey, marker, readInputs, size} from './common.js'
import {isUnsupported, saveVolume, toAbsolute, volumePaths} from './volumes.js'

// Nothing here is worth failing a job for that has done its work.
process.on('uncaughtException', error => core.warning(error.message))
save()
  .catch(error => core.warning(error.message))
  .finally(end)

async function save() {
  const state = core.getState('found')
  if (!state) return // The first step did not get that far.
  // The key was computed before the job ran. Files it depends on may have changed since.
  const {key, volumes, unfit, rest, restKey} = JSON.parse(state)
  const {paths} = readInputs()

  // Every directory becomes a volume, also if the normal cache had it: that is faster next time.
  const done = new Set(Object.keys(volumes).filter(p => isSameKey(volumes[p], key)))
  const isDirectory = p => statSync(toAbsolute(p), {throwIfNoEntry: false})?.isDirectory()
  const fits = p => !done.has(p) && !unfit.includes(p) && isDirectory(p)
  const directories = isAllowed('write') ? volumePaths(paths).filter(fits) : []
  await Promise.all(
    directories.map(async p => {
      const start = Date.now()
      try {
        const answer = await saveVolume(p, key)
        const took = ((Date.now() - start) / 1000).toFixed(1)
        core.info(answer.saved ? `${p}: saved ${size(answer.size)} in ${took} s with key: ${key}` : `${p} was not saved: ${answer.message}`)
      } catch (error) {
        if (isUnsupported(error)) return
        core.warning(`${p} was not saved: ${error.message}`)
      }
      done.add(p)
    }),
  )

  let normal = paths.filter(p => !done.has(p))
  if (normal.length === 0 || (isSameKey(restKey, key) && normal.length === rest.length)) {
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
