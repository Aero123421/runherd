import * as core from '@actions/core'
import * as io from '@actions/io'
import {AsyncLocalStorage} from 'node:async_hooks'
import {spawn} from 'node:child_process'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import zlib from 'node:zlib'

// Keep in sync with @actions/cache constants.
const CompressionMethod = {
  Gzip: 'gzip',
  ZstdWithoutLong: 'zstd-without-long',
  Zstd: 'zstd',
}
const ManifestFilename = 'manifest.txt'
const TarFilename = 'cache.tar'
const SystemTarPathOnWindows = 'C:\\Windows\\System32\\tar.exe'
const GnuTarPathOnWindows = 'C:\\Program Files\\Git\\usr\\bin\\tar.exe'
const MAX_META_BYTES = 16 * 1024 * 1024
const MAX_SYMLINK_DEPTH = 40
const MAX_BRACE_EXPANSIONS = 256
export const DEFAULT_EXTRACTION_LIMITS = Object.freeze({
  maxExtractedBytes: 16 * 1024 * 1024 * 1024, // 16 GiB of regular file data
  maxStreamBytes: 17 * 1024 * 1024 * 1024, // 17 GiB total decompressed stream
  maxEntries: 500_000,
  maxCompressionRatio: 100,
  minRatioCheckBytes: 64 * 1024 * 1024, // apply ratio cap after 64 MiB
})
const O_NOFOLLOW = fs.constants.O_NOFOLLOW ?? 0
const IS_WINDOWS = process.platform === 'win32'

function resolveExtractionLimits(overrides) {
  if (!overrides) return DEFAULT_EXTRACTION_LIMITS
  const limits = {...DEFAULT_EXTRACTION_LIMITS}
  for (const key of Object.keys(DEFAULT_EXTRACTION_LIMITS)) {
    if (overrides[key] === undefined) continue
    const v = overrides[key]
    if (!Number.isSafeInteger(v) || v <= 0) {
      throw new Error(`Invalid archive extraction limit ${key}: ${v}`)
    }
    limits[key] = v
  }
  return limits
}

// Rejects ambiguous Windows/NTFS path forms before any lexical normalization:
// UNC/device prefixes (//, \\?\), drive-relative paths (C:foo, C:), NTFS ADS
// separators (:), and segments ending in dots or whitespace (e.g. ".. ", ".. .",
// "foo.", "foo ") which Win32 silently strips.
function validateWindowsPath(slashPath, rawLabel, kind) {
  if (slashPath.startsWith('//')) {
    throw new Error(`${kind} uses unsupported UNC or device path on Windows: ${rawLabel}`)
  }
  let rest = slashPath
  if (/^[A-Za-z]:/.test(slashPath)) {
    if (!/^[A-Za-z]:\//.test(slashPath)) {
      throw new Error(`${kind} uses ambiguous drive-relative path on Windows: ${rawLabel}`)
    }
    rest = slashPath.slice(2)
  }
  for (const seg of rest.split('/')) {
    if (!seg || seg === '.' || seg === '..') continue
    if (seg.includes(':')) {
      throw new Error(`${kind} contains NTFS alternate data stream separator on Windows: ${rawLabel}`)
    }
    if (/[.\s]$/.test(seg)) {
      throw new Error(`${kind} contains trailing dot or whitespace segment on Windows: ${rawLabel}`)
    }
  }
}

function normCase(p) {
  return IS_WINDOWS ? p.toLowerCase() : p
}

function entryKey(rootIndex, rel) {
  return `${rootIndex}\0${normCase(rel)}`
}

// Declared cache paths for the active restoreCache call, so extractTar only
// restores archive members into explicitly declared locations.
const restorePathsStore = new AsyncLocalStorage()

export function withRestorePaths(paths, fn) {
  return restorePathsStore.run(Array.isArray(paths) ? paths.slice() : undefined, fn)
}

function getWorkingDirectory() {
  return path.resolve(process.env.GITHUB_WORKSPACE || process.cwd())
}

function getCacheFileName(compressionMethod) {
  return compressionMethod === CompressionMethod.Gzip ? 'cache.tgz' : 'cache.tzst'
}

function resolveMarkerPath() {
  return process.env.RUNNER_TEMP ? path.resolve(process.env.RUNNER_TEMP, 'runherd-cache') : ''
}

function isFilesystemRoot(p) {
  const resolved = path.resolve(p)
  return normCase(resolved) === normCase(path.parse(resolved).root)
}

// Resolves symlinks on the deepest existing ancestor of p and appends the
// non-existing tail segments.
function resolveRealPath(p) {
  const target = path.resolve(p)
  const tail = []
  let current = target
  while (true) {
    try {
      const real = fs.realpathSync(current)
      return tail.length > 0 ? path.join(real, ...tail.reverse()) : real
    } catch (error) {
      if (error?.code !== 'ENOENT' && error?.code !== 'ENOTDIR') {
        return target
      }
      const parent = path.dirname(current)
      if (parent === current) return target
      tail.push(path.basename(current))
      current = parent
    }
  }
}

function isInsideOrEqual(candidate, base) {
  const c = normCase(candidate)
  const b = normCase(base)
  if (c === b) return true
  const baseWithSep = b.endsWith(path.sep) ? b : b + path.sep
  return c.startsWith(baseWithSep)
}

function relativeIfInside(candidate, base) {
  if (!isInsideOrEqual(candidate, base)) return null
  if (normCase(candidate) === normCase(base)) return ''
  return candidate.slice(base.endsWith(path.sep) ? base.length : base.length + 1)
}

function expandHome(p, home) {
  if (p === '~') return home
  if (p.startsWith('~/') || (IS_WINDOWS && p.startsWith('~\\'))) {
    return path.join(home, p.slice(2))
  }
  return p
}

function hasGlobMeta(p) {
  return /[*?[\]{}]/.test(p)
}

// Splits a glob pattern into its longest non-glob directory prefix and the
// remaining relative glob pattern (using '/' separators).
function splitGlobPrefix(absPattern) {
  const parsed = path.parse(absPattern)
  const rest = absPattern.slice(parsed.root.length)
  const segments = rest.split(/[\\/]+/).filter(Boolean)
  let i = 0
  while (i < segments.length && !hasGlobMeta(segments[i])) {
    i++
  }
  const prefix = i === 0 ? parsed.root : path.join(parsed.root, ...segments.slice(0, i))
  const pattern = segments.slice(i).join('/')
  return {prefix, pattern}
}

function globSegmentToRegex(seg) {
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
        if (c === '\\' && j < seg.length) {
          body += '\\' + seg[j++]
        } else {
          body += c
        }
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
  return new RegExp(re + '$', IS_WINDOWS ? 'i' : '')
}

// Checks whether a relative POSIX path matches a glob pattern or is a
// descendant of a directory matched by the glob pattern (e.g., pattern "dat?"
// matches "data" and "data/file").
function matchGlobSegments(pathSegs, patSegs, pi, gi) {
  if (gi === patSegs.length) return true // exact match or descendant of matched dir
  if (patSegs[gi] === '**') {
    if (matchGlobSegments(pathSegs, patSegs, pi, gi + 1)) return true
    if (pi < pathSegs.length) return matchGlobSegments(pathSegs, patSegs, pi + 1, gi)
    return false
  }
  if (pi === pathSegs.length) return false
  if (!globSegmentToRegex(patSegs[gi]).test(pathSegs[pi])) return false
  return matchGlobSegments(pathSegs, patSegs, pi + 1, gi + 1)
}

function hasDotDotSegment(pattern) {
  return pattern.split(/[\\/]/).includes('..')
}

// Expands balanced brace expressions containing top-level commas (e.g.
// "dist/{cjs,esm}/*.js") with a strict expansion cap. Returns null on
// unbalanced braces, expansion overflow, or any ".." segment.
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
      if (hasDotDotSegment(cur)) return null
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

// Classifies how relPath matches a glob pattern:
// - 'match': exact match or descendant of a matched directory
// - 'ancestor': directory entry that may be an ancestor of a future match
// - null: no match
// Only directory entries may satisfy 'ancestor'; non-directory entries must
// actually match an expanded pattern.
function classifyGlobMatch(relPath, pattern, {isDir = false} = {}) {
  if (!pattern) return 'match'
  const expanded = expandBraces(pattern)
  if (!expanded) return null
  if (relPath === '') return isDir ? 'match' : null
  const pathSegs = relPath.split(path.sep).filter(Boolean)
  const patSegLists = expanded.map(p => p.split('/').filter(Boolean))
  if (patSegLists.some(ps => ps.length === 0 || matchGlobSegments(pathSegs, ps, 0, 0))) {
    return 'match'
  }
  if (isDir && patSegLists.some(ps => isPossibleGlobAncestor(pathSegs, ps, 0, 0))) {
    return 'ancestor'
  }
  return null
}

function matchGlobExactOrDescendant(relPath, pattern) {
  if (!pattern) return true
  if (/[{}]/.test(pattern)) return false
  if (relPath === '') return false
  return classifyGlobMatch(relPath, pattern, {isDir: false}) === 'match'
}

function isPossibleGlobAncestor(pathSegs, patSegs, pi, gi) {
  if (pi === pathSegs.length) return true
  if (gi === patSegs.length) return true
  if (patSegs[gi] === '**') return true
  if (!globSegmentToRegex(patSegs[gi]).test(pathSegs[pi])) return false
  return isPossibleGlobAncestor(pathSegs, patSegs, pi + 1, gi + 1)
}

function resolveRootExternal(logical, real, ws, realWs, isAbsInput, raw) {
  if (isAbsInput) {
    const external = !isInsideOrEqual(logical, ws) && !isInsideOrEqual(real, realWs)
    if (!external && !isInsideOrEqual(real, realWs)) {
      throw new Error(`Declared cache path escapes workspace via symlink: ${raw}`)
    }
    return external
  }
  if (!isInsideOrEqual(logical, ws)) {
    const relFromWs = path.relative(ws, logical)
    const expectedReal = path.resolve(realWs, relFromWs)
    if (normCase(real) !== normCase(expectedReal) && !isInsideOrEqual(real, realWs)) {
      throw new Error(`Declared cache path escapes workspace via symlink: ${raw}`)
    }
    return !isInsideOrEqual(real, realWs)
  }
  if (!isInsideOrEqual(real, realWs)) {
    throw new Error(`Declared cache path escapes workspace via symlink: ${raw}`)
  }
  return false
}

function isPatternAllStarStar(pattern) {
  if (!pattern) return true
  const expanded = expandBraces(pattern)
  if (!expanded) return true // fail closed
  return expanded.some(p => {
    const segs = p.split('/').filter(Boolean)
    return segs.length === 0 || segs.every(s => s === '**')
  })
}

function isPathExcluded(candidate, exclusions, {isDir = false} = {}) {
  if (!exclusions || exclusions.length === 0) return false
  for (const excl of exclusions) {
    const rel = relativeIfInside(candidate, excl.logical) ?? relativeIfInside(candidate, excl.real)
    if (rel === null) continue
    if (rel.split(path.sep).includes('..')) continue
    if (!excl.pattern) return true
    if (rel === '') {
      if (isDir && isPatternAllStarStar(excl.pattern)) return true
      continue
    }
    if (classifyGlobMatch(rel, excl.pattern, {isDir: false}) === 'match') {
      return true
    }
  }
  return false
}

function isMatchExcluded(match, exclusions, {isDir = false} = {}) {
  if (!exclusions || exclusions.length === 0) return false
  if (match.root.kind === 'file' || match.rel === '') {
    return (
      isPathExcluded(match.root.logical, exclusions, {isDir}) ||
      isPathExcluded(match.root.real, exclusions, {isDir})
    )
  }
  return (
    isPathExcluded(path.join(match.root.logical, match.rel), exclusions, {isDir}) ||
    isPathExcluded(path.join(match.root.real, match.rel), exclusions, {isDir})
  )
}

export function buildAllowedRoots(declaredPaths, opts = {}) {
  const ws = path.resolve(opts.workspace || getWorkingDirectory())
  const realWs = resolveRealPath(ws)
  const home = path.resolve(opts.home || os.homedir())
  const realHome = resolveRealPath(home)
  const markerPath = opts.marker !== undefined ? opts.marker : resolveMarkerPath()
  const realMarker = markerPath ? resolveRealPath(markerPath) : ''

  if (!declaredPaths || declaredPaths.length === 0) {
    return {
      ws,
      realWs,
      roots: [{kind: 'subtree', logical: ws, real: realWs, external: false, isMarker: false, homeRel: null, pattern: ''}],
      exclusions: [],
    }
  }

  const roots = []
  const exclusions = []
  for (const rawInput of declaredPaths) {
    const raw = String(rawInput ?? '').trim()
    if (!raw || raw.startsWith('#')) continue

    if (raw.startsWith('!')) {
      const exclRaw = raw.slice(1).trim()
      if (!exclRaw) continue
      const expanded = expandHome(exclRaw, home)
      const resolved = path.resolve(ws, expanded)
      if (hasGlobMeta(expanded)) {
        const {prefix, pattern} = splitGlobPrefix(resolved)
        if (!expandBraces(pattern)) {
          throw new Error(`Unsafe or unsupported cache exclusion pattern: ${raw}`)
        }
        exclusions.push({logical: prefix, real: resolveRealPath(prefix), pattern})
      } else {
        exclusions.push({logical: resolved, real: resolveRealPath(resolved), pattern: ''})
      }
      continue
    }

    const isTilde = raw === '~' || raw.startsWith('~/') || (IS_WINDOWS && raw.startsWith('~\\'))
    const expanded = expandHome(raw, home)
    const isAbsInput = path.isAbsolute(raw) || isTilde
    const resolved = path.resolve(ws, expanded)

    if (hasGlobMeta(expanded)) {
      const {prefix, pattern} = splitGlobPrefix(resolved)
      const realPrefix = resolveRealPath(prefix)
      if (isFilesystemRoot(prefix) || isFilesystemRoot(realPrefix)) {
        throw new Error(`Unsafe cache path root: ${raw}`)
      }
      const external = resolveRootExternal(prefix, realPrefix, ws, realWs, isAbsInput, raw)
      const homeRel = isTilde ? relativeIfInside(realPrefix, realHome) : null
      roots.push({kind: 'subtree', logical: prefix, real: realPrefix, external, isMarker: false, homeRel, pattern})
      continue
    }

    const real = resolveRealPath(resolved)
    if (isFilesystemRoot(resolved) || isFilesystemRoot(real)) {
      throw new Error(`Unsafe cache path root: ${raw}`)
    }
    const isMarker = Boolean(
      markerPath && (normCase(resolved) === normCase(markerPath) || normCase(real) === normCase(realMarker)),
    )
    const external = isMarker ? true : resolveRootExternal(resolved, real, ws, realWs, isAbsInput, raw)
    const homeRel = isTilde && !isMarker ? relativeIfInside(real, realHome) : null
    roots.push({
      kind: isMarker ? 'file' : 'subtree',
      logical: resolved,
      real,
      external,
      isMarker,
      homeRel,
      pattern: '',
    })
  }

  // Sort most specific roots first so exact matches win over broad prefixes.
  roots.sort((a, b) => {
    if (a.kind !== b.kind) return a.kind === 'file' ? -1 : 1
    return b.logical.length - a.logical.length
  })
  return {ws, realWs, roots, exclusions}
}

function normalizeArchiveName(rawName) {
  if (typeof rawName !== 'string' || rawName.length === 0) {
    throw new Error('Archive member has empty name')
  }
  if (rawName.includes('\0')) {
    throw new Error('Archive member name contains NUL byte')
  }
  // Normalize backslashes for traversal detection on every platform.
  const slash = rawName.replace(/\\/g, '/')
  if (IS_WINDOWS) {
    validateWindowsPath(slash, rawName, 'Archive member')
  } else if (/^[A-Za-z]:/.test(slash) || slash.startsWith('//')) {
    throw new Error(`Archive member uses unsupported drive or UNC path: ${rawName}`)
  }
  const isAbs = slash.startsWith('/') || (IS_WINDOWS && /^[A-Za-z]:\//.test(slash))
  let normalized = path.posix.normalize(slash)
  if (normalized === '.' || normalized === './') return {normalized: '.', isAbs: false}
  normalized = normalized.replace(/\/+$/, '')
  if (isAbs && IS_WINDOWS && /^[A-Za-z]:$/.test(normalized)) {
    normalized += '/'
  }
  return {normalized, isAbs}
}

function matchCandidateAgainstRoots(candidate, roots, {requireExternal = false, isDir = false} = {}) {
  let firstAncestor = null
  for (let i = 0; i < roots.length; i++) {
    const root = roots[i]
    if (requireExternal && !root.external) continue
    if (root.kind === 'file') {
      if (normCase(candidate) === normCase(root.logical) || normCase(candidate) === normCase(root.real)) {
        return {rootIndex: i, root, rel: path.basename(root.real), isRootSelf: true, ancestorOnly: false}
      }
      continue
    }
    const rel = relativeIfInside(candidate, root.logical) ?? relativeIfInside(candidate, root.real)
    if (rel === null) continue
    if (rel.split(path.sep).includes('..')) continue
    const globMatch = root.pattern ? classifyGlobMatch(rel, root.pattern, {isDir}) : 'match'
    if (!globMatch) continue
    const match = {rootIndex: i, root, rel, isRootSelf: rel === '', ancestorOnly: globMatch === 'ancestor'}
    if (!match.ancestorOnly) return match
    if (!firstAncestor) firstAncestor = match
  }
  return firstAncestor
}

// Extracts candidate home-relative segment slices from a normalized tail after
// leading ".." segments: the direct tail itself, or after standard home
// directory prefixes (home/<user>/..., Users/<user>/..., root/..., github/home/...).
function homeSuffixCandidates(tail) {
  const candidates = [tail]
  if (tail.length >= 2) {
    const t0 = normCase(tail[0])
    if (t0 === 'root') {
      candidates.push(tail.slice(1))
    }
    if (tail.length >= 3) {
      const t1 = normCase(tail[1])
      if (t0 === 'home' || t0 === normCase('Users')) {
        candidates.push(tail.slice(2))
      } else if (t0 === 'github' && t1 === 'home') {
        candidates.push(tail.slice(2))
      }
    }
  }
  return candidates
}

function matchHomeRelSuffix(tailPosix, roots, {isDir = false} = {}) {
  const tailCmp = normCase(tailPosix)
  let firstAncestor = null
  for (let i = 0; i < roots.length; i++) {
    const root = roots[i]
    if (!root.homeRel) continue
    const prefix = root.homeRel.replace(/\\/g, '/')
    const prefixCmp = normCase(prefix)
    if (tailCmp === prefixCmp || tailCmp.startsWith(prefixCmp + '/')) {
      const relPosix = tailCmp === prefixCmp ? '' : tailPosix.slice(prefix.length + 1)
      const rel = relPosix ? relPosix.split('/').join(path.sep) : ''
      const globMatch = root.pattern ? classifyGlobMatch(rel, root.pattern, {isDir}) : 'match'
      if (globMatch) {
        const match = {rootIndex: i, root, rel, isRootSelf: rel === '', ancestorOnly: globMatch === 'ancestor'}
        if (!match.ancestorOnly) return match
        if (!firstAncestor) firstAncestor = match
      }
    }
  }
  return firstAncestor
}

// Safely maps an archive member name to a declared destination root.
export function resolveArchiveMember(rawName, rootSet, {isDir = false, emptyFile = false} = {}) {
  const {ws, roots, exclusions} = rootSet
  const {normalized, isAbs} = normalizeArchiveName(rawName)
  const ensureAllowed = match => {
    if (isMatchExcluded(match, exclusions, {isDir})) {
      throw new Error(`Archive member matches excluded cache pattern: ${rawName}`)
    }
    return match
  }
  if (normalized === '.') {
    const match = matchCandidateAgainstRoots(ws, roots, {isDir})
    if (!match) throw new Error(`Archive member escapes declared cache paths: ${rawName}`)
    return ensureAllowed(match)
  }

  const candidate = path.resolve(ws, normalized)
  const direct = matchCandidateAgainstRoots(candidate, roots, {requireExternal: isAbs, isDir})
  if (direct) return ensureAllowed(direct)

  // A mixed volume/normal cache contains an empty sentinel saved under the
  // previous runner's temp directory. Only remap that regular file to the
  // explicitly requested marker. Never create its original parent directories.
  if (emptyFile && (isAbs || normalized.startsWith('../')) &&
      path.posix.basename(normalized) === 'runherd-cache') {
    const rootIndex = roots.findIndex(root => root.isMarker)
    if (rootIndex !== -1) {
      const root = roots[rootIndex]
      return ensureAllowed({rootIndex, root, rel: path.basename(root.real), isRootSelf: true, ancestorOnly: false})
    }
  }
  if (isAbs) throw new Error(`Archive member uses absolute path outside declared locations: ${rawName}`)

  // Safe cross-depth mapping for explicitly declared home (~/) roots: if the
  // archive member consists of leading ../ segments followed strictly by the
  // declared home-relative suffix (e.g. "../../../.npm/pkg" or
  // "../../home/runner/.npm/pkg" for "~/.npm") with no further ".." in the
  // suffix, map it inside that declared home root.
  const segs = normalized.split('/')
  let leadUp = 0
  while (leadUp < segs.length && segs[leadUp] === '..') leadUp++
  if (leadUp > 0) {
    const tail = segs.slice(leadUp)
    if (tail.length > 0 && !tail.includes('..') && !tail.includes('.')) {
      let firstHomeAncestor = null
      for (const suffix of homeSuffixCandidates(tail)) {
        const homeMatch = matchHomeRelSuffix(suffix.join('/'), roots, {isDir})
        if (!homeMatch) continue
        if (!homeMatch.ancestorOnly) return ensureAllowed(homeMatch)
        if (!firstHomeAncestor) firstHomeAncestor = homeMatch
      }
      if (firstHomeAncestor) return ensureAllowed(firstHomeAncestor)
    }
  }

  throw new Error(`Archive member escapes declared cache paths: ${rawName}`)
}

function parseOctalOrBase256(buf, start, end) {
  const first = buf[start]
  if ((first & 0x80) !== 0) {
    // GNU base-256 integer encoding.
    const neg = (first & 0x40) !== 0
    let value = BigInt(neg ? first | ~0x7f : first & 0x7f)
    for (let i = start + 1; i < end; i++) {
      value = (value << 8n) | BigInt(buf[i])
    }
    const num = Number(value)
    if (!Number.isSafeInteger(num)) {
      throw new Error('Archive numeric field exceeds safe integer range')
    }
    return num
  }
  const str = buf.subarray(start, end).toString('ascii').replace(/\0.*$/, '').trim()
  if (str === '') return 0
  if (!/^[0-7]+$/.test(str)) {
    throw new Error(`Invalid octal field in tar header: ${JSON.stringify(str)}`)
  }
  const num = parseInt(str, 8)
  if (!Number.isSafeInteger(num)) {
    throw new Error('Archive numeric field exceeds safe integer range')
  }
  return num
}

function readCString(buf, start, end) {
  const slice = buf.subarray(start, end)
  const nul = slice.indexOf(0)
  return (nul === -1 ? slice : slice.subarray(0, nul)).toString('utf8')
}

function verifyHeaderChecksum(header) {
  const expected = parseOctalOrBase256(header, 148, 156)
  let unsigned = 0
  let signed = 0
  for (let i = 0; i < 512; i++) {
    const b = i >= 148 && i < 156 ? 0x20 : header[i]
    unsigned += b
    signed += b >= 128 ? b - 256 : b
  }
  if (expected !== unsigned && expected !== signed) {
    throw new Error('Invalid tar header checksum')
  }
}

function isAllZero(buf) {
  for (let i = 0; i < buf.length; i++) {
    if (buf[i] !== 0) return false
  }
  return true
}

function parsePaxRecords(buf) {
  const records = Object.create(null)
  let offset = 0
  while (offset < buf.length) {
    const space = buf.indexOf(0x20, offset)
    if (space === -1) throw new Error('Malformed PAX extended header')
    const lenStr = buf.subarray(offset, space).toString('ascii')
    const len = parseInt(lenStr, 10)
    if (!/^\d+$/.test(lenStr) || len <= space - offset + 1 || offset + len > buf.length) {
      throw new Error('Malformed PAX record length')
    }
    const end = offset + len
    if (buf[end - 1] !== 0x0a) throw new Error('PAX record missing trailing newline')
    const record = buf.subarray(space + 1, end - 1).toString('utf8')
    const eq = record.indexOf('=')
    if (eq === -1) throw new Error('PAX record missing "=" separator')
    records[record.slice(0, eq)] = record.slice(eq + 1)
    offset = end
  }
  return records
}

function ancestorKeys(rootIndex, rel) {
  const keys = []
  const parts = rel.split(path.sep).filter(Boolean)
  if (parts.length > 0) {
    keys.push(entryKey(rootIndex, ''))
  }
  for (let i = 1; i < parts.length; i++) {
    keys.push(entryKey(rootIndex, parts.slice(0, i).join(path.sep)))
  }
  return keys
}

function stagePathFor(stageDir, rootIndex, rel) {
  const base = path.join(stageDir, String(rootIndex))
  const full = rel ? path.join(base, rel) : base
  if (!isInsideOrEqual(full, base)) {
    throw new Error(`Staged path escapes staging directory: ${rel}`)
  }
  return full
}

function ensureNoParentConflict(entries, rootIndex, rel) {
  for (const key of ancestorKeys(rootIndex, rel)) {
    const existing = entries.get(key)
    if (existing && existing.type !== 'dir') {
      throw new Error(`Archive entry traverses non-directory entry: ${rel}`)
    }
  }
}

function hasDescendantEntry(dirSet, rootIndex, rel) {
  return dirSet.has(entryKey(rootIndex, rel))
}

function recordParentDirs(dirSet, rootIndex, rel) {
  for (const key of ancestorKeys(rootIndex, rel)) {
    dirSet.add(key)
  }
}

function validateLinks(entries, rootSet) {
  const {roots} = rootSet
  // Validate hardlinks: target must resolve to a regular file in the same root.
  for (const entry of entries.values()) {
    if (entry.type !== 'hardlink') continue
    const target = resolveArchiveMember(entry.linkname, rootSet)
    if (target.rootIndex !== entry.rootIndex) {
      throw new Error(`Archive hardlink crosses declared cache roots: ${entry.rel} -> ${entry.linkname}`)
    }
    const targetKey = entryKey(target.rootIndex, target.rel)
    const targetEntry = entries.get(targetKey)
    if (!targetEntry || targetEntry.type !== 'file') {
      throw new Error(`Archive hardlink target is not an archived regular file: ${entry.rel} -> ${entry.linkname}`)
    }
    entry.targetRel = targetEntry.rel
  }

  // Validate symlinks: every hop (up to MAX_SYMLINK_DEPTH) must remain inside
  // an explicitly declared cache root (cross-root targets must be relative,
  // unambiguous, non-workspace, non-marker, and free of pre-existing symlinks).
  for (const entry of entries.values()) {
    if (entry.type !== 'symlink') continue
    const root = roots[entry.rootIndex]
    if (root.kind === 'file') {
      throw new Error(`Archive symlink is not allowed for single-file cache target: ${entry.rel}`)
    }
    if (!entry.linkname || entry.linkname.includes('\0')) {
      throw new Error(`Archive symlink has invalid target: ${entry.rel}`)
    }
    checkSymlinkTarget(entry, entry.rootIndex, entries, rootSet, entry.rel, entry.linkname, 0)
  }
}

function findCrossRootTarget(resolved, currentRootIndex, rootSet) {
  const matches = []
  for (let i = 0; i < rootSet.roots.length; i++) {
    if (i === currentRootIndex) continue
    const root = rootSet.roots[i]
    if (root.isMarker || root.kind === 'file') continue
    if (isWorkspaceRoot(root, rootSet)) continue
    if (root.pattern && /[{}]/.test(root.pattern)) continue
    if (isPreExistingSymlinkAtRoot(root, rootSet)) continue
    const rel = relativeIfInside(resolved, root.logical) ?? relativeIfInside(resolved, root.real)
    if (rel === null) continue
    if (rel.split(path.sep).includes('..')) continue
    if (root.pattern && !matchGlobExactOrDescendant(rel, root.pattern)) continue
    matches.push({rootIndex: i, root, rel})
  }
  if (matches.length === 0) return null
  // Roots are sorted most-specific first; if multiple match, require the
  // best match to be inside every other match (otherwise ambiguous).
  const best = matches[0]
  for (let j = 1; j < matches.length; j++) {
    const other = matches[j]
    const nested =
      isInsideOrEqual(best.root.real, other.root.real) ||
      isInsideOrEqual(best.root.logical, other.root.logical)
    if (!nested) return null
  }
  return best
}

function isEligibleCrossRoot(root, currentRootIndex, rootIndex, rootSet) {
  if (rootIndex === currentRootIndex) return false
  if (root.isMarker || root.kind === 'file') return false
  if (isWorkspaceRoot(root, rootSet)) return false
  if (root.pattern && /[{}]/.test(root.pattern)) return false
  if (isPreExistingSymlinkAtRoot(root, rootSet)) return false
  return true
}

function findRootContainingPath(absPath, currentRootIndex, rootSet, {mustCrossRoot = false, allowCurrentRoot = true} = {}) {
  for (let i = 0; i < rootSet.roots.length; i++) {
    const root = rootSet.roots[i]
    if (i === currentRootIndex) {
      if (!allowCurrentRoot || mustCrossRoot) continue
    } else if (!isEligibleCrossRoot(root, currentRootIndex, i, rootSet)) {
      continue
    }
    const rel = relativeIfInside(absPath, root.logical) ?? relativeIfInside(absPath, root.real)
    if (rel === null || rel.split(path.sep).includes('..')) continue
    return {rootIndex: i, root, rel}
  }
  return null
}

function isStrictAncestorOfAllowedRoot(absPath, currentRootIndex, rootSet, {mustCrossRoot = false, allowCurrentRoot = true} = {}) {
  const cmp = normCase(absPath)
  for (let i = 0; i < rootSet.roots.length; i++) {
    const root = rootSet.roots[i]
    if (i === currentRootIndex) {
      if (!allowCurrentRoot || mustCrossRoot) continue
    } else if (!isEligibleCrossRoot(root, currentRootIndex, i, rootSet)) {
      continue
    }
    if (
      (isInsideOrEqual(root.logical, absPath) && normCase(root.logical) !== cmp) ||
      (isInsideOrEqual(root.real, absPath) && normCase(root.real) !== cmp)
    ) {
      return true
    }
  }
  return false
}

function findArchivedEntryAt(entries, rootSet, absPath, walkRootIndex, prefixRel) {
  const primary = entries.get(entryKey(walkRootIndex, prefixRel))
  if (primary) return {entry: primary, rootIndex: walkRootIndex, rel: prefixRel}
  for (let i = 0; i < rootSet.roots.length; i++) {
    if (i === walkRootIndex) continue
    const root = rootSet.roots[i]
    if (root.kind === 'file') continue
    const rel = relativeIfInside(absPath, root.logical) ?? relativeIfInside(absPath, root.real)
    if (rel === null || rel.split(path.sep).includes('..')) continue
    const entry = entries.get(entryKey(i, rel))
    if (entry) return {entry, rootIndex: i, rel}
  }
  return null
}

function checkSymlinkTarget(origin, currentRootIndex, entries, rootSet, currentRel, linkname, depth) {
  if (depth > MAX_SYMLINK_DEPTH) {
    throw new Error(`Archive symlink chain too deep: ${origin.rel}`)
  }
  const slashTarget = linkname.replace(/\\/g, '/')
  if (IS_WINDOWS) {
    validateWindowsPath(slashTarget, `${origin.rel} -> ${linkname}`, 'Archive symlink target')
  } else if (/^[A-Za-z]:/.test(slashTarget) || slashTarget.startsWith('//')) {
    throw new Error(`Archive symlink uses unsupported target: ${origin.rel} -> ${linkname}`)
  }
  const currentRoot = rootSet.roots[currentRootIndex]
  const isAbsTarget = slashTarget.startsWith('/') || (IS_WINDOWS && /^[A-Za-z]:\//.test(slashTarget))
  const mustCrossRoot = depth === 0 && origin.rel === ''
  const label = origin.rel || currentRoot.logical

  if (isAbsTarget && mustCrossRoot) {
    throw new Error(`Archive symlink escapes declared cache root: ${label} -> ${linkname}`)
  }

  let curPath
  let parts
  let walkRootIndex = -1
  let relParts = []
  let nonDirDepth = Infinity
  let descendedOutside = false

  if (isAbsTarget) {
    const parsed = path.parse(slashTarget.replace(/\//g, path.sep))
    curPath = parsed.root
    parts = slashTarget.slice(parsed.root.length).split('/').filter(s => s && s !== '.')
  } else {
    if (currentRel === '') {
      curPath = path.dirname(currentRoot.logical)
      walkRootIndex = -1
      relParts = []
    } else {
      const initDir = path.dirname(currentRel)
      relParts = initDir === '.' || initDir === '' ? [] : initDir.split(path.sep).filter(Boolean)
      curPath = relParts.length ? path.join(currentRoot.logical, ...relParts) : currentRoot.logical
      walkRootIndex = currentRootIndex
    }
    parts = slashTarget.split('/').filter(s => s && s !== '.')
  }

  const checkEnteredRootSymlink = (enteredRootIndex, remainderParts) => {
    const rootNext = entries.get(entryKey(enteredRootIndex, ''))
    if (rootNext && rootNext.type === 'symlink' && !(enteredRootIndex === currentRootIndex && currentRel === '')) {
      const remainder = remainderParts.join('/')
      const combined = remainder ? `${rootNext.linkname}/${remainder}` : rootNext.linkname
      checkSymlinkTarget(origin, enteredRootIndex, entries, rootSet, '', combined, depth + 1)
      return true
    }
    return false
  }

  const checkComponent = (componentPath, prefixRel, relDepth, remainderParts) => {
    const archived = findArchivedEntryAt(entries, rootSet, componentPath, walkRootIndex, prefixRel)
    if (archived && archived.entry.type === 'symlink') {
      const remainder = remainderParts.join('/')
      const combined = remainder ? `${archived.entry.linkname}/${remainder}` : archived.entry.linkname
      checkSymlinkTarget(origin, archived.rootIndex, entries, rootSet, archived.rel, combined, depth + 1)
      return true
    }
    if (archived && archived.entry.type !== 'dir') {
      // Archived regular file/hardlink replaces any prior entry before symlinks
      // are placed, so descendants cannot exist on disk after commit.
      nonDirDepth = Math.min(nonDirDepth, relDepth)
      return false
    }
    if (relDepth <= nonDirDepth) {
      const walkRoot = rootSet.roots[walkRootIndex]
      const diskPath = path.join(walkRoot.real, prefixRel)
      let st
      try {
        st = fs.lstatSync(diskPath, {throwIfNoEntry: false})
      } catch (error) {
        if (error?.code === 'ENOTDIR') {
          nonDirDepth = Math.min(nonDirDepth, relDepth - 1)
          return false
        }
        throw new Error(`Archive symlink target cannot be inspected safely: ${label} -> ${linkname}`)
      }
      if (!st) {
        nonDirDepth = relDepth
      } else if (st.isSymbolicLink()) {
        throw new Error(`Archive symlink traverses pre-existing symlink: ${label} -> ${linkname}`)
      } else if (!st.isDirectory()) {
        nonDirDepth = Math.min(nonDirDepth, relDepth)
      }
    }
    return false
  }

  // Walk the raw link target components left-to-right BEFORE any lexical ".."
  // collapse can discard an archived or pre-existing symlink component.
  for (let idx = 0; idx < parts.length; idx++) {
    const seg = parts[idx]
    if (seg === '..') {
      if (walkRootIndex === -1) {
        if (isAbsTarget || descendedOutside) {
          throw new Error(`Archive symlink escapes declared cache root: ${label} -> ${linkname}`)
        }
        const parent = path.dirname(curPath)
        if (parent === curPath) {
          throw new Error(`Archive symlink escapes declared cache root: ${label} -> ${linkname}`)
        }
        curPath = parent
        continue
      }
      if (relParts.length > 0) {
        relParts.pop()
        curPath = path.dirname(curPath)
        if (relParts.length < nonDirDepth) {
          nonDirDepth = Infinity
        }
        continue
      }
      if (isAbsTarget) {
        throw new Error(`Archive symlink escapes declared cache root: ${label} -> ${linkname}`)
      }
      walkRootIndex = -1
      nonDirDepth = Infinity
      curPath = path.dirname(curPath)
      continue
    }

    if (walkRootIndex === -1) {
      curPath = path.join(curPath, seg)
      const entered = isAbsTarget
        ? (() => {
            const rel = relativeIfInside(curPath, currentRoot.logical) ?? relativeIfInside(curPath, currentRoot.real)
            return rel !== null && !rel.split(path.sep).includes('..')
              ? {rootIndex: currentRootIndex, root: currentRoot, rel}
              : null
          })()
        : findRootContainingPath(curPath, currentRootIndex, rootSet, {mustCrossRoot})
      if (entered) {
        walkRootIndex = entered.rootIndex
        const enteredParts = entered.rel ? entered.rel.split(path.sep).filter(Boolean) : []
        const restParts = parts.slice(idx + 1)
        relParts = []
        nonDirDepth = Infinity
        if (checkEnteredRootSymlink(walkRootIndex, [...enteredParts, ...restParts])) {
          return
        }
        const enteredBase = isInsideOrEqual(curPath, entered.root.real) && !isInsideOrEqual(curPath, entered.root.logical)
          ? entered.root.real
          : entered.root.logical
        for (let j = 0; j < enteredParts.length; j++) {
          relParts.push(enteredParts[j])
          const prefixRel = relParts.join(path.sep)
          const componentPath = path.join(enteredBase, prefixRel)
          if (checkComponent(componentPath, prefixRel, relParts.length, [...enteredParts.slice(j + 1), ...restParts])) {
            return
          }
        }
        continue
      }
      const isPrefix = isAbsTarget
        ? (isInsideOrEqual(currentRoot.logical, curPath) && normCase(currentRoot.logical) !== normCase(curPath)) ||
          (isInsideOrEqual(currentRoot.real, curPath) && normCase(currentRoot.real) !== normCase(curPath))
        : isStrictAncestorOfAllowedRoot(curPath, currentRootIndex, rootSet, {mustCrossRoot})
      if (!isPrefix) {
        throw new Error(`Archive symlink escapes declared cache root: ${label} -> ${linkname}`)
      }
      descendedOutside = true
      continue
    }

    curPath = path.join(curPath, seg)
    relParts.push(seg)
    if (checkComponent(curPath, relParts.join(path.sep), relParts.length, parts.slice(idx + 1))) {
      return
    }
  }

  if (walkRootIndex === -1) {
    throw new Error(`Archive symlink escapes declared cache root: ${label} -> ${linkname}`)
  }

  // Final containment check: if the target left currentRoot (or must cross roots),
  // enforce full cross-root eligibility including glob patterns and ambiguity.
  const finalRelInCurrent = mustCrossRoot
    ? null
    : relativeIfInside(curPath, currentRoot.logical) ?? relativeIfInside(curPath, currentRoot.real)
  if (finalRelInCurrent === null || finalRelInCurrent.split(path.sep).includes('..')) {
    if (isAbsTarget) {
      throw new Error(`Archive symlink escapes declared cache root: ${label} -> ${linkname}`)
    }
    const cross = findCrossRootTarget(curPath, currentRootIndex, rootSet)
    if (!cross) {
      throw new Error(`Archive symlink escapes declared cache root: ${label} -> ${linkname}`)
    }
  }

  if (rootSet.exclusions?.length > 0 && isPathExcluded(curPath, rootSet.exclusions, {isDir: true})) {
    throw new Error(`Archive symlink targets excluded cache pattern: ${label} -> ${linkname}`)
  }
}

// Ensures targetDir exists without traversing any symlink below safeBase.
function ensureDirNoSymlink(targetDir, safeBase) {
  const rel = relativeIfInside(targetDir, safeBase)
  if (rel === null) {
    throw new Error(`Directory escapes safe root: ${targetDir}`)
  }
  if (!fs.existsSync(safeBase)) {
    fs.mkdirSync(safeBase, {recursive: true})
  }
  const baseStat = fs.lstatSync(safeBase)
  if (!baseStat.isDirectory()) {
    throw new Error(`Cache root parent is not a directory: ${safeBase}`)
  }
  if (!rel) return
  let cur = safeBase
  for (const part of rel.split(path.sep).filter(Boolean)) {
    cur = path.join(cur, part)
    const st = fs.lstatSync(cur, {throwIfNoEntry: false})
    if (!st) {
      fs.mkdirSync(cur, {mode: 0o755})
    } else if (st.isSymbolicLink()) {
      throw new Error(`Refusing to traverse symlink at destination: ${cur}`)
    } else if (!st.isDirectory()) {
      throw new Error(`Destination path component is not a directory: ${cur}`)
    }
  }
}

function isWorkspaceRoot(root, rootSet) {
  return normCase(root.real) === normCase(rootSet.realWs) || normCase(root.logical) === normCase(rootSet.ws)
}

function canBeRootFile(root, rootSet) {
  return root.kind === 'subtree' && !root.pattern && !isWorkspaceRoot(root, rootSet)
}

function isPreExistingSymlinkAtRoot(root, rootSet) {
  if (!root.external) {
    const rel = relativeIfInside(root.logical, rootSet.ws)
    if (rel !== null && rel !== '') {
      const logicalUnderRealWs = path.join(rootSet.realWs, rel)
      if (normCase(logicalUnderRealWs) !== normCase(root.real)) return true
      const st = fs.lstatSync(logicalUnderRealWs, {throwIfNoEntry: false})
      return Boolean(st && st.isSymbolicLink())
    }
  }
  const realParent = resolveRealPath(path.dirname(root.logical))
  const logicalUnderRealParent = path.join(realParent, path.basename(root.logical))
  if (normCase(logicalUnderRealParent) !== normCase(root.real)) return true
  const st = fs.lstatSync(logicalUnderRealParent, {throwIfNoEntry: false})
  return Boolean(st && st.isSymbolicLink())
}

function safeBaseForRootFile(root, rootSet) {
  if (!root.external && isInsideOrEqual(root.real, rootSet.realWs)) {
    return rootSet.realWs
  }
  return path.dirname(root.real)
}

function safeBaseForRoot(root, rootSet) {
  if (!root.external && isInsideOrEqual(root.real, rootSet.realWs)) {
    return rootSet.realWs
  }
  if (root.kind === 'file') {
    return path.dirname(root.real)
  }
  return root.real
}

function copyFileNoFollow(src, dst, mode, mtime) {
  const existing = fs.lstatSync(dst, {throwIfNoEntry: false})
  if (existing) {
    if (existing.isDirectory()) {
      throw new Error(`Refusing to overwrite directory with file: ${dst}`)
    }
    fs.unlinkSync(dst)
  }
  const flags = fs.constants.O_WRONLY | fs.constants.O_CREAT | fs.constants.O_EXCL | O_NOFOLLOW
  const inFd = fs.openSync(src, fs.constants.O_RDONLY)
  let outFd
  try {
    outFd = fs.openSync(dst, flags, 0o600)
    const buf = Buffer.allocUnsafe(64 * 1024)
    while (true) {
      const n = fs.readSync(inFd, buf, 0, buf.length, null)
      if (n === 0) break
      let written = 0
      while (written < n) {
        written += fs.writeSync(outFd, buf, written, n - written)
      }
    }
    if (!IS_WINDOWS) {
      fs.fchmodSync(outFd, mode & 0o777)
    }
    if (Number.isFinite(mtime) && mtime > 0) {
      const dt = new Date(mtime * 1000)
      fs.futimesSync(outFd, dt, dt)
    }
  } finally {
    if (outFd !== undefined) fs.closeSync(outFd)
    fs.closeSync(inFd)
  }
}

function destPathForEntry(root, rel) {
  if (root.kind === 'file' || rel === '') return root.real
  if (IS_WINDOWS) {
    validateWindowsPath(rel.replace(/\\/g, '/'), rel, 'Destination path')
  }
  return path.join(root.real, rel)
}

function ancestorDestKeys(root, rel) {
  const keys = []
  let cur = destPathForEntry(root, rel)
  while (true) {
    const parent = path.dirname(cur)
    if (parent === cur) break
    keys.push(normCase(parent))
    cur = parent
  }
  return keys
}

function commitStaged(stageDir, entries, rootSet) {
  const touchedRoots = new Set()
  for (const entry of entries.values()) {
    touchedRoots.add(entry.rootIndex)
  }

  for (const rootIndex of touchedRoots) {
    const root = rootSet.roots[rootIndex]
    const rootEntry = entries.get(entryKey(rootIndex, ''))
    if (rootEntry && (rootEntry.type === 'file' || rootEntry.type === 'symlink')) {
      const existing = fs.lstatSync(root.real, {throwIfNoEntry: false})
      if (existing && existing.isDirectory()) {
        throw new Error(`Refusing ${rootEntry.type} replacing cache root directory: ${root.real}`)
      }
      if (rootEntry.type === 'symlink') {
        if (existing && existing.isSymbolicLink()) {
          throw new Error(`Refusing symlink replacing existing symlink at cache root: ${root.real}`)
        }
        if (isPreExistingSymlinkAtRoot(root, rootSet)) {
          throw new Error(`Refusing symlink replacing pre-existing symlink at cache root: ${root.real}`)
        }
      }
      ensureDirNoSymlink(path.dirname(root.real), safeBaseForRootFile(root, rootSet))
    } else {
      const safeBase = safeBaseForRoot(root, rootSet)
      ensureDirNoSymlink(root.kind === 'file' ? path.dirname(root.real) : root.real, safeBase)
    }
  }

  const matchedParents = new Set()
  for (const entry of entries.values()) {
    if (entry.type === 'dir' && entry.ancestorOnly) continue
    const root = rootSet.roots[entry.rootIndex]
    for (const k of ancestorDestKeys(root, entry.rel)) {
      matchedParents.add(k)
    }
  }

  const dirs = []
  const files = []
  const hardlinks = []
  const symlinks = []
  for (const entry of entries.values()) {
    if (entry.type === 'dir') {
      const root = rootSet.roots[entry.rootIndex]
      if (entry.ancestorOnly && !matchedParents.has(normCase(destPathForEntry(root, entry.rel)))) {
        continue
      }
      dirs.push(entry)
    } else if (entry.type === 'file') files.push(entry)
    else if (entry.type === 'hardlink') hardlinks.push(entry)
    else if (entry.type === 'symlink') symlinks.push(entry)
  }

  // Create directories first (with owner rwx so files can be written into read-only caches).
  const dirDestLen = d => destPathForEntry(rootSet.roots[d.rootIndex], d.rel).length
  dirs.sort((a, b) => dirDestLen(a) - dirDestLen(b))
  for (const d of dirs) {
    const root = rootSet.roots[d.rootIndex]
    if (!d.rel) continue
    const dest = path.join(root.real, d.rel)
    ensureDirNoSymlink(dest, root.real)
    if (!IS_WINDOWS) {
      try {
        fs.chmodSync(dest, (d.mode & 0o777) | 0o700)
      } catch {}
    }
  }

  // Place regular files without ever following symlinks.
  for (const f of files) {
    const root = rootSet.roots[f.rootIndex]
    const isRootFile = root.kind === 'file' || f.rel === ''
    const dest = isRootFile ? root.real : path.join(root.real, f.rel)
    const safeBase = isRootFile ? safeBaseForRootFile(root, rootSet) : root.real
    ensureDirNoSymlink(path.dirname(dest), safeBase)
    const src = stagePathFor(stageDir, f.rootIndex, f.rel)
    copyFileNoFollow(src, dest, f.mode, f.mtime)
  }

  // Place hardlinks pointing strictly to verified regular files in the same root.
  for (const h of hardlinks) {
    const root = rootSet.roots[h.rootIndex]
    const dest = path.join(root.real, h.rel)
    const target = path.join(root.real, h.targetRel)
    ensureDirNoSymlink(path.dirname(dest), root.real)
    ensureDirNoSymlink(path.dirname(target), root.real)
    const targetStat = fs.lstatSync(target)
    if (!targetStat.isFile()) {
      throw new Error(`Hardlink target is not a regular file: ${target}`)
    }
    const existing = fs.lstatSync(dest, {throwIfNoEntry: false})
    if (existing) {
      if (existing.isDirectory()) throw new Error(`Refusing to overwrite directory with hardlink: ${dest}`)
      fs.unlinkSync(dest)
    }
    try {
      fs.linkSync(target, dest)
    } catch {
      copyFileNoFollow(target, dest, h.mode, h.mtime)
    }
  }

  // Place validated symlinks last so no file or dir write can traverse them.
  for (const s of symlinks) {
    const root = rootSet.roots[s.rootIndex]
    const isRootSymlink = s.rel === ''
    const dest = isRootSymlink ? root.real : path.join(root.real, s.rel)
    const safeBase = isRootSymlink ? safeBaseForRootFile(root, rootSet) : root.real
    ensureDirNoSymlink(path.dirname(dest), safeBase)
    const existing = fs.lstatSync(dest, {throwIfNoEntry: false})
    if (existing) {
      if (existing.isDirectory()) throw new Error(`Refusing to overwrite directory with symlink: ${dest}`)
      if (isRootSymlink && existing.isSymbolicLink()) {
        throw new Error(`Refusing to overwrite existing symlink at cache root: ${dest}`)
      }
      fs.unlinkSync(dest)
    }
    fs.symlinkSync(s.linkname, dest)
  }

  // Restore final directory permissions bottom-up (handles 0555 dirs like Go module cache).
  if (!IS_WINDOWS) {
    dirs.sort((a, b) => dirDestLen(b) - dirDestLen(a))
    for (const d of dirs) {
      if (!d.rel) continue
      const root = rootSet.roots[d.rootIndex]
      const dest = path.join(root.real, d.rel)
      try {
        fs.chmodSync(dest, d.mode & 0o777)
        if (Number.isFinite(d.mtime) && d.mtime > 0) {
          const dt = new Date(d.mtime * 1000)
          fs.utimesSync(dest, dt, dt)
        }
      } catch {}
    }
  }
}

// Streams a decompressed tar archive into stageDir while validating every header
// and member path against rootSet.
async function unpackAndValidateTarStream(stream, stageDir, rootSet, opts = {}) {
  const limits = resolveExtractionLimits(opts.limits)
  const compressedBytes =
    Number.isFinite(opts.compressedBytes) && opts.compressedBytes > 0 ? opts.compressedBytes : 0
  const entries = new Map()
  const dirSet = new Set()
  let paxNext = Object.create(null)
  let gnuLongName = null
  let gnuLongLink = null
  let totalStreamBytes = 0
  let totalFileBytes = 0

  const checkStreamBounds = byteCount => {
    totalStreamBytes += byteCount
    if (totalStreamBytes > limits.maxStreamBytes) {
      throw new Error(`Archive decompressed size exceeds limit (${limits.maxStreamBytes} bytes)`)
    }
    if (
      compressedBytes > 0 &&
      totalStreamBytes > limits.minRatioCheckBytes &&
      totalStreamBytes > compressedBytes * limits.maxCompressionRatio
    ) {
      throw new Error(
        `Archive decompressed size (${totalStreamBytes} bytes) exceeds compression ratio limit (${limits.maxCompressionRatio}x of ${compressedBytes} bytes)`,
      )
    }
  }

  const ensureEntryCapacity = key => {
    if (!entries.has(key) && entries.size >= limits.maxEntries) {
      throw new Error(`Archive entry count exceeds limit (${limits.maxEntries})`)
    }
  }

  let state = 'header' // 'header' | 'file' | 'meta' | 'skip' | 'done'
  let pending = Buffer.alloc(0)
  let remaining = 0
  let padBytes = 0
  let currentFd = undefined
  let metaChunks = []
  let metaType = ''
  let sawZeroBlock = false
  let currentMeta = null

  const consume = async chunk => {
    checkStreamBounds(chunk.length)
    let off = 0
    while (off < chunk.length && state !== 'done') {
      if (state === 'header') {
        const need = 512 - pending.length
        const take = Math.min(need, chunk.length - off)
        pending = pending.length === 0 && take === 512
          ? chunk.subarray(off, off + 512)
          : Buffer.concat([pending, chunk.subarray(off, off + take)])
        off += take
        if (pending.length < 512) return

        const header = pending
        pending = Buffer.alloc(0)
        if (isAllZero(header)) {
          if (sawZeroBlock) {
            state = 'done'
            return
          }
          sawZeroBlock = true
          continue
        }
        sawZeroBlock = false
        verifyHeaderChecksum(header)

        const rawName = readCString(header, 0, 100)
        const mode = parseOctalOrBase256(header, 100, 108)
        const headerSize = parseOctalOrBase256(header, 124, 136)
        const headerMtime = parseOctalOrBase256(header, 136, 148)
        const rawType = header[156]
        const typeChar = rawType === 0 ? '0' : String.fromCharCode(rawType)
        const rawLink = readCString(header, 157, 257)
        const magic = header.subarray(257, 263).toString('ascii')
        // Only POSIX ustar ("ustar\0") carries a prefix field at 345..500;
        // GNU oldgnu/gnu ("ustar ") stores atime/ctime/sparse metadata there.
        const prefix = magic === 'ustar\0' ? readCString(header, 345, 500) : ''

        const size = paxNext.size !== undefined ? Number(paxNext.size) : headerSize
        if (!Number.isSafeInteger(size) || size < 0) {
          throw new Error(`Invalid tar entry size: ${paxNext.size ?? headerSize}`)
        }
        padBytes = (512 - (size % 512)) % 512

        if (typeChar === 'L' || typeChar === 'K' || typeChar === 'x' || typeChar === 'g' || typeChar === 'X') {
          if (size > MAX_META_BYTES) {
            throw new Error(`Tar metadata entry exceeds limit (${size} bytes)`)
          }
          metaType = typeChar
          metaChunks = []
          remaining = size
          state = remaining === 0 ? 'skip' : 'meta'
          if (state === 'skip') {
            applyMeta(Buffer.alloc(0))
            remaining = padBytes
            padBytes = 0
            state = remaining === 0 ? 'header' : 'skip'
          }
          continue
        }

        const fullName = paxNext.path !== undefined
          ? paxNext.path
          : gnuLongName !== null
            ? gnuLongName
            : prefix
              ? `${prefix}/${rawName}`
              : rawName
        const fullLink = paxNext.linkpath !== undefined
          ? paxNext.linkpath
          : gnuLongLink !== null
            ? gnuLongLink
            : rawLink
        const mtime = paxNext.mtime !== undefined ? Number(paxNext.mtime) : headerMtime
        paxNext = Object.create(null)
        gnuLongName = null
        gnuLongLink = null

        const mapped = resolveArchiveMember(fullName, rootSet, {
          isDir: typeChar === '5',
          emptyFile: typeChar === '0' && size === 0,
        })
        const key = entryKey(mapped.rootIndex, mapped.rel)

        if (typeChar === '5') {
          if (size !== 0) throw new Error(`Directory entry has non-zero size: ${fullName}`)
          ensureNoParentConflict(entries, mapped.rootIndex, mapped.rel)
          const existing = entries.get(key)
          if (existing && existing.type !== 'dir') {
            throw new Error(`Archive directory collides with existing entry: ${fullName}`)
          }
          if (!existing) {
            ensureEntryCapacity(key)
            entries.set(key, {
              type: 'dir',
              rootIndex: mapped.rootIndex,
              rel: mapped.rel,
              mode,
              mtime,
              ancestorOnly: Boolean(mapped.ancestorOnly),
            })
          } else {
            existing.ancestorOnly = existing.ancestorOnly && Boolean(mapped.ancestorOnly)
          }
          recordParentDirs(dirSet, mapped.rootIndex, mapped.rel)
          dirSet.add(key)
          fs.mkdirSync(stagePathFor(stageDir, mapped.rootIndex, mapped.rel), {recursive: true})
          remaining = padBytes
          padBytes = 0
          state = remaining === 0 ? 'header' : 'skip'
          continue
        }

        if (typeChar === '2') {
          if (size !== 0) throw new Error(`Symlink entry has non-zero size: ${fullName}`)
          if (mapped.isRootSelf && mapped.root.kind === 'subtree') {
            if (!canBeRootFile(mapped.root, rootSet)) {
              throw new Error(`Refusing symlink at cache root: ${fullName}`)
            }
            const existingRoot = fs.lstatSync(mapped.root.real, {throwIfNoEntry: false})
            if (existingRoot && (existingRoot.isDirectory() || existingRoot.isSymbolicLink())) {
              throw new Error(`Refusing symlink replacing existing directory or symlink at cache root: ${fullName}`)
            }
            if (isPreExistingSymlinkAtRoot(mapped.root, rootSet)) {
              throw new Error(`Refusing symlink replacing pre-existing symlink at cache root: ${fullName}`)
            }
          }
          ensureNoParentConflict(entries, mapped.rootIndex, mapped.rel)
          if (hasDescendantEntry(dirSet, mapped.rootIndex, mapped.rel)) {
            throw new Error(`Archive symlink collides with directory: ${fullName}`)
          }
          const existing = entries.get(key)
          if (existing && existing.type === 'dir') {
            throw new Error(`Archive symlink collides with directory: ${fullName}`)
          }
          if (existing && existing.type === 'file') {
            fs.rmSync(stagePathFor(stageDir, mapped.rootIndex, mapped.rel), {force: true})
          }
          ensureEntryCapacity(key)
          entries.set(key, {type: 'symlink', rootIndex: mapped.rootIndex, rel: mapped.rel, mode, mtime, linkname: fullLink})
          recordParentDirs(dirSet, mapped.rootIndex, mapped.rel)
          remaining = padBytes
          padBytes = 0
          state = remaining === 0 ? 'header' : 'skip'
          continue
        }

        if (typeChar === '1') {
          if (size !== 0) throw new Error(`Hardlink entry has non-zero size: ${fullName}`)
          if (mapped.isRootSelf && mapped.root.kind === 'subtree') {
            throw new Error(`Refusing hardlink at cache root: ${fullName}`)
          }
          ensureNoParentConflict(entries, mapped.rootIndex, mapped.rel)
          if (hasDescendantEntry(dirSet, mapped.rootIndex, mapped.rel)) {
            throw new Error(`Archive hardlink collides with directory: ${fullName}`)
          }
          const existing = entries.get(key)
          if (existing && existing.type === 'dir') {
            throw new Error(`Archive hardlink collides with directory: ${fullName}`)
          }
          if (existing && existing.type === 'file') {
            fs.rmSync(stagePathFor(stageDir, mapped.rootIndex, mapped.rel), {force: true})
          }
          ensureEntryCapacity(key)
          entries.set(key, {type: 'hardlink', rootIndex: mapped.rootIndex, rel: mapped.rel, mode, mtime, linkname: fullLink})
          recordParentDirs(dirSet, mapped.rootIndex, mapped.rel)
          remaining = padBytes
          padBytes = 0
          state = remaining === 0 ? 'header' : 'skip'
          continue
        }

        if (typeChar === '0') {
          if (totalFileBytes + size > limits.maxExtractedBytes) {
            throw new Error(`Archive extracted file size exceeds limit (${limits.maxExtractedBytes} bytes)`)
          }
          if (mapped.isRootSelf && mapped.root.kind === 'subtree') {
            if (!canBeRootFile(mapped.root, rootSet)) {
              throw new Error(`Refusing regular file replacing cache root directory: ${fullName}`)
            }
            if (fs.lstatSync(mapped.root.real, {throwIfNoEntry: false})?.isDirectory()) {
              throw new Error(`Refusing regular file replacing cache root directory: ${fullName}`)
            }
          }
          ensureNoParentConflict(entries, mapped.rootIndex, mapped.rel)
          if (hasDescendantEntry(dirSet, mapped.rootIndex, mapped.rel)) {
            throw new Error(`Archive file collides with directory: ${fullName}`)
          }
          const existing = entries.get(key)
          if (existing && existing.type === 'dir') {
            throw new Error(`Archive file collides with directory: ${fullName}`)
          }
          ensureEntryCapacity(key)
          totalFileBytes += size
          const stagedFile = stagePathFor(stageDir, mapped.rootIndex, mapped.rel)
          fs.mkdirSync(path.dirname(stagedFile), {recursive: true})
          if (existing && existing.type === 'file') {
            fs.rmSync(stagedFile, {force: true})
          }
          currentMeta = {key, entry: {type: 'file', rootIndex: mapped.rootIndex, rel: mapped.rel, mode, mtime}}
          currentFd = fs.openSync(stagedFile, 'w', 0o600)
          entries.set(key, currentMeta.entry)
          recordParentDirs(dirSet, mapped.rootIndex, mapped.rel)
          remaining = size
          if (remaining === 0) {
            fs.closeSync(currentFd)
            currentFd = undefined
            currentMeta = null
            remaining = padBytes
            padBytes = 0
            state = remaining === 0 ? 'header' : 'skip'
          } else {
            state = 'file'
          }
          continue
        }

        throw new Error(`Unsupported or unsafe tar entry type ${JSON.stringify(typeChar)}: ${fullName}`)
      }

      if (state === 'meta') {
        const take = Math.min(remaining, chunk.length - off)
        metaChunks.push(chunk.subarray(off, off + take))
        off += take
        remaining -= take
        if (remaining === 0) {
          applyMeta(Buffer.concat(metaChunks))
          metaChunks = []
          remaining = padBytes
          padBytes = 0
          state = remaining === 0 ? 'header' : 'skip'
        }
        continue
      }

      if (state === 'file') {
        const take = Math.min(remaining, chunk.length - off)
        let written = 0
        while (written < take) {
          written += fs.writeSync(currentFd, chunk, off + written, take - written)
        }
        off += take
        remaining -= take
        if (remaining === 0) {
          fs.closeSync(currentFd)
          currentFd = undefined
          currentMeta = null
          remaining = padBytes
          padBytes = 0
          state = remaining === 0 ? 'header' : 'skip'
        }
        continue
      }

      if (state === 'skip') {
        const take = Math.min(remaining, chunk.length - off)
        off += take
        remaining -= take
        if (remaining === 0) {
          state = 'header'
        }
      }
    }
  }

  const applyMeta = buf => {
    if (metaType === 'L') {
      gnuLongName = buf.toString('utf8').replace(/\0+$/, '')
    } else if (metaType === 'K') {
      gnuLongLink = buf.toString('utf8').replace(/\0+$/, '')
    } else if (metaType === 'x' || metaType === 'X') {
      Object.assign(paxNext, parsePaxRecords(buf))
    } else if (metaType === 'g') {
      // Parse global headers to verify format, but ignore path/linkpath/size
      // so a global record cannot redirect subsequent entries.
      parsePaxRecords(buf)
    }
  }

  try {
    for await (const chunk of stream) {
      const buf = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk)
      if (state === 'done') {
        checkStreamBounds(buf.length)
        continue
      }
      await consume(buf)
    }
    if (state !== 'done' && (state !== 'header' || pending.length !== 0)) {
      throw new Error('Unexpected end of tar archive')
    }
  } finally {
    if (currentFd !== undefined) {
      try {
        fs.closeSync(currentFd)
      } catch {}
    }
  }

  return entries
}

function runProcess(command, args, opts = {}) {
  return new Promise((resolve, reject) => {
    const env = {...process.env, MSYS: 'winsymlinks:nativestrict'}
    // Apple's tar otherwise adds AppleDouble siblings outside declared roots.
    if (process.platform === 'darwin') env.COPYFILE_DISABLE = '1'
    const child = spawn(command, args, {
      cwd: opts.cwd,
      env,
      stdio: opts.stdio || ['ignore', 'pipe', 'pipe'],
    })
    let stderr = ''
    let stdout = ''
    if (child.stderr) {
      child.stderr.on('data', chunk => {
        if (stderr.length < 4096) stderr += chunk.toString()
        if (opts.onStderr) opts.onStderr(chunk)
      })
    }
    if (child.stdout && !opts.pipeStdout) {
      child.stdout.on('data', chunk => {
        if (stdout.length < 4096) stdout += chunk.toString()
        if (opts.onStdout) opts.onStdout(chunk)
      })
    }
    child.on('error', reject)
    child.on('close', code => {
      if (code === 0) resolve({stdout, stderr})
      else reject(new Error(`${command} exited with code ${code}${stderr.trim() ? `: ${stderr.trim()}` : ''}`))
    })
  })
}

export function classifyTarVersion(versionOutput) {
  const text = String(versionOutput || '')
  if (/gnu tar/i.test(text)) {
    const m = text.match(/gnu tar\)\s*(\d+)\.(\d+)/i)
    const verbatimFilesFrom = m
      ? Number(m[1]) > 1 || (Number(m[1]) === 1 && Number(m[2]) >= 29)
      : false
    return {type: 'gnu', verbatimFilesFrom}
  }
  return {type: 'bsd', verbatimFilesFrom: false}
}

async function probeTarType(tarPath) {
  try {
    const {stdout, stderr} = await runProcess(tarPath, ['--version'])
    return classifyTarVersion(`${stdout}\n${stderr}`)
  } catch {
    return {type: 'bsd', verbatimFilesFrom: false}
  }
}

async function getTarInfo() {
  if (process.platform === 'win32') {
    if (fs.existsSync(GnuTarPathOnWindows)) {
      return {path: GnuTarPathOnWindows, ...(await probeTarType(GnuTarPathOnWindows))}
    }
    try {
      const tarPath = await io.which('tar', true)
      const probed = await probeTarType(tarPath)
      if (probed.type === 'gnu') return {path: tarPath, ...probed}
    } catch {}
    if (fs.existsSync(SystemTarPathOnWindows)) {
      return {path: SystemTarPathOnWindows, type: 'bsd', verbatimFilesFrom: false}
    }
  }
  if (process.platform === 'darwin') {
    const gnuTar = await io.which('gtar', false)
    if (gnuTar) return {path: gnuTar, ...(await probeTarType(gnuTar))}
    const tarPath = await io.which('tar', true)
    return {path: tarPath, ...(await probeTarType(tarPath))}
  }
  const tarPath = await io.which('tar', true)
  return {path: tarPath, ...(await probeTarType(tarPath))}
}

function getCompressionArgs(tarInfo, compressionMethod) {
  if (compressionMethod === CompressionMethod.Zstd) {
    return ['--use-compress-program', IS_WINDOWS ? 'zstd -T0 --long=30' : 'zstdmt --long=30']
  }
  if (compressionMethod === CompressionMethod.ZstdWithoutLong) {
    return ['--use-compress-program', IS_WINDOWS ? 'zstd -T0' : 'zstdmt']
  }
  return ['-z']
}

function getDecompressionArgs(compressionMethod) {
  if (compressionMethod === CompressionMethod.Zstd) {
    return ['--use-compress-program', IS_WINDOWS ? 'zstd -d --long=30' : 'unzstd --long=30']
  }
  if (compressionMethod === CompressionMethod.ZstdWithoutLong) {
    return ['--use-compress-program', IS_WINDOWS ? 'zstd -d' : 'unzstd']
  }
  return ['-z']
}

function needsAbsoluteFlag(sourceDirectories) {
  return sourceDirectories.some(entry => {
    const slash = entry.replace(/\\/g, '/')
    if (slash.startsWith('/') || /^[A-Za-z]:/.test(slash)) return true
    return slash.split('/').includes('..')
  })
}

async function decompressAndUnpack(archivePath, compressionMethod, stageDir, rootSet, limits) {
  let compressedBytes = 0
  try {
    compressedBytes = fs.statSync(archivePath).size
  } catch {}
  const unpackOpts = {limits, compressedBytes}

  if (compressionMethod === CompressionMethod.Gzip) {
    const source = fs.createReadStream(archivePath)
    const gunzip = zlib.createGunzip()
    source.on('error', err => gunzip.destroy(err))
    source.pipe(gunzip)
    try {
      return await unpackAndValidateTarStream(gunzip, stageDir, rootSet, unpackOpts)
    } finally {
      source.destroy()
      gunzip.destroy()
    }
  }

  const zstdArgs = compressionMethod === CompressionMethod.Zstd
    ? ['-d', '--long=30', '-c', archivePath]
    : ['-d', '-c', archivePath]
  const child = spawn('zstd', zstdArgs, {stdio: ['ignore', 'pipe', 'pipe']})
  let stderr = ''
  child.stderr.on('data', chunk => {
    if (stderr.length < 4096) stderr += chunk.toString()
  })
  const exitPromise = new Promise((resolve, reject) => {
    child.once('error', reject)
    child.once('close', (code, signal) => {
      if (code === 0) resolve()
      else {
        const status = code !== null ? `code ${code}` : `signal ${signal}`
        reject(new Error(`zstd failed with ${status}${stderr.trim() ? `: ${stderr.trim()}` : ''}`))
      }
    })
  })
  let entries
  try {
    entries = await unpackAndValidateTarStream(child.stdout, stageDir, rootSet, unpackOpts)
  } catch (error) {
    child.stdout.destroy()
    child.stderr.destroy()
    if (child.exitCode === null && child.signalCode === null) {
      try {
        child.kill()
      } catch {}
    }
    try {
      await exitPromise
    } catch {
      // Preserve the original unpack/validation error.
    }
    throw error
  }
  await exitPromise
  return entries
}

export async function listTar(archivePath, compressionMethod) {
  const tarInfo = await getTarInfo()
  const BSD_TAR_ZSTD = tarInfo.type === 'bsd' && compressionMethod !== CompressionMethod.Gzip && IS_WINDOWS
  if (BSD_TAR_ZSTD) {
    const tmp = fs.mkdtempSync(path.join(process.env.RUNNER_TEMP || os.tmpdir(), 'runherd-list-'))
    try {
      const zArgs = compressionMethod === CompressionMethod.Zstd
        ? ['-d', '--long=30', '--force', '-o', TarFilename, archivePath]
        : ['-d', '--force', '-o', TarFilename, archivePath]
      await runProcess('zstd', zArgs, {cwd: tmp})
      await runProcess(tarInfo.path, ['-tf', TarFilename], {cwd: tmp, onStdout: d => core.info(d.toString().trimEnd())})
    } finally {
      fs.rmSync(tmp, {recursive: true, force: true})
    }
    return
  }
  const args = ['-tf', archivePath, ...getDecompressionArgs(compressionMethod)]
  if (tarInfo.type === 'gnu' && IS_WINDOWS) args.push('--force-local')
  await runProcess(tarInfo.path, args, {onStdout: d => core.info(d.toString().trimEnd())})
}

// Safely extracts archivePath into declared cache paths without using `tar -P`.
// All archive members are validated and staged into a private temp directory
// before anything is written to the declared destinations.
export async function extractTar(archivePath, compressionMethod, declaredPathsOverride, limits) {
  const declaredPaths = declaredPathsOverride !== undefined
    ? declaredPathsOverride
    : restorePathsStore.getStore()
  if (!Array.isArray(declaredPaths) || declaredPaths.length === 0) {
    throw new Error('Refusing tar extraction without declared restore paths context')
  }
  const rootSet = buildAllowedRoots(declaredPaths)
  const tempBase = process.env.RUNNER_TEMP || os.tmpdir()
  fs.mkdirSync(tempBase, {recursive: true})
  const stageDir = fs.mkdtempSync(path.join(tempBase, 'runherd-extract-'))
  try {
    const entries = await decompressAndUnpack(archivePath, compressionMethod, stageDir, rootSet, limits)
    validateLinks(entries, rootSet)
    commitStaged(stageDir, entries, rootSet)
  } finally {
    fs.rmSync(stageDir, {recursive: true, force: true})
  }
}

export function sanitizeManifestEntry(entry) {
  if (typeof entry !== 'string' || entry.length === 0) {
    throw new Error('Cache manifest entry is empty')
  }
  if (entry.includes('\0')) {
    throw new Error(`Cache manifest entry contains NUL byte: ${JSON.stringify(entry)}`)
  }
  if (entry.startsWith('-')) {
    return `./${entry}`
  }
  return entry
}

export function buildCreateTarPlan(tarInfo, compressionMethod, sourceDirectories, workingDirectory, cacheFileName, {isWindows = IS_WINDOWS, platform = process.platform} = {}) {
  const manifestEntries = sourceDirectories.map(sanitizeManifestEntry)
  const manifest = manifestEntries.length > 0 ? manifestEntries.join('\0') + '\0' : ''
  const bsdTarZstd = tarInfo.type === 'bsd' && compressionMethod !== CompressionMethod.Gzip && isWindows
  const absFlag = needsAbsoluteFlag(sourceDirectories) ? ['-P'] : []
  if (bsdTarZstd) {
    return {
      bsdTarZstd: true,
      manifest,
      args: ['--posix', '-cf', TarFilename, '--exclude', TarFilename, ...absFlag, '-C', workingDirectory, '--null', '--files-from', ManifestFilename],
    }
  }
  const args = [
    '--posix',
    '-cf',
    cacheFileName,
    '--exclude',
    cacheFileName,
    ...absFlag,
    '-C',
    workingDirectory,
  ]
  if (tarInfo.type === 'gnu') {
    if (tarInfo.verbatimFilesFrom !== false) args.push('--verbatim-files-from')
    if (isWindows) args.push('--force-local')
    else if (platform === 'darwin') args.push('--delay-directory-restore')
  }
  args.push('--null', '--files-from', ManifestFilename)
  args.push(...getCompressionArgs(tarInfo, compressionMethod))
  return {bsdTarZstd: false, manifest, args}
}

export async function createTar(archiveFolder, sourceDirectories, compressionMethod) {
  const tarInfo = await getTarInfo()
  const workingDirectory = getWorkingDirectory()
  const cacheFileName = getCacheFileName(compressionMethod)
  const plan = buildCreateTarPlan(tarInfo, compressionMethod, sourceDirectories, workingDirectory, cacheFileName)
  fs.writeFileSync(path.join(archiveFolder, ManifestFilename), plan.manifest)

  if (plan.bsdTarZstd) {
    await runProcess(tarInfo.path, plan.args, {cwd: archiveFolder})
    const zArgs = compressionMethod === CompressionMethod.Zstd
      ? ['-T0', '--long=30', '--force', '-o', cacheFileName, TarFilename]
      : ['-T0', '--force', '-o', cacheFileName, TarFilename]
    await runProcess('zstd', zArgs, {cwd: archiveFolder})
    return
  }

  await runProcess(tarInfo.path, plan.args, {cwd: archiveFolder})
}
