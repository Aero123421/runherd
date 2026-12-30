import {createHash} from 'node:crypto'
import http from 'node:http'
import os from 'node:os'
import path from 'node:path'

// A volume is a directory that Runherd stores as the image of a file system. The
// helper in the VM, whose address is in RUNHERD_URL, mounts it instead of
// unpacking it.

const workspace = () => process.env.GITHUB_WORKSPACE || process.cwd()

// Returns what a path in the workflow means.
export function toAbsolute(p) {
  if (p === '~' || p.startsWith('~/')) p = os.homedir() + p.slice(1)
  return path.resolve(workspace(), p)
}

// Returns those of the paths that could be volumes: plain ones, in which no
// other path has a say.
export function volumePaths(paths) {
  if (!process.env.RUNHERD_URL || paths.some(p => p.startsWith('!'))) return []
  const plain = paths.filter(p => !/[*?[\]\\#]/.test(p))
  const inside = (p, q) => toAbsolute(p).startsWith(toAbsolute(q) + path.sep)
  return plain.filter(p => !paths.some(q => inside(p, q) || inside(q, p)))
}

export const restoreVolume = (p, key, restoreKeys, lookupOnly) =>
  call('restore', p, {key, restore_keys: restoreKeys, lookup_only: lookupOnly})

export const saveVolume = (p, key) => call('save', p, {key})

function call(what, p, fields) {
  // Files keep the numbers of their owners, so users with other numbers get volumes of their own.
  const version = ['erofs', p, process.platform, process.arch, process.getuid?.()].join('|')
  const body = JSON.stringify({
    ...fields,
    workspace: workspace(),
    path: toAbsolute(p),
    version: createHash('sha256').update(version).digest('hex'),
  })
  // Not with fetch, which gives up after five minutes. Large directories may take longer.
  return new Promise((resolve, reject) => {
    const request = http.request(`${process.env.RUNHERD_URL}/_runherd/volumes/${what}`, {
      method: 'POST',
      headers: {'Content-Type': 'application/json', Authorization: `Bearer ${process.env.ACTIONS_RUNTIME_TOKEN}`},
    })
    request.on('error', reject)
    request.on('response', async response => {
      try {
        const answer = JSON.parse(Buffer.concat(await response.toArray()).toString())
        if (response.statusCode === 200) return resolve(answer)
        reject(Object.assign(new Error(answer.message), {code: answer.code}))
      } catch {
        reject(new Error(`the helper of this VM gave an answer that makes no sense (status ${response.statusCode})`))
      }
    })
    request.end(body)
  })
}

// Whether a failed call means that this path or machine needs the normal cache.
export const isUnsupported = error => error.code === 'unsupported'
