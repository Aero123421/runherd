import * as core from '@actions/core'
import path from 'node:path'

export const readInputs = () => ({
  key: core.getInput('key', {required: true}),
  restoreKeys: core.getMultilineInput('restore-keys'),
  paths: core.getMultilineInput('path', {required: true}),
})

export const isTrue = name => core.getInput(name).toLowerCase() === 'true'

// Runherd's database compares cache keys byte-for-byte (COLLATE "C" / SQLite
// BINARY), whereas GitHub's hosted cache treats keys case-insensitively.
export const isSameKey = (a, b) => {
  if (typeof a !== 'string' || typeof b !== 'string') return false
  if (process.env.RUNHERD_URL) return a === b
  return a.localeCompare(b, undefined, {sensitivity: 'accent'}) === 0
}

// The runner says so when a job may not read or not write the cache.
export function isAllowed(what) {
  const mode = (process.env.ACTIONS_CACHE_MODE || '').trim().toLowerCase()
  const modes = {none: [], read: ['read'], write: ['read', 'write'], 'write-only': ['write']}
  return modes[mode]?.includes(what) ?? true
}

// If some paths are volumes, the others are stored in the normal cache together with
// this file. Even if none of them exists there is something to store then, and a
// later job learns that nothing is missing.
export const marker = () => path.join(process.env.RUNNER_TEMP, 'runherd-cache')
export const besideVolumes = paths => [...paths, marker()]

export const size = bytes => (bytes < 1e6 ? `${Math.ceil(bytes / 1e3)} kB` : `${(bytes / 1e6).toFixed(bytes < 1e7 ? 1 : 0)} MB`)

// Ends the action. Connections that are still open would keep the process alive, but
// what it has written has to get out first, which takes a moment on Windows.
export const end = () => process.stdout.write('', () => process.exit())
