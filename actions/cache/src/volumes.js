import {createHash} from 'node:crypto'
import {lstatSync, opendirSync, realpathSync} from 'node:fs'
import http from 'node:http'
import os from 'node:os'
import path from 'node:path'

// A volume is a directory that Runherd stores as the image of a file system. The
// helper in the VM, whose address is in RUNHERD_URL, mounts it instead of
// unpacking it.

// Matches internal/cache/cache.go maxVolumes (QEMU hotplug port limit).
export const MAX_VOLUMES = 12
// Longer than the guest helper's 10-minute ResponseHeaderTimeout so legitimate
// large transfers finish, while stalled helpers never hang the job forever.
export const VOLUME_TIMEOUT_MS = 15 * 60_000
export const LOOKUP_TIMEOUT_MS = 60_000

const workspace = () => process.env.GITHUB_WORKSPACE || process.cwd()

// Returns what a path in the workflow means.
export function toAbsolute(p) {
  if (p === '~' || p.startsWith('~/')) p = os.homedir() + p.slice(1)
  return path.resolve(workspace(), p)
}

function isGlobPattern(p) {
  return /[*?[\]{}\\#]/.test(p)
}

const MAX_BRACE_EXPANSIONS = 256

function expandBraces(pattern, max = MAX_BRACE_EXPANSIONS) {
  const results = []
  const work = [pattern]
  while (work.length > 0) {
    const cur = work.pop()
    let open = -1
    let close = -1
    let depth = 0
    let commas = []
    let escaped = false
    for (let i = 0; i < cur.length; i++) {
      const ch = cur[i]
      if (escaped) {
        escaped = false
        continue
      }
      if (ch === '\\') {
        escaped = true
        continue
      }
      if (ch === '{') {
        if (depth === 0) {
          open = i
          commas = []
        }
        depth++
      } else if (ch === '}') {
        if (depth === 0) return null
        depth--
        if (depth === 0) {
          close = i
          break
        }
      } else if (ch === ',' && depth === 1) {
        commas.push(i)
      }
    }
    if (depth !== 0) return null
    if (open === -1) {
      results.push(cur)
      if (results.length > max) return null
      continue
    }
    if (commas.length === 0) {
      work.push(
        cur.slice(0, open) +
          '\\' +
          cur[open] +
          cur.slice(open + 1, close) +
          '\\' +
          cur[close] +
          cur.slice(close + 1),
      )
      continue
    }
    const prefix = cur.slice(0, open)
    const suffix = cur.slice(close + 1)
    const cuts = [open, ...commas, close]
    if (results.length + work.length + (cuts.length - 1) > max) return null
    for (let k = cuts.length - 2; k >= 0; k--) {
      const part = cur.slice(cuts[k] + 1, cuts[k + 1])
      work.push(prefix + part + suffix)
    }
  }
  return results
}

function segmentToRegex(seg) {
  let re = '^'
  for (let i = 0; i < seg.length; i++) {
    const ch = seg[i]
    if (ch === '\\' && i + 1 < seg.length) {
      re += seg[++i].replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
    } else if (ch === '*') {
      re += '[^/]*'
    } else if (ch === '?') {
      re += '[^/]'
    } else if (ch === '[') {
      let j = i + 1
      let body = ''
      if (j < seg.length && (seg[j] === '!' || seg[j] === '^')) {
        body += '^'
        j++
      }
      if (j < seg.length && seg[j] === ']') {
        body += '\\]'
        j++
      }
      while (j < seg.length && seg[j] !== ']') {
        const c = seg[j++]
        body += c === '\\' && j < seg.length ? '\\' + seg[j++] : c
      }
      if (j < seg.length && seg[j] === ']') {
        re += `[${body}]`
        i = j
      } else {
        re += '\\['
      }
    } else {
      re += ch.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
    }
  }
  return new RegExp(re + '$')
}

function singleGlobOverlaps(plainAbs, globPattern) {
  const globAbs = toAbsolute(globPattern)
  const plainParsed = path.parse(plainAbs)
  const globParsed = path.parse(globAbs)
  if (plainParsed.root !== globParsed.root) return false
  const plainSegs = plainAbs.slice(plainParsed.root.length).split(path.sep).filter(Boolean)
  const globSegs = globAbs.slice(globParsed.root.length).split(path.sep).filter(Boolean)
  const max = Math.max(plainSegs.length, globSegs.length)
  for (let i = 0; i < max; i++) {
    if (i >= globSegs.length || i >= plainSegs.length) return true
    if (globSegs[i] === '**') return true
    if (!segmentToRegex(globSegs[i]).test(plainSegs[i])) return false
  }
  return true
}

// Checks whether a glob pattern can overlap a plain path (matching it, an
// ancestor of it, or a descendant inside it).
function globOverlaps(plainAbs, globPattern) {
  if (!/[{}]/.test(globPattern)) return singleGlobOverlaps(plainAbs, globPattern)
  const expanded = expandBraces(globPattern)
  if (!expanded) return true // fail closed on malformed or overflowing braces
  return expanded.some(pat => singleGlobOverlaps(plainAbs, pat))
}

// Checks that p resolves strictly inside the real workspace directory and that
// neither p nor any component between the real workspace and p is a symlink.
export function volumeWorkspaceProblem(p) {
  const ws = path.resolve(workspace())
  let realWs
  try {
    realWs = realpathSync(ws)
  } catch {
    return 'workspace does not exist'
  }
  const abs = toAbsolute(p)
  const rel = path.relative(ws, abs)
  if (rel === '' || rel === '..' || rel.startsWith('..' + path.sep) || path.isAbsolute(rel)) {
    return 'it is outside the workspace'
  }
  let cur = realWs
  for (const seg of rel.split(path.sep).filter(Boolean)) {
    cur = path.join(cur, seg)
    let st
    try {
      st = lstatSync(cur, {throwIfNoEntry: false})
    } catch {
      return 'it could not be inspected safely'
    }
    if (!st) break
    if (st.isSymbolicLink()) return 'it or a parent directory is a symlink'
  }
  return null
}

// Classifies workflow paths into eligible volume paths (bounded deterministically
// to MAX_VOLUMES) and plain paths skipped with an explanation.
export function classifyVolumePaths(paths, {restoring = false} = {}) {
  if (!process.env.RUNHERD_URL || paths.some(p => p.startsWith('!'))) {
    return {volumes: [], skipped: []}
  }
  const plain = paths.filter(p => !isGlobPattern(p))
  const globs = paths.filter(p => isGlobPattern(p) && !p.trim().startsWith('#'))
  const inside = (p, q) => toAbsolute(p).startsWith(toAbsolute(q) + path.sep)
  const absCounts = new Map()
  for (const p of plain) {
    const abs = toAbsolute(p)
    absCounts.set(abs, (absCounts.get(abs) || 0) + 1)
  }

  const volumes = []
  const skipped = []
  for (const p of plain) {
    const abs = toAbsolute(p)
    if ((absCounts.get(abs) || 0) > 1) {
      continue
    }
    if (plain.some(q => q !== p && (inside(p, q) || inside(q, p)))) {
      continue
    }
    if (globs.some(g => globOverlaps(abs, g))) {
      skipped.push({path: p, reason: 'it overlaps a pattern in path'})
      continue
    }
    const problem = volumeWorkspaceProblem(p)
    if (problem) {
      skipped.push({path: p, reason: problem})
      continue
    }
    // A metadata miss won't reach the guest's mount checks. Remember paths
    // needing a merge now so that the post step saves a normal archive too.
    if (restoring) {
      const reason = restoreTargetProblem(abs)
      if (reason) {
        skipped.push({path: p, reason})
        continue
      }
    }
    if (volumes.length >= MAX_VOLUMES) {
      skipped.push({path: p, reason: `at most ${MAX_VOLUMES} volumes are supported per job`})
      continue
    }
    volumes.push(p)
  }
  return {volumes, skipped}
}

function restoreTargetProblem(abs) {
  try {
    const st = lstatSync(abs, {throwIfNoEntry: false})
    if (!st) return
    if (!st.isDirectory()) return `${abs} is not a directory`
    const dir = opendirSync(abs)
    try {
      if (dir.readSync()) return `${abs} exists and is not empty`
    } finally {
      dir.closeSync()
    }
  } catch {
    return 'it could not be inspected safely'
  }
}

// Returns those of the paths that could be volumes: plain ones under the actual
// workspace with no symlinks and no overlap with other paths or patterns,
// deterministically capped at MAX_VOLUMES.
export function volumePaths(paths) {
  return classifyVolumePaths(paths).volumes
}

export const restoreVolume = (p, key, restoreKeys, lookupOnly, timeoutMs) =>
  call('restore', p, {key, restore_keys: restoreKeys, lookup_only: lookupOnly}, timeoutMs ?? (lookupOnly ? LOOKUP_TIMEOUT_MS : VOLUME_TIMEOUT_MS))

export const saveVolume = (p, key, timeoutMs) => call('save', p, {key}, timeoutMs ?? VOLUME_TIMEOUT_MS)

function call(what, p, fields, timeoutMs) {
  // Files keep the numbers of their owners, so users with other numbers get volumes of their own.
  const version = ['erofs', p, process.platform, process.arch, process.getuid?.()].join('|')
  const body = JSON.stringify({
    ...fields,
    workspace: workspace(),
    path: toAbsolute(p),
    version: createHash('sha256').update(version).digest('hex'),
  })
  return new Promise((resolve, reject) => {
    let settled = false
    const fail = error => {
      if (settled) return
      settled = true
      clearTimeout(timer)
      reject(error)
    }
    const succeed = value => {
      if (settled) return
      settled = true
      clearTimeout(timer)
      resolve(value)
    }
    const request = http.request(`${process.env.RUNHERD_URL}/_runherd/volumes/${what}`, {
      method: 'POST',
      headers: {'Content-Type': 'application/json', Authorization: `Bearer ${process.env.ACTIONS_RUNTIME_TOKEN}`},
    })
    const timer = setTimeout(() => {
      request.destroy(new Error(`the helper of this VM did not finish within ${Math.ceil(timeoutMs / 1000)} s`))
    }, timeoutMs)
    timer.unref?.()
    request.on('error', fail)
    request.on('response', async response => {
      try {
        const answer = JSON.parse(Buffer.concat(await response.toArray()).toString())
        if (response.statusCode === 200) return succeed(answer)
        fail(Object.assign(new Error(answer.message), {code: answer.code}))
      } catch {
        fail(new Error(`the helper of this VM gave an answer that makes no sense (status ${response.statusCode})`))
      }
    })
    request.end(body)
  })
}

// Whether a failed call means that this path or machine needs the normal cache.
export const isUnsupported = error => error.code === 'unsupported'
