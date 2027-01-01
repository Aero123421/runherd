import assert from 'node:assert/strict'
import {execFile, spawn, spawnSync} from 'node:child_process'
import {promisify} from 'node:util'
import fs from 'node:fs'
import http from 'node:http'
import os from 'node:os'
import path from 'node:path'
import {afterEach, describe, it} from 'node:test'
import zlib from 'node:zlib'
import {restoreCache, saveCache} from '../dist/cache.js'
import {
  buildAllowedRoots,
  buildCreateTarPlan,
  classifyTarVersion,
  createTar,
  extractTar,
  resolveArchiveMember,
  sanitizeManifestEntry,
} from '../src/safe-tar.js'
import {MAX_VOLUMES, restoreVolume, saveVolume, volumePaths} from '../src/volumes.js'

const tempDirs = []
const makeTemp = (prefix = 'rh-cache-test-') => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), prefix))
  tempDirs.push(dir)
  return dir
}

afterEach(() => {
  while (tempDirs.length > 0) {
    fs.rmSync(tempDirs.pop(), {recursive: true, force: true})
  }
})

// Builds a raw tar archive from entry descriptors.
function buildTarBytes(entries) {
  const blocks = []
  const writeOctal = (buf, off, len, value) => {
    const str = value.toString(8).padStart(len - 1, '0')
    buf.write(str, off, len - 1, 'ascii')
    buf[off + len - 1] = 0
  }
  const makeHeader = (name, {type = '0', mode = 0o644, size = 0, mtime = 1700000000, linkname = '', magic = 'ustar\0', version = '00', prefix = '', atimeField = ''} = {}) => {
    const header = Buffer.alloc(512, 0)
    header.write(name, 0, Math.min(Buffer.byteLength(name), 100), 'utf8')
    writeOctal(header, 100, 8, mode)
    writeOctal(header, 108, 8, 0)
    writeOctal(header, 116, 8, 0)
    writeOctal(header, 124, 12, size)
    writeOctal(header, 136, 12, mtime)
    header.fill(0x20, 148, 156)
    header[156] = type.charCodeAt(0)
    if (linkname) {
      header.write(linkname, 157, Math.min(Buffer.byteLength(linkname), 100), 'utf8')
    }
    header.write(magic, 257, 6, 'ascii')
    header.write(version, 263, 2, 'ascii')
    if (prefix) {
      header.write(prefix, 345, Math.min(Buffer.byteLength(prefix), 155), 'utf8')
    } else if (atimeField) {
      header.write(atimeField, 345, Math.min(Buffer.byteLength(atimeField), 12), 'ascii')
    }
    let sum = 0
    for (let i = 0; i < 512; i++) sum += header[i]
    const chk = sum.toString(8).padStart(6, '0')
    header.write(chk, 148, 6, 'ascii')
    header[154] = 0
    header[155] = 0x20
    return header
  }
  const padTo512 = buf => {
    const rem = buf.length % 512
    return rem === 0 ? buf : Buffer.concat([buf, Buffer.alloc(512 - rem, 0)])
  }

  for (const e of entries) {
    if (!e.prefix && Buffer.byteLength(e.name) > 100) {
      const longBuf = Buffer.from(e.name + '\0', 'utf8')
      blocks.push(makeHeader('././@LongLink', {type: 'L', size: longBuf.length}))
      blocks.push(padTo512(longBuf))
    }
    if (e.pax) {
      let payload = ''
      for (const [k, v] of Object.entries(e.pax)) {
        const body = `${k}=${v}\n`
        let len = Buffer.byteLength(body) + 2
        while (len !== String(len).length + 1 + Buffer.byteLength(body)) {
          len = String(len).length + 1 + Buffer.byteLength(body)
        }
        payload += `${len} ${body}`
      }
      const paxBuf = Buffer.from(payload, 'utf8')
      blocks.push(makeHeader('PaxHeaders/entry', {type: 'x', size: paxBuf.length}))
      blocks.push(padTo512(paxBuf))
    }
    const content = e.content !== undefined ? Buffer.from(e.content) : Buffer.alloc(0)
    const shortName = !e.prefix && Buffer.byteLength(e.name) > 100 ? e.name.slice(0, 100) : e.name
    blocks.push(makeHeader(shortName, {...e, size: content.length}))
    if (content.length > 0) blocks.push(padTo512(content))
  }
  blocks.push(Buffer.alloc(1024, 0))
  return Buffer.concat(blocks)
}

function buildTarGzBytes(entries) {
  return zlib.gzipSync(buildTarBytes(entries))
}

function buildTarZstBytes(entries) {
  const tarBytes = buildTarBytes(entries)
  const res = spawnSync('zstd', ['-q', '-c'], {input: tarBytes, maxBuffer: 64 * 1024 * 1024})
  if (res.status !== 0) {
    throw new Error(`zstd failed: ${res.stderr?.toString() || res.error?.message}`)
  }
  return res.stdout
}

function withEnv(vars, fn) {
  const saved = {}
  for (const [k, v] of Object.entries(vars)) {
    saved[k] = process.env[k]
    if (v === undefined) delete process.env[k]
    else process.env[k] = v
  }
  const restore = () => {
    for (const [k, v] of Object.entries(saved)) {
      if (v === undefined) delete process.env[k]
      else process.env[k] = v
    }
  }
  try {
    const out = fn()
    if (out && typeof out.then === 'function') return out.finally(restore)
    restore()
    return out
  } catch (err) {
    restore()
    throw err
  }
}

// Runs a one-shot v1 mock cache server serving archiveBytes and returns the
// result of dist/cache.js restoreCache().
async function runV1Restore(archiveBytes, declaredPaths, env) {
  const server = http.createServer((req, res) => {
    if (req.url.startsWith('/_apis/artifactcache/cache?')) {
      const {port} = server.address()
      res.writeHead(200, {'Content-Type': 'application/json'})
      res.end(JSON.stringify({
        cacheKey: 'k-1',
        scope: 'refs/heads/main',
        archiveLocation: `http://127.0.0.1:${port}/blob.tgz`,
      }))
      return
    }
    if (req.url === '/blob.tgz') {
      res.writeHead(200, {'Content-Type': 'application/octet-stream', 'Content-Length': archiveBytes.length})
      res.end(archiveBytes)
      return
    }
    res.writeHead(404)
    res.end()
  })
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
  try {
    const {port} = server.address()
    return await withEnv(
      {
        ACTIONS_CACHE_URL: `http://127.0.0.1:${port}/`,
        ACTIONS_RESULTS_URL: undefined,
        ACTIONS_RUNTIME_TOKEN: 'tok',
        GITHUB_SERVER_URL: 'https://ghes.example',
        ...env,
      },
      () => restoreCache(declaredPaths, 'k-1'),
    )
  } finally {
    server.closeAllConnections?.()
    await new Promise(resolve => server.close(resolve))
  }
}

function runAction(distFile, env, cwd) {
  return new Promise((resolve, reject) => {
    const child = spawn(process.execPath, [path.resolve(import.meta.dirname, '..', distFile)], {
      cwd,
      env: {...process.env, ...env},
      stdio: ['ignore', 'pipe', 'pipe'],
    })
    let stdout = ''
    let stderr = ''
    const timer = setTimeout(() => child.kill('SIGKILL'), 15_000)
    child.stdout.on('data', d => { stdout += d.toString() })
    child.stderr.on('data', d => { stderr += d.toString() })
    child.on('error', err => { clearTimeout(timer); reject(err) })
    child.on('close', status => { clearTimeout(timer); resolve({status, stdout, stderr}) })
  })
}

function parseOutputFile(file) {
  if (!fs.existsSync(file)) return {}
  const lines = fs.readFileSync(file, 'utf8').split('\n')
  const out = {}
  for (let i = 0; i + 2 < lines.length; i += 3) {
    const name = lines[i].split('<<')[0]
    out[name] = lines[i + 1]
  }
  return out
}

// Force gzip compression in @actions/cache by putting a shim bin dir first in PATH without zstd.
function noZstdPath(tmp) {
  const binDir = path.join(tmp, 'empty-bin')
  fs.mkdirSync(binDir, {recursive: true})
  const tarPath = spawnSync('which', ['tar'], {encoding: 'utf8'}).stdout.trim()
  fs.symlinkSync(tarPath, path.join(binDir, 'tar'))
  return binDir
}

describe('S-H6 safe tar extraction (via dist/cache.js)', () => {
  it('restores regular files, modes, read-only dirs, safe symlinks, and hardlinks', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const tmp = path.join(root, 'tmp')
    fs.mkdirSync(ws)
    fs.mkdirSync(tmp)
    const archive = buildTarGzBytes([
      {name: 'node_modules/', type: '5', mode: 0o755},
      {name: 'node_modules/ro/', type: '5', mode: 0o555},
      {name: 'node_modules/ro/data.txt', content: 'readonly-content', mode: 0o444},
      {name: 'node_modules/bin.sh', content: '#!/bin/sh\necho ok\n', mode: 0o755},
      {name: 'node_modules/hard.sh', type: '1', linkname: 'node_modules/bin.sh'},
      {name: 'node_modules/link.sh', type: '2', linkname: 'bin.sh'},
    ])

    const hit = await runV1Restore(archive, ['node_modules'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      PATH: noZstdPath(tmp),
    })

    assert.equal(hit, 'k-1')
    assert.equal(fs.readFileSync(path.join(ws, 'node_modules/ro/data.txt'), 'utf8'), 'readonly-content')
    assert.equal(fs.statSync(path.join(ws, 'node_modules/ro')).mode & 0o777, 0o555)
    assert.equal(fs.statSync(path.join(ws, 'node_modules/bin.sh')).mode & 0o777, 0o755)
    assert.equal(fs.readFileSync(path.join(ws, 'node_modules/hard.sh'), 'utf8'), '#!/bin/sh\necho ok\n')
    assert.equal(fs.readlinkSync(path.join(ws, 'node_modules/link.sh')), 'bin.sh')
    fs.chmodSync(path.join(ws, 'node_modules/ro'), 0o755)
  })

  it('rejects absolute paths, .. traversal, backslash traversal, and undeclared workspace writes', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const tmp = path.join(root, 'tmp')
    const victim = path.join(root, 'victim.txt')
    fs.mkdirSync(ws)
    fs.mkdirSync(tmp)
    const bin = noZstdPath(tmp)

    const cases = [
      {label: 'absolute', entries: [{name: victim, content: 'pwn'}]},
      {label: 'dotdot outside ws', entries: [{name: '../victim.txt', content: 'pwn'}]},
      {label: 'nested dotdot', entries: [{name: 'node_modules/../../victim.txt', content: 'pwn'}]},
      {label: 'backslash dotdot', entries: [{name: 'node_modules\\..\\..\\victim.txt', content: 'pwn'}]},
      {label: 'undeclared ws path', entries: [{name: '.github/workflows/pwn.yml', content: 'pwn'}]},
      {label: 'dot root', entries: [{name: './', type: '5'}]},
    ]
    for (const c of cases) {
      const archive = buildTarGzBytes([{name: 'node_modules/ok.txt', content: 'ok'}, ...c.entries])
      const hit = await runV1Restore(archive, ['node_modules'], {
        GITHUB_WORKSPACE: ws,
        RUNNER_TEMP: tmp,
        PATH: bin,
      })
      assert.equal(hit, undefined, `${c.label} should be rejected (cache miss)`)
      assert.equal(fs.existsSync(victim), false, c.label)
      assert.equal(fs.existsSync(path.join(ws, 'node_modules/ok.txt')), false, `${c.label} should not partially commit`)
      assert.equal(fs.existsSync(path.join(ws, '.github/workflows/pwn.yml')), false, c.label)
    }
  })

  it('rejects escaping symlinks, symlink chains, symlink parent traversal, bad hardlinks, and FIFOs', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const tmp = path.join(root, 'tmp')
    fs.mkdirSync(ws)
    fs.mkdirSync(tmp)
    fs.mkdirSync(path.join(root, 'outside'))
    const bin = noZstdPath(tmp)

    const cases = [
      {label: 'relative symlink escape', entries: [{name: 'node_modules/escape', type: '2', linkname: '../../outside/secret'}]},
      {label: 'absolute symlink escape', entries: [{name: 'node_modules/escape', type: '2', linkname: '/etc/passwd'}]},
      {
        label: 'symlink chain escape',
        entries: [
          {name: 'node_modules/a', type: '2', linkname: 'b'},
          {name: 'node_modules/b', type: '2', linkname: '../../outside/secret'},
        ],
      },
      {
        label: 'entry traverses archived symlink',
        entries: [
          {name: 'node_modules/sub', type: '2', linkname: 'other'},
          {name: 'node_modules/sub/file.txt', content: 'pwn'},
        ],
      },
      {label: 'hardlink outside root', entries: [{name: 'node_modules/hl', type: '1', linkname: '../outside/secret'}]},
      {
        label: 'hardlink to symlink',
        entries: [
          {name: 'node_modules/s', type: '2', linkname: 'x'},
          {name: 'node_modules/hl', type: '1', linkname: 'node_modules/s'},
        ],
      },
      {label: 'fifo entry', entries: [{name: 'node_modules/pipe', type: '6'}]},
    ]
    for (const c of cases) {
      const archive = buildTarGzBytes(c.entries)
      const hit = await runV1Restore(archive, ['node_modules'], {
        GITHUB_WORKSPACE: ws,
        RUNNER_TEMP: tmp,
        PATH: bin,
      })
      assert.equal(hit, undefined, `${c.label} should be rejected`)
    }
  })

  it('refuses to follow a pre-existing symlink at the destination', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const tmp = path.join(root, 'tmp')
    const outside = path.join(root, 'outside')
    fs.mkdirSync(ws)
    fs.mkdirSync(tmp)
    fs.mkdirSync(outside)
    fs.symlinkSync(outside, path.join(ws, 'data'))

    const archive = buildTarGzBytes([{name: 'data/file.txt', content: 'pwn'}])
    const hit = await runV1Restore(archive, ['dat?'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      PATH: noZstdPath(tmp),
    })
    assert.equal(hit, undefined)
    assert.equal(fs.existsSync(path.join(outside, 'file.txt')), false)
  })

  it('preserves legitimate home (~/.npm), external absolute cache, marker, and long names', async () => {
    const root = makeTemp()
    const home = path.join(root, 'home')
    const ws = path.join(home, 'a', 'b', 'repo')
    const tmp = path.join(root, 'tmp')
    const ext = path.join(root, 'ext-cache')
    const markerFile = path.join(tmp, 'runherd-cache')
    fs.mkdirSync(ws, {recursive: true})
    fs.mkdirSync(tmp)
    const bin = noZstdPath(tmp)

    const longName = 'node_modules/' + 'segment/'.repeat(16) + 'file.txt'
    const archive = buildTarGzBytes([
      {name: '../../../.npm/pkg.tgz', content: 'same-depth'},
      {name: '../../../../.npm/cross.tgz', content: 'cross-depth'},
      {name: path.join(home, '.npm/abs.tgz'), content: 'abs-home'},
      {name: path.join(ext, 'item.bin'), content: 'ext-ok'},
      {name: markerFile, content: ''},
      {name: longName, content: 'long-ok'},
      {name: 'pax-placeholder', pax: {path: 'node_modules/pax-real.txt'}, content: 'pax-ok'},
    ])

    const hit = await runV1Restore(archive, ['~/.npm', ext, 'node_modules', markerFile], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      HOME: home,
      PATH: bin,
    })
    assert.equal(hit, 'k-1')
    assert.equal(fs.readFileSync(path.join(home, '.npm/pkg.tgz'), 'utf8'), 'same-depth')
    assert.equal(fs.readFileSync(path.join(home, '.npm/cross.tgz'), 'utf8'), 'cross-depth')
    assert.equal(fs.readFileSync(path.join(home, '.npm/abs.tgz'), 'utf8'), 'abs-home')
    assert.equal(fs.readFileSync(path.join(ext, 'item.bin'), 'utf8'), 'ext-ok')
    assert.equal(fs.existsSync(markerFile), true)
    assert.equal(fs.readFileSync(path.join(ws, longName), 'utf8'), 'long-ok')
    assert.equal(fs.readFileSync(path.join(ws, 'node_modules/pax-real.txt'), 'utf8'), 'pax-ok')

    // Still rejects undeclared ~/.ssh even when ~/.npm is declared.
    const bad = buildTarGzBytes([{name: path.join(home, '.ssh/authorized_keys'), content: 'evil'}])
    const badHit = await runV1Restore(bad, ['~/.npm'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      HOME: home,
      PATH: bin,
    })
    assert.equal(badHit, undefined)
    assert.equal(fs.existsSync(path.join(home, '.ssh/authorized_keys')), false)
  })

  it('strips setuid/setgid bits on extracted files', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const tmp = path.join(root, 'tmp')
    fs.mkdirSync(ws)
    fs.mkdirSync(tmp)
    const archive = buildTarGzBytes([{name: 'node_modules/tool', content: 'x', mode: 0o4755}])

    const hit = await runV1Restore(archive, ['node_modules'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      PATH: noZstdPath(tmp),
    })
    assert.equal(hit, 'k-1')
    const mode = fs.statSync(path.join(ws, 'node_modules/tool')).mode & 0o7777
    assert.equal(mode & 0o6000, 0)
    assert.equal(mode, 0o755)
  })

  it('restores ordinary declared files (including mixed with missing and marker) and nested files', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const tmp = path.join(root, 'tmp')
    const markerFile = path.join(tmp, 'runherd-cache')
    fs.mkdirSync(ws)
    fs.mkdirSync(tmp)
    const bin = noZstdPath(tmp)

    // Mixed file + missing + marker (matches TestVolumes normal cache restore).
    const mixedArchive = buildTarGzBytes([
      {name: 'package.json', content: '{"name":"app"}\n', mode: 0o644},
      {name: markerFile, content: '', mode: 0o644},
    ])
    const hit1 = await runV1Restore(mixedArchive, ['package.json', 'missing', markerFile], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      PATH: bin,
    })
    assert.equal(hit1, 'k-1')
    assert.equal(fs.readFileSync(path.join(ws, 'package.json'), 'utf8'), '{"name":"app"}\n')
    assert.equal(fs.existsSync(path.join(ws, 'missing')), false)
    assert.equal(fs.existsSync(markerFile), true)

    // Replacing an existing ordinary file and creating missing parent for a nested file.
    const nestedArchive = buildTarGzBytes([
      {name: 'package.json', content: '{"name":"updated"}\n', mode: 0o644},
      {name: 'sub/nested.lock', content: 'lock-v1\n', mode: 0o640},
      {name: 'package.json', content: '{"name":"dup-winner"}\n', mode: 0o644},
    ])
    const hit2 = await runV1Restore(nestedArchive, ['package.json', 'sub/nested.lock'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      PATH: bin,
    })
    assert.equal(hit2, 'k-1')
    assert.equal(fs.readFileSync(path.join(ws, 'package.json'), 'utf8'), '{"name":"dup-winner"}\n')
    assert.equal(fs.readFileSync(path.join(ws, 'sub/nested.lock'), 'utf8'), 'lock-v1\n')
    assert.equal(fs.statSync(path.join(ws, 'sub/nested.lock')).mode & 0o777, 0o640)
  })

  it('keeps directory, scope, collision, and link guards when restoring declared root files', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const tmp = path.join(root, 'tmp')
    const outside = path.join(root, 'outside')
    fs.mkdirSync(path.join(ws, 'existing-dir'), {recursive: true})
    fs.mkdirSync(path.join(ws, 'inside-dir'), {recursive: true})
    fs.mkdirSync(outside, {recursive: true})
    fs.symlinkSync(outside, path.join(ws, 'out-link'))
    fs.symlinkSync(path.join(ws, 'inside-dir'), path.join(ws, 'dir-link'))
    fs.mkdirSync(tmp)
    const bin = noZstdPath(tmp)

    const cases = [
      {
        label: 'regular file replacing existing directory',
        declared: ['existing-dir', 'ok.txt'],
        entries: [
          {name: 'ok.txt', content: 'should-not-commit'},
          {name: 'existing-dir', content: 'file-not-dir'},
        ],
      },
      {
        label: 'regular file replacing symlink to inside directory',
        declared: ['dir-link'],
        entries: [{name: 'dir-link', content: 'file-not-dir'}],
      },
      {
        label: 'regular file replacing glob prefix root',
        declared: ['dist/*.js'],
        entries: [{name: 'dist', content: 'file-not-dir'}],
      },
      {
        label: 'regular file replacing workspace root',
        declared: ['.'],
        entries: [{name: '.', content: 'file-not-dir'}],
      },
      {
        label: 'out-of-scope sibling alongside declared file',
        declared: ['package.json'],
        entries: [
          {name: 'package.json', content: 'should-not-commit'},
          {name: 'package.json.bak', content: 'pwn'},
        ],
      },
      {
        label: 'file after dir entry at declared root',
        declared: ['item'],
        entries: [
          {name: 'item/', type: '5'},
          {name: 'item', content: 'bad'},
        ],
      },
      {
        label: 'file after descendant entry at declared root',
        declared: ['item'],
        entries: [
          {name: 'item/child', content: 'a'},
          {name: 'item', content: 'bad'},
        ],
      },
      {
        label: 'dir after file entry at declared root',
        declared: ['item'],
        entries: [
          {name: 'item', content: 'a'},
          {name: 'item/', type: '5'},
        ],
      },
      {
        label: 'descendant after file entry at declared root',
        declared: ['item'],
        entries: [
          {name: 'item', content: 'a'},
          {name: 'item/child', content: 'bad'},
        ],
      },
      {
        label: 'symlink at declared root',
        declared: ['sym'],
        entries: [{name: 'sym', type: '2', linkname: 'other'}],
      },
      {
        label: 'hardlink at declared root',
        declared: ['hl'],
        entries: [{name: 'hl', type: '1', linkname: 'package.json'}],
      },
      {
        label: 'declared file beneath symlink escaping workspace',
        declared: ['out-link/package.json'],
        entries: [{name: 'out-link/package.json', content: 'pwn'}],
      },
    ]

    for (const c of cases) {
      const archive = buildTarGzBytes(c.entries)
      const hit = await runV1Restore(archive, c.declared, {
        GITHUB_WORKSPACE: ws,
        RUNNER_TEMP: tmp,
        PATH: bin,
      })
      assert.equal(hit, undefined, `${c.label} should be rejected`)
    }
    assert.equal(fs.statSync(path.join(ws, 'existing-dir')).isDirectory(), true)
    assert.equal(fs.statSync(path.join(ws, 'inside-dir')).isDirectory(), true)
    assert.equal(fs.existsSync(path.join(ws, 'ok.txt')), false)
    assert.equal(fs.existsSync(path.join(ws, 'package.json')), false)
    assert.equal(fs.existsSync(path.join(ws, 'item')), false)
    assert.equal(fs.existsSync(path.join(outside, 'package.json')), false)
  })

  it('handles zstd child termination without unhandled rejection on validation failure', async () => {
    const hasZstd = spawnSync('which', ['zstd'], {encoding: 'utf8'}).status === 0
    if (!hasZstd) return
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const tmp = path.join(root, 'tmp')
    fs.mkdirSync(ws)
    fs.mkdirSync(tmp)

    const badZst = path.join(root, 'bad.tzst')
    fs.writeFileSync(badZst, buildTarZstBytes([
      {name: '../escape.txt', content: 'pwn'},
      {name: 'node_modules/pad.bin', content: Buffer.alloc(2 * 1024 * 1024, 0x41)},
    ]))
    const goodZst = path.join(root, 'good.tzst')
    fs.writeFileSync(goodZst, buildTarZstBytes([
      {name: 'node_modules/ok.txt', content: 'zstd-ok'},
    ]))

    const safeTarUrl = new URL('../src/safe-tar.js', import.meta.url).href
    const script = `
      let unhandled = null;
      process.on('unhandledRejection', err => { unhandled = err; });
      const { extractTar } = await import(${JSON.stringify(safeTarUrl)});
      let errMsg = '';
      try {
        await extractTar(${JSON.stringify(badZst)}, 'zstd-without-long', ['node_modules']);
      } catch (err) {
        errMsg = String(err?.message || err);
      }
      await new Promise(r => setTimeout(r, 100));
      await extractTar(${JSON.stringify(goodZst)}, 'zstd-without-long', ['node_modules']);
      console.log(JSON.stringify({ errMsg, unhandled: unhandled ? String(unhandled) : null }));
    `
    const res = await new Promise((resolve, reject) => {
      const child = spawn(process.execPath, ['--input-type=module', '-e', script], {
        env: {...process.env, GITHUB_WORKSPACE: ws, RUNNER_TEMP: tmp},
        stdio: ['ignore', 'pipe', 'pipe'],
      })
      let stdout = ''
      let stderr = ''
      child.stdout.on('data', d => { stdout += d.toString() })
      child.stderr.on('data', d => { stderr += d.toString() })
      child.on('error', reject)
      child.on('close', status => resolve({status, stdout, stderr}))
    })
    assert.equal(res.status, 0, res.stderr + res.stdout)
    const out = JSON.parse(res.stdout.trim())
    assert.equal(out.unhandled, null, `unexpected unhandledRejection: ${out.unhandled}`)
    assert.match(out.errMsg, /escapes declared cache paths/)
    assert.equal(fs.existsSync(path.join(root, 'escape.txt')), false)
    assert.equal(fs.readFileSync(path.join(ws, 'node_modules/ok.txt'), 'utf8'), 'zstd-ok')
  })

  it('ignores GNU ustar prefix bytes and handles duplicate entry type overwrites safely', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const tmp = path.join(root, 'tmp')
    fs.mkdirSync(ws)
    fs.mkdirSync(tmp)
    const bin = noZstdPath(tmp)

    const archive = buildTarGzBytes([
      // GNU tar ("ustar ") stores atime at byte 345, not a POSIX prefix.
      {name: 'node_modules/gnu.txt', content: 'gnu-ok', magic: 'ustar ', version: ' \0', atimeField: '1700000000\0'},
      // POSIX ustar ("ustar\0") still honors prefix at byte 345.
      {name: 'posix.txt', content: 'posix-ok', magic: 'ustar\0', version: '00', prefix: 'node_modules'},
      // Duplicate overwrites across entry types (symlink->file, hardlink->file, file->symlink).
      {name: 'node_modules/base.txt', content: 'base'},
      {name: 'node_modules/s2f', type: '2', linkname: 'base.txt'},
      {name: 'node_modules/s2f', content: 'now-a-file'},
      {name: 'node_modules/h2f', type: '1', linkname: 'node_modules/base.txt'},
      {name: 'node_modules/h2f', content: 'hard-now-file'},
      {name: 'node_modules/f2s', content: 'temp-file'},
      {name: 'node_modules/f2s', type: '2', linkname: 'base.txt'},
    ])

    const hit = await runV1Restore(archive, ['node_modules'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      PATH: bin,
    })
    assert.equal(hit, 'k-1')
    assert.equal(fs.readFileSync(path.join(ws, 'node_modules/gnu.txt'), 'utf8'), 'gnu-ok')
    assert.equal(fs.readFileSync(path.join(ws, 'node_modules/posix.txt'), 'utf8'), 'posix-ok')
    assert.equal(fs.lstatSync(path.join(ws, 'node_modules/s2f')).isFile(), true)
    assert.equal(fs.readFileSync(path.join(ws, 'node_modules/s2f'), 'utf8'), 'now-a-file')
    assert.equal(fs.lstatSync(path.join(ws, 'node_modules/h2f')).isFile(), true)
    assert.equal(fs.readFileSync(path.join(ws, 'node_modules/h2f'), 'utf8'), 'hard-now-file')
    assert.equal(fs.lstatSync(path.join(ws, 'node_modules/f2s')).isSymbolicLink(), true)
    assert.equal(fs.readlinkSync(path.join(ws, 'node_modules/f2s')), 'base.txt')
  })

  it('uses case-insensitive path comparisons when running on win32', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const home = path.join(root, 'home')
    const tmp = path.join(root, 'tmp')
    const marker = path.join(tmp, 'runherd-cache')
    fs.mkdirSync(ws)
    fs.mkdirSync(home)
    fs.mkdirSync(tmp)

    const collisionArchive = path.join(root, 'collision.tgz')
    fs.writeFileSync(collisionArchive, buildTarGzBytes([
      {name: 'node_modules/Sub', type: '2', linkname: 'other'},
      {name: 'node_modules/sub/child.txt', content: 'pwn'},
    ]))
    const caseHardlinkArchive = path.join(root, 'hardlink.tgz')
    fs.writeFileSync(caseHardlinkArchive, buildTarGzBytes([
      {name: 'node_modules/target.txt', content: 'hello'},
      {name: 'node_modules/link.txt', type: '1', linkname: 'NODE_MODULES/TARGET.TXT'},
    ]))

    const safeTarUrl = new URL('../src/safe-tar.js', import.meta.url).href
    const script = `
      import assert from 'node:assert/strict';
      Object.defineProperty(process, 'platform', { value: 'win32', configurable: true });
      const { buildAllowedRoots, resolveArchiveMember, extractTar } = await import(${JSON.stringify(safeTarUrl)});
      const roots = buildAllowedRoots(['node_modules', 'dist/*.js', '~/.npm', ${JSON.stringify(marker.toUpperCase())}], {
        workspace: ${JSON.stringify(ws)},
        home: ${JSON.stringify(home)},
        marker: ${JSON.stringify(marker)},
      });
      const m1 = resolveArchiveMember('NODE_MODULES/Pkg/Index.js', roots);
      assert.equal(m1.rel, 'Pkg/Index.js');
      const m2 = resolveArchiveMember('DIST/APP.JS', roots);
      assert.equal(m2.rel, 'APP.JS');
      const m3 = resolveArchiveMember('../../../users/runner/.NPM/pkg.tgz', roots);
      assert.equal(m3.rel, 'pkg.tgz');
      const m4 = resolveArchiveMember(${JSON.stringify(marker)}, roots);
      assert.equal(m4.root.isMarker, true);
      await assert.rejects(
        () => extractTar(${JSON.stringify(collisionArchive)}, 'gzip', ['node_modules']),
        /traverses non-directory/,
      );
      await extractTar(${JSON.stringify(caseHardlinkArchive)}, 'gzip', ['node_modules']);
      console.log('ok');
    `
    const res = await new Promise((resolve, reject) => {
      const child = spawn(process.execPath, ['--input-type=module', '-e', script], {
        env: {...process.env, GITHUB_WORKSPACE: ws, RUNNER_TEMP: tmp, HOME: home},
        stdio: ['ignore', 'pipe', 'pipe'],
      })
      let stdout = ''
      let stderr = ''
      child.stdout.on('data', d => { stdout += d.toString() })
      child.stderr.on('data', d => { stderr += d.toString() })
      child.on('error', reject)
      child.on('close', status => resolve({status, stdout, stderr}))
    })
    assert.equal(res.status, 0, res.stderr + res.stdout)
    assert.equal(res.stdout.trim(), 'ok')
    assert.equal(fs.readFileSync(path.join(ws, 'node_modules/link.txt'), 'utf8'), 'hello')
  })

  it('maps cross-depth standard home prefixes strictly within declared ~/ roots', async () => {
    const root = makeTemp()
    const home = path.join(root, 'custom-home')
    const ws = path.join(root, 'ws')
    const tmp = path.join(root, 'tmp')
    fs.mkdirSync(home)
    fs.mkdirSync(ws)
    fs.mkdirSync(tmp)
    const bin = noZstdPath(tmp)

    const archive = buildTarGzBytes([
      {name: '../../../home/runner/.npm/from-linux.tgz', content: 'linux'},
      {name: '../../../Users/alice/.npm/from-mac.tgz', content: 'mac'},
      {name: '../../../root/.npm/from-root.tgz', content: 'root'},
      {name: '../../../github/home/.npm/from-gha.tgz', content: 'gha'},
      {name: '../../home/runner/.cache/go/item.bin', content: 'go-cache'},
      {name: '../../../../.npm/direct.tgz', content: 'direct'},
    ])
    const hit = await runV1Restore(archive, ['~/.npm', '~/.cache/go'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      HOME: home,
      PATH: bin,
    })
    assert.equal(hit, 'k-1')
    assert.equal(fs.readFileSync(path.join(home, '.npm/from-linux.tgz'), 'utf8'), 'linux')
    assert.equal(fs.readFileSync(path.join(home, '.npm/from-mac.tgz'), 'utf8'), 'mac')
    assert.equal(fs.readFileSync(path.join(home, '.npm/from-root.tgz'), 'utf8'), 'root')
    assert.equal(fs.readFileSync(path.join(home, '.npm/from-gha.tgz'), 'utf8'), 'gha')
    assert.equal(fs.readFileSync(path.join(home, '.cache/go/item.bin'), 'utf8'), 'go-cache')
    assert.equal(fs.readFileSync(path.join(home, '.npm/direct.tgz'), 'utf8'), 'direct')

    const badCases = [
      {label: 'undeclared ~/.ssh', name: '../../../home/runner/.ssh/id_rsa', declared: ['~/.npm']},
      {label: 'dotdot escape out of homeRel', name: '../../../home/runner/.npm/../.ssh/id_rsa', declared: ['~/.npm']},
      {label: 'missing user segment under home/', name: '../../../home/.npm/bad.tgz', declared: ['~/.npm']},
      {label: 'non-home github subdir', name: '../../../github/other/.npm/bad.tgz', declared: ['~/.npm']},
      {label: 'non-standard prefix', name: '../../../opt/runner/.npm/bad.tgz', declared: ['~/.npm']},
      {label: 'extra segment after user', name: '../../../home/runner/extra/.npm/bad.tgz', declared: ['~/.npm']},
      {label: 'no ~/ root declared', name: '../../../home/runner/.npm/bad.tgz', declared: ['node_modules']},
      {label: 'absolute path outside current home', name: '/home/other/.npm/bad.tgz', declared: ['~/.npm']},
    ]
    for (const c of badCases) {
      const bad = buildTarGzBytes([{name: c.name, content: 'pwn'}])
      const badHit = await runV1Restore(bad, c.declared, {
        GITHUB_WORKSPACE: ws,
        RUNNER_TEMP: tmp,
        HOME: home,
        PATH: bin,
      })
      assert.equal(badHit, undefined, `${c.label} should be rejected`)
    }
  })

  it('supports safe relative cross-root symlinks and top-level symlinks to declared roots', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const home = path.join(root, 'home')
    const tmp = path.join(root, 'tmp')
    fs.mkdirSync(ws)
    fs.mkdirSync(home)
    fs.mkdirSync(tmp)
    const bin = noZstdPath(tmp)

    // Cross-root relative symlinks between two declared workspace roots + top-level symlink.
    const archive = buildTarGzBytes([
      {name: 'packages/shared/index.js', content: 'export const ok = 1\n'},
      {name: 'apps/web/node_modules/shared', type: '2', linkname: '../../../packages/shared'},
      {name: 'apps/web/node_modules/shared-idx', type: '2', linkname: '../../../packages/shared/index.js'},
      {name: 'current', type: '2', linkname: 'packages/shared'},
    ])
    const hit = await runV1Restore(archive, ['packages/shared', 'apps/web/node_modules', 'current'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      HOME: home,
      PATH: bin,
    })
    assert.equal(hit, 'k-1')
    assert.equal(fs.readlinkSync(path.join(ws, 'apps/web/node_modules/shared')), '../../../packages/shared')
    assert.equal(fs.readFileSync(path.join(ws, 'apps/web/node_modules/shared/index.js'), 'utf8'), 'export const ok = 1\n')
    assert.equal(fs.readFileSync(path.join(ws, 'apps/web/node_modules/shared-idx'), 'utf8'), 'export const ok = 1\n')
    assert.equal(fs.lstatSync(path.join(ws, 'current')).isSymbolicLink(), true)
    assert.equal(fs.readFileSync(path.join(ws, 'current/index.js'), 'utf8'), 'export const ok = 1\n')

    // Cross-root relative symlink between two declared ~/ roots and into a matching glob root entry.
    const homeArchive = buildTarGzBytes([
      {name: '../../../.cache/b/item.txt', content: 'home-shared'},
      {name: '../../../.cache/a/link', type: '2', linkname: '../b/item.txt'},
      {name: 'dist/app.js', content: 'app'},
      {name: 'a/app-link', type: '2', linkname: '../dist/app.js'},
    ])
    const hit2 = await runV1Restore(homeArchive, ['~/.cache/a', '~/.cache/b', 'a', 'dist/*.js'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      HOME: home,
      PATH: bin,
    })
    assert.equal(hit2, 'k-1')
    assert.equal(fs.readFileSync(path.join(home, '.cache/a/link'), 'utf8'), 'home-shared')
    assert.equal(fs.readFileSync(path.join(ws, 'a/app-link'), 'utf8'), 'app')
  })

  it('rejects unsafe, absolute, cyclic, workspace, marker, glob-prefix, and pre-existing cross-root symlinks', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const tmp = path.join(root, 'tmp')
    const outside = path.join(root, 'outside')
    const markerFile = path.join(tmp, 'runherd-cache')
    fs.mkdirSync(path.join(ws, 'existing-dir'), {recursive: true})
    fs.mkdirSync(path.join(ws, 'realdir'), {recursive: true})
    fs.mkdirSync(outside, {recursive: true})
    fs.mkdirSync(tmp, {recursive: true})
    fs.symlinkSync(path.join(ws, 'realdir'), path.join(ws, 'alias-link'))
    fs.symlinkSync(path.join(ws, 'nonexistent'), path.join(ws, 'dangling-root'))
    const bin = noZstdPath(tmp)

    const cases = [
      {
        label: 'absolute cross-root symlink',
        declared: ['a', 'b'],
        entries: [
          {name: 'b/f', content: 'x'},
          {name: 'a/link', type: '2', linkname: path.join(ws, 'b/f')},
        ],
      },
      {
        label: 'absolute top-level symlink',
        declared: ['sym', 'b'],
        entries: [{name: 'sym', type: '2', linkname: path.join(ws, 'b')}],
      },
      {
        label: 'top-level symlink pointing to itself',
        declared: ['sym', 'b'],
        entries: [{name: 'sym', type: '2', linkname: 'sym'}],
      },
      {
        label: 'top-level symlink replacing existing directory',
        declared: ['existing-dir', 'b'],
        entries: [{name: 'existing-dir', type: '2', linkname: 'b'}],
      },
      {
        label: 'top-level symlink replacing pre-existing symlink',
        declared: ['alias-link', 'b'],
        entries: [{name: 'alias-link', type: '2', linkname: 'b'}],
      },
      {
        label: 'top-level symlink replacing dangling symlink',
        declared: ['dangling-root', 'b'],
        entries: [{name: 'dangling-root', type: '2', linkname: 'b'}],
      },
      {
        label: 'cross-root symlink targeting pre-existing symlink root',
        declared: ['a', 'alias-link'],
        entries: [{name: 'a/link', type: '2', linkname: '../alias-link/f'}],
      },
      {
        label: 'cross-root symlink targeting workspace root',
        declared: ['.', 'a'],
        entries: [{name: 'a/link', type: '2', linkname: '..'}],
      },
      {
        label: 'cross-root symlink targeting marker file',
        declared: ['a', markerFile],
        entries: [{name: 'a/link', type: '2', linkname: path.relative(path.join(ws, 'a'), markerFile)}],
      },
      {
        label: 'cross-root symlink targeting glob prefix dir',
        declared: ['a', 'dist/*.js'],
        entries: [{name: 'a/link', type: '2', linkname: '../dist'}],
      },
      {
        label: 'cross-root symlink targeting non-matching file under glob root',
        declared: ['a', 'dist/*.js'],
        entries: [{name: 'a/link', type: '2', linkname: '../dist/secret.txt'}],
      },
      {
        label: 'chained cross-root symlink escape',
        declared: ['a', 'b'],
        entries: [
          {name: 'a/s1', type: '2', linkname: '../b/s2'},
          {name: 'b/s2', type: '2', linkname: '../../outside/secret'},
        ],
      },
      {
        label: 'intermediate archived symlink escape across roots',
        declared: ['a', 'b'],
        entries: [
          {name: 'a/s1', type: '2', linkname: '../b/sub/file'},
          {name: 'b/sub', type: '2', linkname: '../../outside'},
        ],
      },
      {
        label: 'mutual top-level symlink cycle',
        declared: ['ca', 'cb'],
        entries: [
          {name: 'ca', type: '2', linkname: 'cb'},
          {name: 'cb', type: '2', linkname: 'ca'},
        ],
      },
    ]

    for (const c of cases) {
      const archive = buildTarGzBytes(c.entries)
      const hit = await runV1Restore(archive, c.declared, {
        GITHUB_WORKSPACE: ws,
        RUNNER_TEMP: tmp,
        PATH: bin,
      })
      assert.equal(hit, undefined, `${c.label} should be rejected`)
    }
    assert.equal(fs.statSync(path.join(ws, 'existing-dir')).isDirectory(), true)
    assert.equal(fs.lstatSync(path.join(ws, 'alias-link')).isSymbolicLink(), true)
    assert.equal(fs.lstatSync(path.join(ws, 'dangling-root')).isSymbolicLink(), true)
  })
})

describe('B-M39 whitespace in workspace and runner temp (via dist/cache.js)', () => {
  it('saveCache and restoreCache work with spaces in paths', async () => {
    let stored = null
    const server = http.createServer((req, res) => {
      const chunks = []
      req.on('data', c => chunks.push(c))
      req.on('end', () => {
        if (req.url.endsWith('/_apis/artifactcache/caches') && req.method === 'POST') {
          res.writeHead(200, {'Content-Type': 'application/json'})
          res.end(JSON.stringify({cacheId: 1}))
        } else if (req.url.includes('/_apis/artifactcache/caches/1') && req.method === 'PATCH') {
          stored = Buffer.concat(chunks)
          res.writeHead(200, {'Content-Type': 'application/json'})
          res.end('{}')
        } else if (req.url.includes('/_apis/artifactcache/caches/1') && req.method === 'POST') {
          res.writeHead(200, {'Content-Type': 'application/json'})
          res.end('{}')
        } else if (req.url.startsWith('/_apis/artifactcache/cache?')) {
          const {port} = server.address()
          res.writeHead(200, {'Content-Type': 'application/json'})
          res.end(JSON.stringify({cacheKey: 'space-k', archiveLocation: `http://127.0.0.1:${port}/blob`}))
        } else if (req.url === '/blob') {
          res.writeHead(200, {'Content-Length': stored.length})
          res.end(stored)
        } else {
          res.writeHead(404)
          res.end()
        }
      })
    })
    await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
    try {
      const {port} = server.address()
      const root = makeTemp('rh space test ')
      const ws = path.join(root, 'my workspace')
      const tmp = path.join(root, 'my temp')
      fs.mkdirSync(path.join(ws, 'node_modules'), {recursive: true})
      fs.writeFileSync(path.join(ws, 'node_modules/hello.txt'), 'world')
      fs.mkdirSync(tmp)
      const env = {
        ACTIONS_CACHE_URL: `http://127.0.0.1:${port}/`,
        ACTIONS_RESULTS_URL: undefined,
        ACTIONS_RUNTIME_TOKEN: 'tok',
        GITHUB_SERVER_URL: 'https://ghes.example',
        GITHUB_WORKSPACE: ws,
        RUNNER_TEMP: tmp,
      }
      const prevCwd = process.cwd()
      process.chdir(ws)
      try {
        await withEnv(env, async () => {
          const id = await saveCache(['node_modules'], 'space-k')
          assert.equal(id, 1)
          fs.rmSync(path.join(ws, 'node_modules'), {recursive: true})
          const hit = await restoreCache(['node_modules'], 'space-k')
          assert.equal(hit, 'space-k')
        })
      } finally {
        process.chdir(prevCwd)
      }
      assert.equal(fs.readFileSync(path.join(ws, 'node_modules/hello.txt'), 'utf8'), 'world')
    } finally {
      server.closeAllConnections?.()
      await new Promise(resolve => server.close(resolve))
    }
  })
})

describe('S-H4 / B-M30 / B-M31 / B-M32 / B-M41 volumes.js', () => {
  it('only allows non-symlinked directories strictly under the real workspace', () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const outside = path.join(root, 'outside')
    fs.mkdirSync(path.join(ws, 'good'), {recursive: true})
    fs.mkdirSync(path.join(ws, 'parent'), {recursive: true})
    fs.mkdirSync(outside, {recursive: true})
    fs.symlinkSync(outside, path.join(ws, 'top-link'))
    fs.symlinkSync(outside, path.join(ws, 'parent', 'mid-link'))

    withEnv({RUNHERD_URL: 'http://127.0.0.1:1', GITHUB_WORKSPACE: ws}, () => {
      const got = volumePaths([
        'good',
        'top-link',
        'parent/mid-link/child',
        '~/.npm',
        outside,
        '../outside',
      ])
      assert.deepEqual(got, ['good'])
      assert.deepEqual(volumePaths(['.']), [])
    })
  })

  it('excludes volumes overlapping globs (M30) and caps deterministically at MAX_VOLUMES (M32)', () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    fs.mkdirSync(ws)

    withEnv({RUNHERD_URL: 'http://127.0.0.1:1', GITHUB_WORKSPACE: ws}, () => {
      assert.deepEqual(volumePaths(['node_modules', '**/package.json']), [])
      assert.deepEqual(volumePaths(['node_modules', 'node_*']), [])
      assert.deepEqual(volumePaths(['node_modules', 'node_modules/*.js']), [])
      assert.deepEqual(volumePaths(['node_modules', 'dist/*.js']), ['node_modules'])
      assert.deepEqual(volumePaths(['node_modules', 'dat?']), ['node_modules'])
      assert.deepEqual(volumePaths(['node_modules', './node_modules']), [])
      assert.deepEqual(volumePaths(['node_modules', '# node_modules']), ['node_modules'])

      const many = Array.from({length: 15}, (_, i) => `dir-${i}`)
      assert.deepEqual(volumePaths(many), many.slice(0, MAX_VOLUMES))
      assert.equal(MAX_VOLUMES, 12)
    })
  })

  it('times out unresponsive volume helper requests (M31)', async () => {
    const server = http.createServer(() => {})
    await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
    try {
      const {port} = server.address()
      const root = makeTemp()
      const ws = path.join(root, 'ws')
      fs.mkdirSync(ws)
      await withEnv(
        {RUNHERD_URL: `http://127.0.0.1:${port}`, GITHUB_WORKSPACE: ws, ACTIONS_RUNTIME_TOKEN: 'tok'},
        async () => {
          await assert.rejects(() => restoreVolume('a', 'k', [], false, 150), /did not finish within/)
          await assert.rejects(() => saveVolume('a', 'k', 150), /did not finish within/)
        },
      )
    } finally {
      server.closeAllConnections?.()
      await new Promise(resolve => server.close(resolve))
    }
  })
})

describe('Low fixes and restore/save integration', () => {
  it('Low: cache-hit is case-sensitive on Runherd (matching DB collation)', async () => {
    const server = http.createServer((req, res) => {
      req.resume()
      req.on('end', () => {
        if (req.url === '/_runherd/volumes/restore') {
          res.writeHead(200, {'Content-Type': 'application/json'})
          res.end(JSON.stringify({hit: true, matched_key: 'foo', size: 1024}))
        } else {
          res.writeHead(204)
          res.end()
        }
      })
    })
    await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
    try {
      const {port} = server.address()
      const root = makeTemp()
      const ws = path.join(root, 'ws')
      const tmp = path.join(root, 'tmp')
      fs.mkdirSync(ws)
      fs.mkdirSync(tmp)
      const outFile = path.join(tmp, 'out')
      const stateFile = path.join(tmp, 'state')
      fs.writeFileSync(outFile, '')
      fs.writeFileSync(stateFile, '')
      const res = await runAction('dist/restore.js', {
        RUNHERD_URL: `http://127.0.0.1:${port}`,
        ACTIONS_CACHE_URL: `http://127.0.0.1:${port}/`,
        ACTIONS_RUNTIME_TOKEN: 'tok',
        GITHUB_SERVER_URL: 'https://ghes.example',
        GITHUB_WORKSPACE: ws,
        RUNNER_TEMP: tmp,
        GITHUB_OUTPUT: outFile,
        GITHUB_STATE: stateFile,
        INPUT_KEY: 'Foo',
        INPUT_PATH: 'node_modules',
      }, ws)
      assert.equal(res.status, 0, res.stderr + res.stdout)
      assert.equal(parseOutputFile(outFile)['cache-hit'], 'false')
    } finally {
      server.closeAllConnections?.()
      await new Promise(resolve => server.close(resolve))
    }
  })

  it('M29 + M40: save falls back to normal cache on volume failure, skips on already-exists, and uses saved state paths', async () => {
    const savedVolumeCalls = []
    const cacheUploads = []
    const server = http.createServer((req, res) => {
      const chunks = []
      req.on('data', c => chunks.push(c))
      req.on('end', () => {
        const body = Buffer.concat(chunks)
        if (req.url === '/_runherd/volumes/save') {
          const q = JSON.parse(body.toString())
          const name = path.basename(q.path)
          savedVolumeCalls.push(name)
          if (name === 'boom') {
            res.writeHead(500, {'Content-Type': 'application/json'})
            res.end(JSON.stringify({code: 'internal', message: 'mkfs.erofs failed'}))
          } else if (name === 'softfail') {
            res.writeHead(200, {'Content-Type': 'application/json'})
            res.end(JSON.stringify({saved: false, message: 'unable to finalize'}))
          } else if (name === 'exists') {
            res.writeHead(200, {'Content-Type': 'application/json'})
            res.end(JSON.stringify({saved: false, message: 'there is a volume with this key already'}))
          }
          return
        }
        if (req.url.endsWith('/_apis/artifactcache/caches') && req.method === 'POST') {
          cacheUploads.push(JSON.parse(body.toString()))
          res.writeHead(200, {'Content-Type': 'application/json'})
          res.end(JSON.stringify({cacheId: 1}))
          return
        }
        if (req.url.includes('/_apis/artifactcache/caches/1') && (req.method === 'PATCH' || req.method === 'POST')) {
          res.writeHead(200, {'Content-Type': 'application/json'})
          res.end('{}')
          return
        }
        res.writeHead(404)
        res.end('{}')
      })
    })
    await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
    try {
      const {port} = server.address()
      const root = makeTemp()
      const ws = path.join(root, 'ws')
      const tmp = path.join(root, 'tmp')
      fs.mkdirSync(tmp)
      for (const name of ['boom', 'softfail', 'exists']) {
        fs.mkdirSync(path.join(ws, name), {recursive: true})
        fs.writeFileSync(path.join(ws, name, 'file'), name)
      }
      const state = JSON.stringify({
        key: 'k-1',
        paths: ['boom', 'softfail', 'exists'],
        volumes: {},
        unfit: [],
        rest: ['boom', 'softfail', 'exists'],
        restKey: undefined,
      })
      const res = await runAction('dist/save.js', {
        RUNHERD_URL: `http://127.0.0.1:${port}`,
        ACTIONS_CACHE_URL: `http://127.0.0.1:${port}/`,
        ACTIONS_RUNTIME_TOKEN: 'tok',
        GITHUB_SERVER_URL: 'https://ghes.example',
        GITHUB_WORKSPACE: ws,
        RUNNER_TEMP: tmp,
        STATE_found: state,
      }, ws)
      assert.equal(res.status, 0, res.stderr + res.stdout)
      assert.deepEqual(savedVolumeCalls.sort(), ['boom', 'exists', 'softfail'])
      assert.equal(cacheUploads.length, 1)
      assert.match(res.stdout, /Cache saved with key: k-1/)
      assert.match(res.stdout, /boom was not saved: mkfs\.erofs failed/)
      assert.match(res.stdout, /softfail was not saved: unable to finalize/)
      assert.match(res.stdout, /exists was not saved: there is a volume with this key already/)
    } finally {
      server.closeAllConnections?.()
      await new Promise(resolve => server.close(resolve))
    }
  })

  it('save.js skips normal cache fallback when volume save reports the entry already exists', async () => {
    for (const message of [
      'the entry exists',
      'entry exists already',
      'this key exists already',
      'another step of this job is saving this key',
      'this key is saved already, or another job is saving it right now',
      'reserved',
      'there is a volume with this key already',
    ]) {
      const savedVolumeCalls = []
      const cacheUploads = []
      const server = http.createServer((req, res) => {
        const chunks = []
        req.on('data', c => chunks.push(c))
        req.on('end', () => {
          const body = Buffer.concat(chunks)
          if (req.url === '/_runherd/volumes/save') {
            savedVolumeCalls.push(JSON.parse(body.toString()))
            res.writeHead(200, {'Content-Type': 'application/json'})
            res.end(JSON.stringify({saved: false, message, already_exists: message === 'reserved'}))
            return
          }
          if (req.url.endsWith('/_apis/artifactcache/caches') && req.method === 'POST') {
            cacheUploads.push(JSON.parse(body.toString()))
            res.writeHead(200, {'Content-Type': 'application/json'})
            res.end(JSON.stringify({cacheId: 1}))
            return
          }
          res.writeHead(404)
          res.end('{}')
        })
      })
      await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
      try {
        const {port} = server.address()
        const root = makeTemp()
        const ws = path.join(root, 'ws')
        const tmp = path.join(root, 'tmp')
        fs.mkdirSync(path.join(ws, 'node_modules'), {recursive: true})
        fs.writeFileSync(path.join(ws, 'node_modules/1'), '1')
        fs.mkdirSync(tmp)
        const res = await runAction('dist/save.js', {
          RUNHERD_URL: `http://127.0.0.1:${port}`,
          ACTIONS_CACHE_URL: `http://127.0.0.1:${port}/`,
          ACTIONS_RUNTIME_TOKEN: 'tok',
          GITHUB_SERVER_URL: 'https://ghes.example',
          GITHUB_WORKSPACE: ws,
          RUNNER_TEMP: tmp,
          STATE_found: JSON.stringify({
            key: 'dup-k',
            paths: ['node_modules'],
            volumes: {},
            unfit: [],
            rest: ['node_modules'],
            restKey: undefined,
          }),
        }, ws)
        assert.equal(res.status, 0, `${message}: ${res.stderr}${res.stdout}`)
        assert.equal(savedVolumeCalls.length, 1, message)
        assert.equal(cacheUploads.length, 0, `${message}: must not repeat save to normal cache`)
        assert.match(res.stdout, new RegExp(`node_modules was not saved: ${message.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}`))
        assert.doesNotMatch(res.stdout, /Cache saved with key:/, message)
      } finally {
        server.closeAllConnections?.()
        await new Promise(resolve => server.close(resolve))
      }
    }
  })

  it('Low: v1 upload failure does not log "Cache saved with key:"', async () => {
    const server = http.createServer((req, res) => {
      req.resume()
      req.on('end', () => {
        if (req.url.endsWith('/_apis/artifactcache/caches') && req.method === 'POST') {
          res.writeHead(200, {'Content-Type': 'application/json'})
          res.end(JSON.stringify({cacheId: 7}))
        } else if (req.url.includes('/_apis/artifactcache/caches/7')) {
          res.writeHead(500, {'Content-Type': 'application/json'})
          res.end(JSON.stringify({message: 'disk full'}))
        } else {
          res.writeHead(404)
          res.end('{}')
        }
      })
    })
    await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
    try {
      const {port} = server.address()
      const root = makeTemp()
      const ws = path.join(root, 'ws')
      const tmp = path.join(root, 'tmp')
      fs.mkdirSync(path.join(ws, 'data'), {recursive: true})
      fs.writeFileSync(path.join(ws, 'data/f'), 'hello')
      fs.mkdirSync(tmp)
      const res = await runAction('dist/save.js', {
        ACTIONS_CACHE_URL: `http://127.0.0.1:${port}/`,
        ACTIONS_RUNTIME_TOKEN: 'tok',
        GITHUB_SERVER_URL: 'https://ghes.example',
        GITHUB_WORKSPACE: ws,
        RUNNER_TEMP: tmp,
        STATE_found: JSON.stringify({
          key: 'v1-fail',
          paths: ['dat?'],
          volumes: {},
          unfit: [],
          rest: ['dat?'],
          restKey: undefined,
        }),
      }, ws)
      assert.equal(res.status, 0, res.stderr)
      assert.match(res.stdout, /Failed to save:/)
      assert.doesNotMatch(res.stdout, /Cache saved with key:/)
    } finally {
      server.closeAllConnections?.()
      await new Promise(resolve => server.close(resolve))
    }
  })

  it('Low: constructor/toString directory names are not dropped by prototype lookup', async () => {
    const server = http.createServer((req, res) => {
      req.resume()
      req.on('end', () => {
        if (req.url === '/_runherd/volumes/restore') {
          res.writeHead(200, {'Content-Type': 'application/json'})
          res.end(JSON.stringify({hit: false}))
        } else {
          res.writeHead(204)
          res.end()
        }
      })
    })
    await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
    try {
      const {port} = server.address()
      const root = makeTemp()
      const ws = path.join(root, 'ws')
      const tmp = path.join(root, 'tmp')
      fs.mkdirSync(ws)
      fs.mkdirSync(tmp)
      const outFile = path.join(tmp, 'out')
      const stateFile = path.join(tmp, 'state')
      fs.writeFileSync(outFile, '')
      fs.writeFileSync(stateFile, '')
      const res = await runAction('dist/restore.js', {
        RUNHERD_URL: `http://127.0.0.1:${port}`,
        ACTIONS_CACHE_URL: `http://127.0.0.1:${port}/`,
        ACTIONS_RUNTIME_TOKEN: 'tok',
        GITHUB_SERVER_URL: 'https://ghes.example',
        GITHUB_WORKSPACE: ws,
        RUNNER_TEMP: tmp,
        GITHUB_OUTPUT: outFile,
        GITHUB_STATE: stateFile,
        INPUT_KEY: 'proto-key',
        INPUT_PATH: 'constructor\ntoString',
      }, ws)
      assert.equal(res.status, 0, res.stderr + res.stdout)
      const saved = JSON.parse(parseOutputFile(stateFile).found)
      assert.deepEqual(saved.rest, ['constructor', 'toString'])
      assert.deepEqual(saved.paths, ['constructor', 'toString'])
    } finally {
      server.closeAllConnections?.()
      await new Promise(resolve => server.close(resolve))
    }
  })

  it('B-M41: save.js does not call volume helper for top-level symlink directory', async () => {
    const volumeCalls = []
    const server = http.createServer((req, res) => {
      req.resume()
      req.on('end', () => {
        if (req.url === '/_runherd/volumes/save') {
          volumeCalls.push(req.url)
          res.writeHead(200, {'Content-Type': 'application/json'})
          res.end(JSON.stringify({saved: true, size: 100}))
        } else if (req.url.endsWith('/_apis/artifactcache/caches') && req.method === 'POST') {
          res.writeHead(200, {'Content-Type': 'application/json'})
          res.end(JSON.stringify({cacheId: 2}))
        } else if (req.url.includes('/_apis/artifactcache/caches/2')) {
          res.writeHead(200, {'Content-Type': 'application/json'})
          res.end('{}')
        } else {
          res.writeHead(404)
          res.end('{}')
        }
      })
    })
    await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
    try {
      const {port} = server.address()
      const root = makeTemp()
      const ws = path.join(root, 'ws')
      const tmp = path.join(root, 'tmp')
      const target = path.join(root, 'real-dir')
      fs.mkdirSync(ws)
      fs.mkdirSync(tmp)
      fs.mkdirSync(target)
      fs.writeFileSync(path.join(target, 'x'), 'y')
      fs.symlinkSync(target, path.join(ws, 'linked'))
      const res = await runAction('dist/save.js', {
        RUNHERD_URL: `http://127.0.0.1:${port}`,
        ACTIONS_CACHE_URL: `http://127.0.0.1:${port}/`,
        ACTIONS_RUNTIME_TOKEN: 'tok',
        GITHUB_SERVER_URL: 'https://ghes.example',
        GITHUB_WORKSPACE: ws,
        RUNNER_TEMP: tmp,
        STATE_found: JSON.stringify({
          key: 'sym-k',
          paths: ['linked'],
          volumes: {},
          unfit: [],
          rest: ['linked'],
          restKey: undefined,
        }),
      }, ws)
      assert.equal(res.status, 0, res.stderr + res.stdout)
      assert.equal(volumeCalls.length, 0)
      assert.match(res.stdout, /Cache saved with key: sym-k/)
    } finally {
      server.closeAllConnections?.()
      await new Promise(resolve => server.close(resolve))
    }
  })
})

describe('B-M42 lookup-only metadata header & B-M28 scope-aware priority', () => {
  const readJSON = req =>
    new Promise(resolve => {
      const chunks = []
      req.on('data', c => chunks.push(c))
      req.on('end', () => resolve(chunks.length ? JSON.parse(Buffer.concat(chunks).toString()) : {}))
    })

  const runRestore = async ({env, handler, wsSetup}) => {
    const server = http.createServer(handler)
    await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
    try {
      const {port} = server.address()
      const root = makeTemp()
      const ws = path.join(root, 'ws')
      const tmp = path.join(root, 'tmp')
      fs.mkdirSync(ws)
      fs.mkdirSync(tmp)
      wsSetup?.(ws)
      const outFile = path.join(tmp, 'out')
      const stateFile = path.join(tmp, 'state')
      fs.writeFileSync(outFile, '')
      fs.writeFileSync(stateFile, '')
      const baseEnv = {
        ACTIONS_RUNTIME_TOKEN: 'tok',
        GITHUB_WORKSPACE: ws,
        RUNNER_TEMP: tmp,
        GITHUB_OUTPUT: outFile,
        GITHUB_STATE: stateFile,
      }
      const res = await runAction('dist/restore.js', {...baseEnv, ...env(port)}, ws)
      assert.equal(res.status, 0, res.stderr + res.stdout)
      return {
        res,
        outputs: parseOutputFile(outFile),
        state: JSON.parse(parseOutputFile(stateFile).found),
        ws,
      }
    } finally {
      server.closeAllConnections?.()
      await new Promise(resolve => server.close(resolve))
    }
  }

  it('B-M42: sends X-Runherd-Lookup-Only on Runherd v2/v1 lookup-only without download URLs', async () => {
    for (const proto of ['v2', 'v1']) {
      const seen = []
      const {outputs, state} = await runRestore({
        env: port => ({
          RUNHERD_URL: `http://127.0.0.1:${port}`,
          ACTIONS_RUNTIME_TOKEN: 'tok',
          ...(proto === 'v2'
            ? {ACTIONS_CACHE_SERVICE_V2: 'true', ACTIONS_RESULTS_URL: `http://127.0.0.1:${port}/`}
            : {ACTIONS_CACHE_URL: `http://127.0.0.1:${port}/`, GITHUB_SERVER_URL: 'https://ghes.example'}),
          INPUT_KEY: 'exact-k',
          INPUT_PATH: 'dist/*.js',
          'INPUT_LOOKUP-ONLY': 'true',
        }),
        handler: async (req, res) => {
          const body = await readJSON(req)
          seen.push({method: req.method, url: req.url, lookup: req.headers['x-runherd-lookup-only'], body})
          res.writeHead(200, {'Content-Type': 'application/json'})
          if (proto === 'v2') {
            res.end(JSON.stringify({ok: true, matched_key: 'exact-k', scope: 'refs/heads/main'}))
          } else {
            res.end(JSON.stringify({cacheKey: 'exact-k', scope: 'refs/heads/main'}))
          }
        },
      })
      assert.equal(seen.length, 1, proto)
      assert.equal(seen[0].lookup, '1', proto)
      assert.equal(outputs['cache-hit'], 'true', proto)
      assert.equal(state.restKey, 'exact-k', proto)
    }
  })

  it('B-M42: omits X-Runherd-Lookup-Only when RUNHERD_URL is absent (external servers)', async () => {
    for (const proto of ['v2', 'v1']) {
      const seen = []
      const {outputs} = await runRestore({
        env: port => ({
          ...(proto === 'v2'
            ? {ACTIONS_CACHE_SERVICE_V2: 'true', ACTIONS_RESULTS_URL: `http://127.0.0.1:${port}/`}
            : {ACTIONS_CACHE_URL: `http://127.0.0.1:${port}/`, GITHUB_SERVER_URL: 'https://ghes.example'}),
          INPUT_KEY: 'ext-k',
          INPUT_PATH: 'dist/*.js',
          'INPUT_LOOKUP-ONLY': 'true',
        }),
        handler: async (req, res) => {
          req.resume()
          req.on('end', () => {
            seen.push({url: req.url, lookup: req.headers['x-runherd-lookup-only']})
            res.writeHead(200, {'Content-Type': 'application/json'})
            if (proto === 'v2') {
              res.end(JSON.stringify({ok: true, matched_key: 'ext-k', signed_download_url: 'http://127.0.0.1/unused'}))
            } else {
              // Without RUNHERD_URL, v1 keeps upstream behavior requiring archiveLocation.
              res.end(JSON.stringify({cacheKey: 'ext-k'}))
            }
          })
        },
      })
      assert.equal(seen.length, 1, proto)
      assert.equal(seen[0].lookup, undefined, proto)
      assert.equal(outputs['cache-hit'], proto === 'v2' ? 'true' : undefined, proto)
    }
  })

  it('keeps a populated directory on the normal cache path after the first miss', async () => {
    const requests = []
    const {state, ws} = await runRestore({
      wsSetup: ws => {
        fs.mkdirSync(path.join(ws, 'populated'))
        fs.writeFileSync(path.join(ws, 'populated', 'before'), 'preserve')
      },
      env: port => ({
        RUNHERD_URL: `http://127.0.0.1:${port}`,
        ACTIONS_CACHE_SERVICE_V2: 'true',
        ACTIONS_RESULTS_URL: `http://127.0.0.1:${port}/`,
        INPUT_KEY: 'first',
        INPUT_PATH: 'populated',
      }),
      handler: async (req, res) => {
        await readJSON(req)
        requests.push(req.url)
        res.writeHead(200, {'Content-Type': 'application/json'})
        res.end('{"ok":false}')
      },
    })
    assert.deepEqual(state.unfit, ['populated'])
    assert.deepEqual(state.rest, ['populated'])
    assert.equal(requests.length, 1)
    assert.match(requests[0], /\/GetCacheEntryDownloadURL$/)
    assert.equal(fs.readFileSync(path.join(ws, 'populated', 'before'), 'utf8'), 'preserve')
  })

  it('B-M28: normal exact beats volume prefix respecting branch scope (lookupOnly & restore)', async () => {
    const cases = [
      {
        name: 'pull request base branch has priority over the default branch',
        ref: 'refs/pull/5/merge',
        base: 'release',
        vol: {hit: true, matched_key: 'deps-v1', scope: 'refs/heads/main'},
        norm: {ok: true, matched_key: 'deps-v2', scope: 'refs/heads/release'},
        wantVolume: false,
        wantHit: 'true',
      },
      {
        name: 'same branch: exact normal beats prefix volume',
        ref: 'refs/heads/main',
        vol: {hit: true, matched_key: 'deps-v1', scope: 'refs/heads/main'},
        norm: {ok: true, matched_key: 'deps-v2', scope: 'refs/heads/main'},
        wantVolume: false,
        wantHit: 'true',
      },
      {
        name: 'feature branch volume prefix beats main exact normal',
        ref: 'refs/heads/feature',
        vol: {hit: true, matched_key: 'deps-v1', scope: 'refs/heads/feature'},
        norm: {ok: true, matched_key: 'deps-v2', scope: 'refs/heads/main'},
        wantVolume: true,
        wantHit: 'false',
      },
      {
        name: 'feature branch exact normal beats main volume prefix',
        ref: 'refs/heads/feature',
        vol: {hit: true, matched_key: 'deps-v1', scope: 'refs/heads/main'},
        norm: {ok: true, matched_key: 'deps-v2', scope: 'refs/heads/feature'},
        wantVolume: false,
        wantHit: 'true',
      },
      {
        name: 'own repo volume prefix beats shared repo exact normal',
        ref: 'refs/heads/main',
        vol: {hit: true, matched_key: 'deps-v1', scope: 'refs/heads/main'},
        norm: {ok: true, matched_key: 'deps-v2', scope: ''},
        wantVolume: true,
        wantHit: 'false',
      },
      {
        name: 'shared repo exact normal beats shared repo volume prefix',
        ref: 'refs/heads/main',
        vol: {hit: true, matched_key: 'deps-v1', scope: ''},
        norm: {ok: true, matched_key: 'deps-v2', scope: ''},
        wantVolume: false,
        wantHit: 'true',
      },
      {
        name: 'legacy volume without scope is not overridden',
        ref: 'refs/heads/feature',
        vol: {hit: true, matched_key: 'deps-v1'},
        norm: {ok: true, matched_key: 'deps-v2', scope: 'refs/heads/main'},
        wantVolume: true,
        wantHit: 'false',
      },
      {
        name: 'prefix-only normal match does not beat volume prefix',
        ref: 'refs/heads/main',
        vol: {hit: true, matched_key: 'deps-v1', scope: 'refs/heads/main'},
        norm: {ok: true, matched_key: 'deps-v1b', scope: 'refs/heads/main'},
        wantVolume: true,
        wantHit: 'false',
      },
    ]

    for (const tc of cases) {
      for (const lookupOnly of [true, false]) {
        const volCalls = []
        const normCalls = []
        const archive = buildTarGzBytes([{name: 'node_modules/from-normal.txt', content: 'ok'}])
        let port = 0
        const {outputs, state, ws} = await runRestore({
          env: p => {
            port = p
            return {
              RUNHERD_URL: `http://127.0.0.1:${p}`,
              ACTIONS_CACHE_SERVICE_V2: 'true',
              ACTIONS_RESULTS_URL: `http://127.0.0.1:${p}/`,
              GITHUB_REF: tc.ref,
              GITHUB_BASE_REF: tc.base || '',
              INPUT_KEY: 'deps-v2',
              'INPUT_RESTORE-KEYS': 'deps-',
              INPUT_PATH: 'node_modules',
              'INPUT_LOOKUP-ONLY': String(lookupOnly),
            }
          },
          handler: async (req, res) => {
            if (req.url === '/blob/normal') {
              res.writeHead(200, {'Content-Type': 'application/octet-stream', 'Content-Length': archive.length})
              res.end(archive)
              return
            }
            const body = await readJSON(req)
            if (req.url === '/_runherd/volumes/restore') {
              volCalls.push(body)
              res.writeHead(200, {'Content-Type': 'application/json'})
              if (body.lookup_only) {
                res.end(JSON.stringify(tc.vol))
              } else {
                res.end(JSON.stringify({hit: true, matched_key: body.key, scope: tc.vol.scope, size: 1234}))
              }
              return
            }
            if (req.url.endsWith('/GetCacheEntryDownloadURL')) {
              const isLookup = req.headers['x-runherd-lookup-only'] === '1'
              normCalls.push({isLookup, body})
              res.writeHead(200, {'Content-Type': 'application/json'})
              if (isLookup) {
                res.end(JSON.stringify(tc.norm))
              } else {
                res.end(JSON.stringify({...tc.norm, signed_download_url: `http://127.0.0.1:${port}/blob/normal`}))
              }
              return
            }
            res.writeHead(404)
            res.end('{}')
          },
        })
        assert.equal(volCalls[0].lookup_only, true, `${tc.name} (lookupOnly=${lookupOnly})`)
        assert.equal(normCalls[0].isLookup, true, `${tc.name} (lookupOnly=${lookupOnly})`)
        assert.deepEqual(normCalls[0].body.restore_keys || [], [], `${tc.name}: normal check must be exact-only`)
        assert.equal(Object.hasOwn(state.volumes, 'node_modules'), tc.wantVolume, `${tc.name} (lookupOnly=${lookupOnly})`)
        assert.equal(outputs['cache-hit'], tc.wantHit, `${tc.name} (lookupOnly=${lookupOnly})`)
        if (lookupOnly) {
          assert.equal(volCalls.length, 1, `${tc.name}: lookupOnly must never mount`)
          assert.equal(normCalls.length, 1, `${tc.name}: lookupOnly should reuse normal lookup`)
        } else if (tc.wantVolume) {
          assert.equal(volCalls.length, 2, `${tc.name}: expected mount call`)
          assert.equal(volCalls[1].lookup_only, false)
          assert.equal(volCalls[1].key, tc.vol.matched_key)
          assert.deepEqual(volCalls[1].restore_keys, ['deps-'])
          assert.equal(normCalls.length, 1)
        } else {
          assert.equal(volCalls.length, 1, `${tc.name}: beaten volume prefix must not mount`)
          assert.equal(normCalls.length, 2)
          assert.equal(fs.readFileSync(path.join(ws, 'node_modules/from-normal.txt'), 'utf8'), 'ok')
        }
      }
    }
  })

  it('B-M28: exact volume hit mounts directly without querying normal cache', async () => {
    const volCalls = []
    let normCalls = 0
    const {outputs, state} = await runRestore({
      env: port => ({
        RUNHERD_URL: `http://127.0.0.1:${port}`,
        ACTIONS_CACHE_SERVICE_V2: 'true',
        ACTIONS_RESULTS_URL: `http://127.0.0.1:${port}/`,
        GITHUB_REF: 'refs/heads/main',
        INPUT_KEY: 'deps-v2',
        'INPUT_RESTORE-KEYS': 'deps-',
        INPUT_PATH: 'node_modules',
      }),
      handler: async (req, res) => {
        const body = await readJSON(req)
        if (req.url === '/_runherd/volumes/restore') {
          volCalls.push(body)
          res.writeHead(200, {'Content-Type': 'application/json'})
          res.end(JSON.stringify({hit: true, matched_key: 'deps-v2', scope: 'refs/heads/main', size: 512}))
          return
        }
        normCalls++
        res.writeHead(404)
        res.end('{}')
      },
    })
    assert.equal(normCalls, 0)
    assert.equal(volCalls.length, 2)
    assert.equal(volCalls[0].lookup_only, true)
    assert.equal(volCalls[1].lookup_only, false)
    assert.equal(state.volumes.node_modules, 'deps-v2')
    assert.equal(outputs['cache-hit'], 'true')
  })

  it('B-M28: mixed paths respect besideVolumes and PR branch scope', async () => {
    // Case A: a is exact volume hit, b is prefix volume hit on main, normal has exact b+marker on main.
    const volCalls = []
    const normCalls = []
    const {outputs, state} = await runRestore({
      env: port => ({
        RUNHERD_URL: `http://127.0.0.1:${port}`,
        ACTIONS_CACHE_SERVICE_V2: 'true',
        ACTIONS_RESULTS_URL: `http://127.0.0.1:${port}/`,
        GITHUB_REF: 'refs/heads/main',
        INPUT_KEY: 'k-2',
        'INPUT_RESTORE-KEYS': 'k-',
        INPUT_PATH: 'a\nb',
        'INPUT_LOOKUP-ONLY': 'true',
      }),
      handler: async (req, res) => {
        const body = await readJSON(req)
        if (req.url === '/_runherd/volumes/restore') {
          volCalls.push(body)
          res.writeHead(200, {'Content-Type': 'application/json'})
          const isA = body.path.endsWith('/a')
          res.end(JSON.stringify({hit: true, matched_key: isA ? 'k-2' : 'k-1', scope: 'refs/heads/main'}))
          return
        }
        normCalls.push({lookup: req.headers['x-runherd-lookup-only'], body})
        res.writeHead(200, {'Content-Type': 'application/json'})
        res.end(JSON.stringify({ok: true, matched_key: 'k-2', scope: 'refs/heads/main'}))
      },
    })
    assert.equal(volCalls.length, 2)
    assert.ok(volCalls.every(c => c.lookup_only === true))
    assert.equal(normCalls.length, 1)
    assert.equal(normCalls[0].lookup, '1')
    assert.deepEqual(state.volumes, {a: 'k-2'})
    assert.deepEqual(state.rest, ['b'])
    assert.equal(state.restKey, 'k-2')
    assert.equal(outputs['cache-hit'], 'true')

    // Case B: PR scope volume prefix beats main exact normal; v1 normal exact also works.
    const pr = await runRestore({
      env: port => ({
        RUNHERD_URL: `http://127.0.0.1:${port}`,
        ACTIONS_CACHE_URL: `http://127.0.0.1:${port}/`,
        GITHUB_SERVER_URL: 'https://ghes.example',
        GITHUB_REF: 'refs/pull/42/merge',
        INPUT_KEY: 'k-2',
        'INPUT_RESTORE-KEYS': 'k-',
        INPUT_PATH: 'node_modules',
        'INPUT_LOOKUP-ONLY': 'true',
      }),
      handler: async (req, res) => {
        await readJSON(req)
        res.writeHead(200, {'Content-Type': 'application/json'})
        if (req.url === '/_runherd/volumes/restore') {
          res.end(JSON.stringify({hit: true, matched_key: 'k-1', scope: 'refs/pull/42/merge'}))
          return
        }
        res.end(JSON.stringify({cacheKey: 'k-2', scope: 'refs/heads/main'}))
      },
    })
    assert.deepEqual(pr.state.volumes, {node_modules: 'k-1'})
    assert.equal(pr.outputs['cache-hit'], 'false')

    // Case C: v1 same-branch exact normal without archiveLocation beats volume prefix.
    const v1Same = await runRestore({
      env: port => ({
        RUNHERD_URL: `http://127.0.0.1:${port}`,
        ACTIONS_CACHE_URL: `http://127.0.0.1:${port}/`,
        GITHUB_SERVER_URL: 'https://ghes.example',
        GITHUB_REF: 'refs/pull/42/merge',
        INPUT_KEY: 'k-2',
        'INPUT_RESTORE-KEYS': 'k-',
        INPUT_PATH: 'node_modules',
        'INPUT_LOOKUP-ONLY': 'true',
      }),
      handler: async (req, res) => {
        await readJSON(req)
        res.writeHead(200, {'Content-Type': 'application/json'})
        if (req.url === '/_runherd/volumes/restore') {
          res.end(JSON.stringify({hit: true, matched_key: 'k-1', scope: 'refs/pull/42/merge'}))
          return
        }
        assert.equal(req.headers['x-runherd-lookup-only'], '1')
        res.end(JSON.stringify({cacheKey: 'k-2', scope: 'refs/pull/42/merge'}))
      },
    })
    assert.deepEqual(v1Same.state.volumes, {})
    assert.equal(v1Same.state.restKey, 'k-2')
    assert.equal(v1Same.outputs['cache-hit'], 'true')
  })
})

describe('Cache archive and restore policies', () => {
  const readJSON = req =>
    new Promise(resolve => {
      const chunks = []
      req.on('data', c => chunks.push(c))
      req.on('end', () => resolve(chunks.length ? JSON.parse(Buffer.concat(chunks).toString()) : {}))
    })

  const makeFakeJwt = ac => {
    const b64 = obj => Buffer.from(JSON.stringify(obj)).toString('base64url')
    return `${b64({alg: 'RS256'})}.${b64({ac: JSON.stringify(ac)})}.sig`
  }

  const runRestoreAction = async ({env, handler, wsSetup}) => {
    const server = http.createServer(handler)
    await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
    try {
      const {port} = server.address()
      const root = makeTemp()
      const ws = path.join(root, 'ws')
      const tmp = path.join(root, 'tmp')
      fs.mkdirSync(ws)
      fs.mkdirSync(tmp)
      wsSetup?.(ws, root)
      const outFile = path.join(tmp, 'out')
      const stateFile = path.join(tmp, 'state')
      fs.writeFileSync(outFile, '')
      fs.writeFileSync(stateFile, '')
      const res = await runAction('dist/restore.js', {
        ACTIONS_RUNTIME_TOKEN: 'tok',
        GITHUB_WORKSPACE: ws,
        RUNNER_TEMP: tmp,
        GITHUB_OUTPUT: outFile,
        GITHUB_STATE: stateFile,
        ...env(port),
      }, ws)
      assert.equal(res.status, 0, res.stderr + res.stdout)
      return {
        res,
        outputs: parseOutputFile(outFile),
        state: JSON.parse(parseOutputFile(stateFile).found),
        ws,
      }
    } finally {
      server.closeAllConnections?.()
      await new Promise(resolve => server.close(resolve))
    }
  }

  it('restricts glob ancestor matching to directories and enforces brace patterns', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const tmp = path.join(root, 'tmp')
    fs.mkdirSync(ws)
    fs.mkdirSync(tmp)
    const bin = noZstdPath(tmp)

    // Ordinary control: **/package.json restores matching files and needed ancestors only.
    const validStarStar = buildTarGzBytes([
      {name: 'empty-dir/', type: '5', mode: 0o000},
      {name: 'a/', type: '5', mode: 0o755},
      {name: 'a/b/', type: '5', mode: 0o555},
      {name: 'a/b/package.json', content: '{"ok":true}', mode: 0o644},
      {name: 'package.json', content: '{"root":true}', mode: 0o644},
    ])
    const hit1 = await runV1Restore(validStarStar, ['**/package.json'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      PATH: bin,
    })
    assert.equal(hit1, 'k-1')
    assert.equal(fs.readFileSync(path.join(ws, 'package.json'), 'utf8'), '{"root":true}')
    assert.equal(fs.readFileSync(path.join(ws, 'a/b/package.json'), 'utf8'), '{"ok":true}')
    assert.equal(fs.statSync(path.join(ws, 'a/b')).mode & 0o777, 0o555)
    assert.equal(fs.existsSync(path.join(ws, 'empty-dir')), false, 'ancestor-only empty dir must not be created')
    fs.chmodSync(path.join(ws, 'a/b'), 0o755)

    // Ordinary control: pre-existing dir matching ancestor-only is not chmodded.
    fs.mkdirSync(path.join(ws, 'keep-dir'), {mode: 0o755})
    const chmodAttempt = buildTarGzBytes([
      {name: 'keep-dir/', type: '5', mode: 0o000},
      {name: 'a/b/package.json', content: '{"ok":true}'},
    ])
    const hitChmod = await runV1Restore(chmodAttempt, ['**/package.json'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      PATH: bin,
    })
    assert.equal(hitChmod, 'k-1')
    assert.equal(fs.statSync(path.join(ws, 'keep-dir')).mode & 0o777, 0o755)

    // Ordinary control: balanced brace expansion and literal single braces.
    const validBrace = buildTarGzBytes([
      {name: 'dist/cjs/', type: '5', mode: 0o755},
      {name: 'dist/cjs/index.js', content: 'cjs'},
      {name: 'dist/esm/index.js', content: 'esm'},
      {name: 'src/a/out.txt', content: 'sa'},
      {name: 'src/c/out.txt', content: 'sc'},
      {name: 'lit/{name}.txt', content: 'literal'},
    ])
    const hit2 = await runV1Restore(validBrace, ['dist/{cjs,esm}/*.js', 'src/{a,{b,c}}/out.txt', 'lit/{name}.txt'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      PATH: bin,
    })
    assert.equal(hit2, 'k-1')
    assert.equal(fs.readFileSync(path.join(ws, 'dist/cjs/index.js'), 'utf8'), 'cjs')
    assert.equal(fs.readFileSync(path.join(ws, 'dist/esm/index.js'), 'utf8'), 'esm')
    assert.equal(fs.readFileSync(path.join(ws, 'src/a/out.txt'), 'utf8'), 'sa')
    assert.equal(fs.readFileSync(path.join(ws, 'src/c/out.txt'), 'utf8'), 'sc')
    assert.equal(fs.readFileSync(path.join(ws, 'lit/{name}.txt'), 'utf8'), 'literal')

    // Negative cases: files, symlinks, hardlinks outside glob match and malformed/overflow braces.
    const bigBrace = 'dist/' + '{a,b}'.repeat(9) + '.js' // 512 > 256
    const badCases = [
      {label: 'leading ** non-matching root file', declared: ['**/package.json'], entries: [{name: 'evil.txt', content: 'no'}]},
      {label: 'leading ** non-matching nested file', declared: ['**/package.json'], entries: [{name: '.github/workflows/ci.yml', content: 'no'}]},
      {label: 'leading ** non-matching symlink', declared: ['**/package.json'], entries: [{name: 'a/sym', type: '2', linkname: 'package.json'}]},
      {
        label: 'leading ** non-matching hardlink',
        declared: ['**/package.json'],
        entries: [
          {name: 'a/package.json', content: '{}'},
          {name: 'a/hl', type: '1', linkname: 'a/package.json'},
        ],
      },
      {label: 'brace wrong dir', declared: ['dist/{cjs,esm}/*.js'], entries: [{name: 'dist/other/index.js', content: 'no'}]},
      {label: 'brace wrong ext', declared: ['dist/{cjs,esm}/*.js'], entries: [{name: 'dist/cjs/index.txt', content: 'no'}]},
      {label: 'unclosed brace', declared: ['dist/{cjs,esm/*.js'], entries: [{name: 'dist/cjs/index.js', content: 'no'}]},
      {label: 'stray closing brace', declared: ['dist/cjs}.js'], entries: [{name: 'dist/cjs}.js', content: 'no'}]},
      {label: 'brace expansion overflow', declared: [bigBrace], entries: [{name: 'dist/' + 'a'.repeat(9) + '.js', content: 'no'}]},
      {label: 'brace with dotdot branch', declared: ['src/{../other,ok}.txt'], entries: [{name: 'src/ok.txt', content: 'no'}]},
    ]
    for (const c of badCases) {
      const archive = buildTarGzBytes(c.entries)
      const hit = await runV1Restore(archive, c.declared, {
        GITHUB_WORKSPACE: ws,
        RUNNER_TEMP: tmp,
        PATH: bin,
      })
      assert.equal(hit, undefined, `${c.label} should be rejected`)
    }
    assert.equal(fs.existsSync(path.join(ws, 'evil.txt')), false)
    assert.equal(fs.existsSync(path.join(ws, '.github/workflows/ci.yml')), false)
    assert.equal(fs.existsSync(path.join(ws, 'dist/other/index.js')), false)
  })

  it('uses NUL-delimited verbatim manifests and prefixes leading dashes across GNU/BSD plans', async () => {
    assert.equal(sanitizeManifestEntry('node_modules'), 'node_modules')
    assert.equal(sanitizeManifestEntry('--help'), './--help')
    assert.equal(sanitizeManifestEntry('-C'), './-C')
    assert.equal(sanitizeManifestEntry('a\nb'), 'a\nb')
    assert.throws(() => sanitizeManifestEntry(''), /empty/)
    assert.throws(() => sanitizeManifestEntry('bad\0name'), /NUL/)

    const gnuLinux = buildCreateTarPlan({type: 'gnu'}, 'gzip', ['ok', '--help', 'line1\nline2'], '/ws', 'cache.tgz', {
      isWindows: false,
      platform: 'linux',
    })
    assert.equal(gnuLinux.bsdTarZstd, false)
    assert.equal(gnuLinux.manifest, 'ok\0./--help\0line1\nline2\0')
    assert.ok(gnuLinux.args.indexOf('--verbatim-files-from') >= 0)
    assert.ok(gnuLinux.args.indexOf('--verbatim-files-from') < gnuLinux.args.indexOf('--files-from'))
    assert.ok(gnuLinux.args.indexOf('--null') >= 0)
    assert.ok(gnuLinux.args.indexOf('--null') < gnuLinux.args.indexOf('--files-from'))

    const gnuWin = buildCreateTarPlan({type: 'gnu'}, 'gzip', ['-dash'], 'C:\\ws', 'cache.tgz', {
      isWindows: true,
      platform: 'win32',
    })
    assert.equal(gnuWin.manifest, './-dash\0')
    assert.ok(gnuWin.args.includes('--verbatim-files-from'))
    assert.ok(gnuWin.args.includes('--force-local'))
    assert.ok(gnuWin.args.includes('--null'))

    const bsdMac = buildCreateTarPlan({type: 'bsd'}, 'gzip', ['-dash', 'a\nb'], '/ws', 'cache.tgz', {
      isWindows: false,
      platform: 'darwin',
    })
    assert.equal(bsdMac.manifest, './-dash\0a\nb\0')
    assert.equal(bsdMac.args.includes('--verbatim-files-from'), false)
    assert.ok(bsdMac.args.indexOf('--null') < bsdMac.args.indexOf('--files-from'))

    const bsdWinZstd = buildCreateTarPlan({type: 'bsd'}, 'zstd', ['-dash', 'a\nb'], 'C:\\ws', 'cache.tzst', {
      isWindows: true,
      platform: 'win32',
    })
    assert.equal(bsdWinZstd.bsdTarZstd, true)
    assert.equal(bsdWinZstd.manifest, './-dash\0a\nb\0')
    assert.equal(bsdWinZstd.args.includes('--verbatim-files-from'), false)
    assert.ok(bsdWinZstd.args.indexOf('--null') < bsdWinZstd.args.indexOf('--files-from'))

    // Real GNU tar round-trip with ordinary file, leading-dash filename, and newline filename.
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const archiveDir = path.join(root, 'archive')
    const dstWs = path.join(root, 'dst')
    const tmp = path.join(root, 'tmp')
    fs.mkdirSync(path.join(ws, 'dir'), {recursive: true})
    fs.mkdirSync(archiveDir, {recursive: true})
    fs.mkdirSync(dstWs, {recursive: true})
    fs.mkdirSync(tmp, {recursive: true})
    fs.writeFileSync(path.join(ws, 'dir/normal.txt'), 'normal')
    fs.writeFileSync(path.join(ws, '--flag-like.txt'), 'flag')
    fs.writeFileSync(path.join(ws, 'line1\nline2.txt'), 'newline')

    await withEnv({GITHUB_WORKSPACE: ws, RUNNER_TEMP: tmp}, () =>
      createTar(archiveDir, ['dir', '--flag-like.txt', 'line1\nline2.txt'], 'gzip'),
    )
    const archiveBytes = fs.readFileSync(path.join(archiveDir, 'cache.tgz'))
    const hit = await runV1Restore(archiveBytes, ['dir', '--flag-like.txt', 'line1\nline2.txt'], {
      GITHUB_WORKSPACE: dstWs,
      RUNNER_TEMP: tmp,
      PATH: noZstdPath(tmp),
    })
    assert.equal(hit, 'k-1')
    assert.equal(fs.readFileSync(path.join(dstWs, 'dir/normal.txt'), 'utf8'), 'normal')
    assert.equal(fs.readFileSync(path.join(dstWs, '--flag-like.txt'), 'utf8'), 'flag')
    assert.equal(fs.readFileSync(path.join(dstWs, 'line1\nline2.txt'), 'utf8'), 'newline')

    // Passing a flag-shaped nonexistent name like "--help" must be treated as a literal path, not an option.
    const errDir = path.join(root, 'err-archive')
    fs.mkdirSync(errDir, {recursive: true})
    await withEnv({GITHUB_WORKSPACE: ws, RUNNER_TEMP: tmp}, async () => {
      await assert.rejects(() => createTar(errDir, ['--help'], 'gzip'), /Cannot stat|No such file/)
    })

    // Confirm dist/cache.js includes the bundled hardening markers.
    const bundled = fs.readFileSync(path.resolve(import.meta.dirname, '../dist/cache.js'), 'utf8')
    assert.ok(bundled.includes('--verbatim-files-from'), 'dist/cache.js should include --verbatim-files-from')
    assert.ok(bundled.includes('"--null"') || bundled.includes("'--null'"), 'dist/cache.js should include --null')
  })

  it('detects tar flavor and avoids GNU-only --verbatim-files-from for bsdtar/older GNU tar on Linux', async () => {
    assert.deepEqual(classifyTarVersion('tar (GNU tar) 1.35\nCopyright'), {type: 'gnu', verbatimFilesFrom: true})
    assert.deepEqual(classifyTarVersion('tar (GNU tar) 1.29\nCopyright'), {type: 'gnu', verbatimFilesFrom: true})
    assert.deepEqual(classifyTarVersion('tar (GNU tar) 1.28\nCopyright'), {type: 'gnu', verbatimFilesFrom: false})
    assert.deepEqual(classifyTarVersion('tar (GNU tar)\n'), {type: 'gnu', verbatimFilesFrom: false})
    assert.deepEqual(classifyTarVersion('bsdtar 3.7.4 - libarchive 3.7.4\n'), {type: 'bsd', verbatimFilesFrom: false})
    assert.deepEqual(classifyTarVersion('busybox tar'), {type: 'bsd', verbatimFilesFrom: false})
    assert.deepEqual(classifyTarVersion(''), {type: 'bsd', verbatimFilesFrom: false})

    const bsdLinux = buildCreateTarPlan({type: 'bsd', verbatimFilesFrom: false}, 'gzip', ['ok', '--help', 'a\nb'], '/ws', 'cache.tgz', {
      isWindows: false,
      platform: 'linux',
    })
    assert.equal(bsdLinux.bsdTarZstd, false)
    assert.equal(bsdLinux.manifest, 'ok\0./--help\0a\nb\0')
    assert.equal(bsdLinux.args.includes('--verbatim-files-from'), false)
    assert.ok(bsdLinux.args.indexOf('--null') >= 0)
    assert.ok(bsdLinux.args.indexOf('--null') < bsdLinux.args.indexOf('--files-from'))

    const oldGnuLinux = buildCreateTarPlan({type: 'gnu', verbatimFilesFrom: false}, 'gzip', ['-x'], '/ws', 'cache.tgz', {
      isWindows: false,
      platform: 'linux',
    })
    assert.equal(oldGnuLinux.manifest, './-x\0')
    assert.equal(oldGnuLinux.args.includes('--verbatim-files-from'), false)
    assert.ok(oldGnuLinux.args.indexOf('--null') < oldGnuLinux.args.indexOf('--files-from'))

    const newGnuLinux = buildCreateTarPlan({type: 'gnu', verbatimFilesFrom: true}, 'gzip', ['-x'], '/ws', 'cache.tgz', {
      isWindows: false,
      platform: 'linux',
    })
    assert.ok(newGnuLinux.args.indexOf('--verbatim-files-from') >= 0)
    assert.ok(newGnuLinux.args.indexOf('--verbatim-files-from') < newGnuLinux.args.indexOf('--files-from'))

    // Simulated bsdtar on Linux: rejects --verbatim-files-from, delegates otherwise to real tar.
    if (process.platform === 'linux') {
      const root = makeTemp()
      const fakeBin = path.join(root, 'bin')
      const ws = path.join(root, 'ws')
      const archiveDir = path.join(root, 'archive')
      const dstWs = path.join(root, 'dst')
      const tmp = path.join(root, 'tmp')
      for (const d of [fakeBin, ws, archiveDir, dstWs, tmp]) fs.mkdirSync(d, {recursive: true})
      fs.writeFileSync(path.join(ws, '--dash.txt'), 'dash')
      fs.writeFileSync(path.join(ws, 'two\nlines.txt'), 'lines')
      const realTar = spawnSync('which', ['tar'], {encoding: 'utf8'}).stdout.trim()
      const wrapper = path.join(fakeBin, 'tar')
      fs.writeFileSync(
        wrapper,
        `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "bsdtar 3.7.4 - libarchive 3.7.4"
  exit 0
fi
for arg in "$@"; do
  if [ "$arg" = "--verbatim-files-from" ]; then
    echo "tar: Option --verbatim-files-from is not supported" >&2
    exit 1
  fi
done
exec ${JSON.stringify(realTar)} "$@"
`,
        {mode: 0o755},
      )
      await withEnv({GITHUB_WORKSPACE: ws, RUNNER_TEMP: tmp, PATH: `${fakeBin}:${process.env.PATH}`}, () =>
        createTar(archiveDir, ['--dash.txt', 'two\nlines.txt'], 'gzip'),
      )
      const hit = await runV1Restore(fs.readFileSync(path.join(archiveDir, 'cache.tgz')), ['--dash.txt', 'two\nlines.txt'], {
        GITHUB_WORKSPACE: dstWs,
        RUNNER_TEMP: tmp,
        PATH: noZstdPath(tmp),
      })
      assert.equal(hit, 'k-1')
      assert.equal(fs.readFileSync(path.join(dstWs, '--dash.txt'), 'utf8'), 'dash')
      assert.equal(fs.readFileSync(path.join(dstWs, 'two\nlines.txt'), 'utf8'), 'lines')
    }
  })

  it('prefers genuine matches over ancestor-only hits and preserves shared ancestor metadata across overlapping globs', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const home = path.join(root, 'home')
    const tmp = path.join(root, 'tmp')
    fs.mkdirSync(ws, {recursive: true})
    fs.mkdirSync(home, {recursive: true})
    fs.mkdirSync(tmp, {recursive: true})

    // matchCandidateAgainstRoots prefers genuine match on 'a' over earlier ancestor-only hit on 'a/b/**/package.json'.
    const roots1 = buildAllowedRoots(['a/b/**/package.json', 'a'], {workspace: ws, home, marker: ''})
    const m1 = resolveArchiveMember('a/b/sub/', roots1, {isDir: true})
    assert.equal(m1.ancestorOnly, false)
    assert.equal(m1.root.pattern, '')

    // matchHomeRelSuffix prefers genuine match on '~/.cache' over earlier ancestor-only hit on '~/.cache/foo/**/bar.txt'.
    const roots2 = buildAllowedRoots(['~/.cache/foo/**/bar.txt', '~/.cache'], {workspace: ws, home, marker: ''})
    const m2 = resolveArchiveMember('../../../.cache/foo/sub/', roots2, {isDir: true})
    assert.equal(m2.ancestorOnly, false)
    assert.equal(m2.root.pattern, '')

    // Empty dir under 'a/b/empty-ok/' is restored because 'a' genuinely matches it.
    const bin = noZstdPath(tmp)
    const emptyOkArchive = buildTarGzBytes([
      {name: 'a/b/empty-ok/', type: '5', mode: 0o755},
    ])
    const hit1 = await runV1Restore(emptyOkArchive, ['a/b/**/package.json', 'a'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      PATH: bin,
    })
    assert.equal(hit1, 'k-1')
    assert.equal(fs.statSync(path.join(ws, 'a/b/empty-ok')).isDirectory(), true)

    // Overlapping globs: ancestor-only dir matched under 'a/b/**/package.json' retains mode/mtime
    // when a real descendant matched under 'a/**/other.txt' is restored at the same destination path.
    const wantMtime = 1700001234
    const overlapArchive = buildTarGzBytes([
      {name: 'a/b/shared/', type: '5', mode: 0o555, mtime: wantMtime},
      {name: 'a/b/shared/other.txt', content: 'descendant', mode: 0o644},
      {name: 'a/b/unmatched-empty/', type: '5', mode: 0o000, mtime: wantMtime},
    ])
    const hit2 = await runV1Restore(overlapArchive, ['a/b/**/package.json', 'a/**/other.txt'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      PATH: bin,
    })
    assert.equal(hit2, 'k-1')
    assert.equal(fs.readFileSync(path.join(ws, 'a/b/shared/other.txt'), 'utf8'), 'descendant')
    const sharedStat = fs.statSync(path.join(ws, 'a/b/shared'))
    assert.equal(sharedStat.mode & 0o777, 0o555)
    assert.equal(Math.floor(sharedStat.mtimeMs / 1000), wantMtime)
    assert.equal(fs.existsSync(path.join(ws, 'a/b/unmatched-empty')), false)
    fs.chmodSync(path.join(ws, 'a/b/shared'), 0o755)
  })

  it('rejects archive symlinks traversing pre-existing symlinks inside a declared root', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const tmp = path.join(root, 'tmp')
    const outside = path.join(root, 'outside')
    fs.mkdirSync(path.join(ws, 'node_modules', 'sub'), {recursive: true})
    fs.mkdirSync(outside, {recursive: true})
    fs.mkdirSync(tmp, {recursive: true})
    fs.writeFileSync(path.join(outside, 'secret.txt'), 'secret')
    fs.symlinkSync(outside, path.join(ws, 'node_modules', 'existing-link'))
    fs.symlinkSync(outside, path.join(ws, 'node_modules', 'sub', 'nested-link'))
    const bin = noZstdPath(tmp)

    // Ordinary control: chained symlink inside archive (with non-existent intermediate parent on disk) still succeeds.
    const okArchive = buildTarGzBytes([
      {name: 'node_modules/real.txt', content: 'ok'},
      {name: 'node_modules/newdir/inner', type: '2', linkname: '../real.txt'},
      {name: 'node_modules/outer', type: '2', linkname: 'newdir/inner'},
    ])
    const okHit = await runV1Restore(okArchive, ['node_modules'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      PATH: bin,
    })
    assert.equal(okHit, 'k-1')
    assert.equal(fs.readFileSync(path.join(ws, 'node_modules/outer'), 'utf8'), 'ok')

    // Negative cases: targeting or traversing pre-existing symlinks on disk.
    const badCases = [
      {label: 'direct pre-existing symlink', entries: [{name: 'node_modules/evil1', type: '2', linkname: 'existing-link'}]},
      {label: 'through pre-existing symlink', entries: [{name: 'node_modules/evil2', type: '2', linkname: 'existing-link/secret.txt'}]},
      {label: 'through nested pre-existing symlink', entries: [{name: 'node_modules/evil3', type: '2', linkname: 'sub/nested-link/secret.txt'}]},
      {
        label: 'dir entry colliding with pre-existing symlink',
        entries: [
          {name: 'node_modules/existing-link/', type: '5'},
          {name: 'node_modules/evil4', type: '2', linkname: 'existing-link/secret.txt'},
        ],
      },
      {
        label: 'chained archive symlink into pre-existing symlink',
        entries: [
          {name: 'node_modules/hop', type: '2', linkname: 'existing-link/secret.txt'},
          {name: 'node_modules/evil5', type: '2', linkname: 'hop'},
        ],
      },
    ]
    for (const c of badCases) {
      const archive = buildTarGzBytes(c.entries)
      const hit = await runV1Restore(archive, ['node_modules'], {
        GITHUB_WORKSPACE: ws,
        RUNNER_TEMP: tmp,
        PATH: bin,
      })
      assert.equal(hit, undefined, `${c.label} should be rejected`)
    }
    assert.equal(fs.existsSync(path.join(ws, 'node_modules/evil1')), false)
    assert.equal(fs.existsSync(path.join(ws, 'node_modules/evil2')), false)
    assert.equal(fs.existsSync(path.join(ws, 'node_modules/evil3')), false)
    assert.equal(fs.existsSync(path.join(ws, 'node_modules/evil4')), false)
    assert.equal(fs.existsSync(path.join(ws, 'node_modules/evil5')), false)
  })

  it('walks raw symlink components before .. collapse and treats regular-file ENOTDIR as missing', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const tmp = path.join(root, 'tmp')
    const outside = path.join(root, 'outside')
    fs.mkdirSync(path.join(ws, 'node_modules', 'sub'), {recursive: true})
    fs.mkdirSync(path.join(ws, 'node_modules', 'realdir'), {recursive: true})
    fs.mkdirSync(path.join(ws, 'other', 'sub'), {recursive: true})
    fs.mkdirSync(outside, {recursive: true})
    fs.mkdirSync(tmp, {recursive: true})
    fs.writeFileSync(path.join(outside, 'secret.txt'), 'secret')
    fs.writeFileSync(path.join(ws, 'node_modules', 'real.txt'), 'real')
    fs.writeFileSync(path.join(ws, 'node_modules', 'plain-file'), 'plain')
    fs.symlinkSync(outside, path.join(ws, 'node_modules', 'existing-link'))
    fs.symlinkSync(outside, path.join(ws, 'node_modules', 'sub', 'nested-link'))
    fs.symlinkSync(path.join(outside, 'secret.txt'), path.join(ws, 'node_modules', 'existing-file-link'))
    fs.symlinkSync(outside, path.join(ws, 'other', 'sub', 'target-link'))
    const bin = noZstdPath(tmp)

    // Ordinary controls: .. through real dirs and benign archived symlink inside root succeed.
    const okArchive = buildTarGzBytes([
      {name: 'node_modules/newdir/safe-hop', type: '2', linkname: '../realdir'},
      {name: 'node_modules/ok1', type: '2', linkname: 'newdir/safe-hop/../real.txt'},
      {name: 'node_modules/ok2', type: '2', linkname: 'newdir/../real.txt'},
      {name: 'node_modules/ok3', type: '2', linkname: 'sub/../real.txt'},
    ])
    const okHit = await runV1Restore(okArchive, ['node_modules'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      PATH: bin,
    })
    assert.equal(okHit, 'k-1')
    assert.equal(fs.lstatSync(path.join(ws, 'node_modules/ok1')).isSymbolicLink(), true)
    assert.equal(fs.lstatSync(path.join(ws, 'node_modules/ok2')).isSymbolicLink(), true)
    assert.equal(fs.lstatSync(path.join(ws, 'node_modules/ok3')).isSymbolicLink(), true)

    // ENOTDIR control: existing regular file on disk in symlink target path (both kept and replaced) must not fail.
    const enotdirArchive = buildTarGzBytes([
      {name: 'node_modules/plain-file', content: 'replaced'},
      {name: 'node_modules/to-plain-child', type: '2', linkname: 'plain-file/sub'},
    ])
    const enotdirHit = await runV1Restore(enotdirArchive, ['node_modules'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      PATH: bin,
    })
    assert.equal(enotdirHit, 'k-1')
    assert.equal(fs.readFileSync(path.join(ws, 'node_modules/plain-file'), 'utf8'), 'replaced')
    assert.equal(fs.lstatSync(path.join(ws, 'node_modules/to-plain-child')).isSymbolicLink(), true)

    // Unreplaced existing regular file on disk also succeeds for dangling link target plain-file/sub.
    const enotdirArchive2 = buildTarGzBytes([
      {name: 'node_modules/to-plain-child2', type: '2', linkname: 'plain-file/sub'},
    ])
    const enotdirHit2 = await runV1Restore(enotdirArchive2, ['node_modules'], {
      GITHUB_WORKSPACE: ws,
      RUNNER_TEMP: tmp,
      PATH: bin,
    })
    assert.equal(enotdirHit2, 'k-1')
    assert.equal(fs.lstatSync(path.join(ws, 'node_modules/to-plain-child2')).isSymbolicLink(), true)

    // Negative cases: raw component check catches symlinks discarded by lexical ".." normalization.
    const badCases = [
      {label: 'pre-existing symlink before ..', declared: ['node_modules'], entries: [{name: 'node_modules/bad1', type: '2', linkname: 'existing-link/../real.txt'}]},
      {label: 'nested pre-existing symlink before ..', declared: ['node_modules'], entries: [{name: 'node_modules/bad2', type: '2', linkname: 'sub/nested-link/../real.txt'}]},
      {
        label: 'archived escaping symlink before ..',
        declared: ['node_modules'],
        entries: [
          {name: 'node_modules/hop', type: '2', linkname: '../../outside'},
          {name: 'node_modules/bad3', type: '2', linkname: 'hop/../real.txt'},
        ],
      },
      {
        label: 'archived symlink to pre-existing symlink before ..',
        declared: ['node_modules'],
        entries: [
          {name: 'node_modules/hop', type: '2', linkname: 'existing-link'},
          {name: 'node_modules/bad4', type: '2', linkname: 'hop/../real.txt'},
        ],
      },
      {label: 'missing dir then .. does not hide sibling symlink', declared: ['node_modules'], entries: [{name: 'node_modules/bad5', type: '2', linkname: 'sub/missing/../nested-link/secret.txt'}]},
      {label: 'regular file then .. does not hide sibling symlink', declared: ['node_modules'], entries: [{name: 'node_modules/bad6', type: '2', linkname: 'plain-file/../existing-link'}]},
      {label: 'pre-existing symlink to regular file before child', declared: ['node_modules'], entries: [{name: 'node_modules/bad7', type: '2', linkname: 'existing-file-link/sub'}]},
      {label: 'absolute target with pre-existing symlink before ..', declared: ['node_modules'], entries: [{name: 'node_modules/bad8', type: '2', linkname: `${ws}/node_modules/existing-link/../real.txt`}]},
      {label: 'absolute target detouring outside root and back', declared: ['node_modules'], entries: [{name: 'node_modules/bad9', type: '2', linkname: `${ws}/other/../node_modules/real.txt`}]},
      {label: 'absolute target stepping above root with ..', declared: ['node_modules'], entries: [{name: 'node_modules/bad10', type: '2', linkname: `${ws}/node_modules/../node_modules/real.txt`}]},
      {label: 'relative target detouring outside root and back', declared: ['node_modules'], entries: [{name: 'node_modules/bad11', type: '2', linkname: '../outside/../node_modules/real.txt'}]},
      {label: 'cross-root target with pre-existing symlink before ..', declared: ['node_modules', 'other'], entries: [{name: 'node_modules/bad12', type: '2', linkname: '../other/sub/target-link/../x'}]},
    ]
    for (const c of badCases) {
      const archive = buildTarGzBytes(c.entries)
      const hit = await runV1Restore(archive, c.declared, {
        GITHUB_WORKSPACE: ws,
        RUNNER_TEMP: tmp,
        PATH: bin,
      })
      assert.equal(hit, undefined, `${c.label} should be rejected`)
    }
    for (let i = 1; i <= 12; i++) {
      assert.equal(fs.existsSync(path.join(ws, `node_modules/bad${i}`)), false, `bad${i} must not be created`)
    }
  })

  it('lookup-only applies restore target eligibility checks matching real restore', async () => {
    // Non-empty directory and regular file must both be skipped from volume lookup and land in unfit/rest.
    for (const setup of [
      {label: 'non-empty directory', fn: ws => { fs.mkdirSync(path.join(ws, 'populated')); fs.writeFileSync(path.join(ws, 'populated/f'), 'x') }},
      {label: 'regular file', fn: ws => { fs.writeFileSync(path.join(ws, 'populated'), 'file') }},
    ]) {
      let volCalls = 0
      const normCalls = []
      const {outputs, state} = await runRestoreAction({
        wsSetup: setup.fn,
        env: port => ({
          RUNHERD_URL: `http://127.0.0.1:${port}`,
          ACTIONS_CACHE_SERVICE_V2: 'true',
          ACTIONS_RESULTS_URL: `http://127.0.0.1:${port}/`,
          INPUT_KEY: 'k-1',
          INPUT_PATH: 'populated',
          'INPUT_LOOKUP-ONLY': 'true',
        }),
        handler: async (req, res) => {
          await readJSON(req)
          if (req.url === '/_runherd/volumes/restore') {
            volCalls++
            res.writeHead(200, {'Content-Type': 'application/json'})
            res.end(JSON.stringify({hit: true, matched_key: 'k-1', scope: 'refs/heads/main'}))
            return
          }
          normCalls.push(req.headers['x-runherd-lookup-only'])
          res.writeHead(200, {'Content-Type': 'application/json'})
          res.end('{"ok":false}')
        },
      })
      assert.equal(volCalls, 0, setup.label)
      assert.deepEqual(normCalls, ['1'], setup.label)
      assert.deepEqual(state.unfit, ['populated'], setup.label)
      assert.deepEqual(state.rest, ['populated'], setup.label)
      assert.equal(outputs['cache-hit'], undefined, setup.label)
    }

    // Ordinary control: empty directory still qualifies for volume lookup-only.
    let volCalls = 0
    const {outputs, state} = await runRestoreAction({
      wsSetup: ws => fs.mkdirSync(path.join(ws, 'empty-dir')),
      env: port => ({
        RUNHERD_URL: `http://127.0.0.1:${port}`,
        ACTIONS_CACHE_SERVICE_V2: 'true',
        ACTIONS_RESULTS_URL: `http://127.0.0.1:${port}/`,
        INPUT_KEY: 'k-1',
        INPUT_PATH: 'empty-dir',
        'INPUT_LOOKUP-ONLY': 'true',
      }),
      handler: async (req, res) => {
        await readJSON(req)
        volCalls++
        res.writeHead(200, {'Content-Type': 'application/json'})
        res.end(JSON.stringify({hit: true, matched_key: 'k-1', scope: 'refs/heads/main'}))
      },
    })
    assert.equal(volCalls, 1)
    assert.deepEqual(state.unfit, [])
    assert.deepEqual(state.volumes, {'empty-dir': 'k-1'})
    assert.equal(outputs['cache-hit'], 'true')
  })

  it('compares multiple read-only scopes using ACTIONS_RUNTIME_TOKEN readable order', async () => {
    const token = makeFakeJwt([
      {Scope: 'refs/heads/release', Permission: 1},
      {Scope: 'refs/heads/main', Permission: 1},
      {Scope: 'refs/heads/feature', Permission: 3},
    ])
    const cases = [
      {
        name: 'earlier read-only scope volume prefix beats later read-only scope exact normal',
        volScope: 'refs/heads/release',
        normScope: 'refs/heads/main',
        wantVolume: true,
        wantHit: 'false',
      },
      {
        name: 'earlier read-only scope exact normal beats later read-only scope volume prefix',
        volScope: 'refs/heads/main',
        normScope: 'refs/heads/release',
        wantVolume: false,
        wantHit: 'true',
      },
      {
        name: 'writable scope beats earlier-listed read-only scope',
        volScope: 'refs/heads/release',
        normScope: 'refs/heads/feature',
        wantVolume: false,
        wantHit: 'true',
      },
      {
        name: 'writable scope volume prefix beats read-only exact normal',
        volScope: 'refs/heads/feature',
        normScope: 'refs/heads/release',
        wantVolume: true,
        wantHit: 'false',
      },
      {
        name: 'read-only exact normal beats shared empty volume prefix',
        volScope: '',
        normScope: 'refs/heads/main',
        wantVolume: false,
        wantHit: 'true',
      },
      {
        name: 'read-only volume prefix beats shared empty exact normal',
        volScope: 'refs/heads/main',
        normScope: '',
        wantVolume: true,
        wantHit: 'false',
      },
    ]
    for (const tc of cases) {
      const {outputs, state} = await runRestoreAction({
        env: port => ({
          RUNHERD_URL: `http://127.0.0.1:${port}`,
          ACTIONS_CACHE_SERVICE_V2: 'true',
          ACTIONS_RESULTS_URL: `http://127.0.0.1:${port}/`,
          ACTIONS_RUNTIME_TOKEN: token,
          GITHUB_REF: 'refs/heads/unrelated',
          GITHUB_BASE_REF: '',
          INPUT_KEY: 'deps-v2',
          'INPUT_RESTORE-KEYS': 'deps-',
          INPUT_PATH: 'node_modules',
          'INPUT_LOOKUP-ONLY': 'true',
        }),
        handler: async (req, res) => {
          await readJSON(req)
          res.writeHead(200, {'Content-Type': 'application/json'})
          if (req.url === '/_runherd/volumes/restore') {
            res.end(JSON.stringify({hit: true, matched_key: 'deps-v1', scope: tc.volScope}))
            return
          }
          res.end(JSON.stringify({ok: true, matched_key: 'deps-v2', scope: tc.normScope}))
        },
      })
      assert.equal(Object.hasOwn(state.volumes, 'node_modules'), tc.wantVolume, tc.name)
      assert.equal(outputs['cache-hit'], tc.wantHit, tc.name)
    }

    // Mixed prefix volumes keep `every(...)` so version hash stays aligned with the checked path list.
    const seenVersions = []
    const mixed = await runRestoreAction({
      env: port => ({
        RUNHERD_URL: `http://127.0.0.1:${port}`,
        ACTIONS_CACHE_SERVICE_V2: 'true',
        ACTIONS_RESULTS_URL: `http://127.0.0.1:${port}/`,
        ACTIONS_RUNTIME_TOKEN: token,
        GITHUB_REF: 'refs/heads/unrelated',
        INPUT_KEY: 'deps-v2',
        'INPUT_RESTORE-KEYS': 'deps-',
        INPUT_PATH: 'a\nb',
        'INPUT_LOOKUP-ONLY': 'true',
      }),
      handler: async (req, res) => {
        const body = await readJSON(req)
        res.writeHead(200, {'Content-Type': 'application/json'})
        if (req.url === '/_runherd/volumes/restore') {
          const isA = body.path.endsWith('/a')
          res.end(JSON.stringify({hit: true, matched_key: 'deps-v1', scope: isA ? 'refs/heads/main' : 'refs/heads/release'}))
          return
        }
        seenVersions.push(body.version)
        res.end(JSON.stringify({ok: true, matched_key: 'deps-v2', scope: 'refs/heads/main'}))
      },
    })
    assert.equal(seenVersions.length, 1)
    assert.deepEqual(mixed.state.volumes, {a: 'deps-v1', b: 'deps-v1'})
    assert.equal(mixed.outputs['cache-hit'], 'false')
  })

  it('#10: save falls back to normal cache when saved normal path set swaps at the same length and next restore hits', async () => {
    const runCase = async ({name, order, volSaveResult, restKey, omittedSavedPaths = false, expectNormalSaves, expectSavedPaths, expectNextHit}) => {
      const root = makeTemp()
      const ws = path.join(root, 'ws')
      const tmp = path.join(root, 'tmp')
      fs.mkdirSync(ws, {recursive: true})
      fs.mkdirSync(tmp, {recursive: true})
      const normalEntries = new Map() // `${key}|${version}` -> Buffer
      const uploads = [] // {key, version, bytes}
      let nextId = 1
      const idToEntry = new Map()
      let phase = 'restore1'

      const server = http.createServer((req, res) => {
        const chunks = []
        req.on('data', c => chunks.push(c))
        req.on('end', () => {
          const body = Buffer.concat(chunks)
          const url = new URL(req.url, 'http://127.0.0.1')
          if (url.pathname === '/_runherd/volumes/restore') {
            const q = JSON.parse(body.toString())
            const dir = path.basename(q.path)
            if (phase === 'restore1') {
              // First job: A hits old prefix volume, B misses volume (restored from normal cache).
              if (dir === 'A') {
                res.writeHead(200, {'Content-Type': 'application/json'})
                res.end(JSON.stringify({hit: true, matched_key: 'old-prefix', size: 100, scope: 'refs/heads/main'}))
              } else {
                res.writeHead(200, {'Content-Type': 'application/json'})
                res.end(JSON.stringify({hit: false}))
              }
              return
            }
            // Second job: B is now an exact volume hit if its volume save succeeded; A is still old-prefix.
            if (dir === 'B' && volSaveResult.B === 'ok') {
              res.writeHead(200, {'Content-Type': 'application/json'})
              res.end(JSON.stringify({hit: true, matched_key: 'k-1', size: 100, scope: 'refs/heads/main'}))
            } else if (dir === 'A' && volSaveResult.A === 'ok') {
              res.writeHead(200, {'Content-Type': 'application/json'})
              res.end(JSON.stringify({hit: true, matched_key: 'k-1', size: 100, scope: 'refs/heads/main'}))
            } else if (dir === 'A') {
              res.writeHead(200, {'Content-Type': 'application/json'})
              res.end(JSON.stringify({hit: true, matched_key: 'old-prefix', size: 100, scope: 'refs/heads/main'}))
            } else {
              res.writeHead(200, {'Content-Type': 'application/json'})
              res.end(JSON.stringify({hit: false}))
            }
            return
          }
          if (url.pathname === '/_runherd/volumes/save') {
            const q = JSON.parse(body.toString())
            const dir = path.basename(q.path)
            const outcome = volSaveResult[dir]
            if (outcome === 'ok') {
              res.writeHead(200, {'Content-Type': 'application/json'})
              res.end(JSON.stringify({saved: true, size: 100}))
            } else {
              res.writeHead(500, {'Content-Type': 'application/json'})
              res.end(JSON.stringify({code: 'internal', message: 'disk full'}))
            }
            return
          }
          if (url.pathname.endsWith('/_apis/artifactcache/cache') && req.method === 'GET') {
            const keys = (url.searchParams.get('keys') || '').split(',').filter(Boolean)
            const version = url.searchParams.get('version') || ''
            for (const k of keys) {
              const entry = normalEntries.get(`${k}|${version}`)
              if (entry) {
                const payload = {cacheKey: k, scope: 'refs/heads/main'}
                if (req.headers['x-runherd-lookup-only'] !== '1') {
                  payload.archiveLocation = `http://127.0.0.1:${server.address().port}/download/${encodeURIComponent(k)}/${encodeURIComponent(version)}`
                }
                res.writeHead(200, {'Content-Type': 'application/json'})
                res.end(JSON.stringify(payload))
                return
              }
            }
            res.writeHead(204)
            res.end()
            return
          }
          if (url.pathname.startsWith('/download/') && req.method === 'GET') {
            const [, , encKey, encVer] = url.pathname.split('/')
            const bytes = normalEntries.get(`${decodeURIComponent(encKey)}|${decodeURIComponent(encVer)}`)
            if (!bytes) {
              res.writeHead(404)
              res.end()
              return
            }
            res.writeHead(200, {'Content-Type': 'application/octet-stream'})
            res.end(bytes)
            return
          }
          if (url.pathname.endsWith('/_apis/artifactcache/caches') && req.method === 'POST') {
            const q = JSON.parse(body.toString())
            const id = nextId++
            idToEntry.set(id, {key: q.key, version: q.version, chunks: []})
            res.writeHead(200, {'Content-Type': 'application/json'})
            res.end(JSON.stringify({cacheId: id}))
            return
          }
          const patchMatch = url.pathname.match(/\/_apis\/artifactcache\/caches\/(\d+)$/)
          if (patchMatch && req.method === 'PATCH') {
            const rec = idToEntry.get(Number(patchMatch[1]))
            rec.chunks.push(body)
            res.writeHead(200, {'Content-Type': 'application/json'})
            res.end('{}')
            return
          }
          if (patchMatch && req.method === 'POST') {
            const rec = idToEntry.get(Number(patchMatch[1]))
            const bytes = Buffer.concat(rec.chunks)
            normalEntries.set(`${rec.key}|${rec.version}`, bytes)
            uploads.push({key: rec.key, version: rec.version, bytes})
            res.writeHead(200, {'Content-Type': 'application/json'})
            res.end('{}')
            return
          }
          res.writeHead(404)
          res.end('{}')
        })
      })
      await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
      try {
        const {port} = server.address()
        const commonEnv = {
          RUNHERD_URL: `http://127.0.0.1:${port}`,
          ACTIONS_CACHE_URL: `http://127.0.0.1:${port}/`,
          ACTIONS_RUNTIME_TOKEN: 'tok',
          GITHUB_SERVER_URL: 'https://ghes.example',
          GITHUB_WORKSPACE: ws,
          RUNNER_TEMP: tmp,
        }

        // Seed B's primary-key normal cache (with marker because A is a volume) using cwd=ws.
        const runCacheCall = async (fnBody, cwd, envVars) => {
          const script = path.join(tmp, `probe-${Math.random().toString(36).slice(2)}.mjs`)
          const cacheMod = path.resolve(import.meta.dirname, '..', 'dist', 'cache.js')
          fs.writeFileSync(script, `import {restoreCache, saveCache} from ${JSON.stringify(cacheMod)}\n${fnBody}\n`)
          return new Promise((resolve, reject) => {
            const child = spawn(process.execPath, [script], {cwd, env: {...process.env, ...envVars}})
            let out = ''
            let err = ''
            child.stdout.on('data', d => (out += d))
            child.stderr.on('data', d => (err += d))
            child.on('error', reject)
            child.on('close', code => code === 0 ? resolve(out) : reject(new Error(`exit ${code}: ${err}${out}`)))
          })
        }
        if (restKey === 'k-1') {
          fs.mkdirSync(path.join(ws, 'B'), {recursive: true})
          fs.writeFileSync(path.join(ws, 'B', 'v.txt'), 'b-v1')
          const markerPath = path.join(tmp, 'runherd-cache')
          fs.writeFileSync(markerPath, '')
          await runCacheCall(`await saveCache(${JSON.stringify(['B', markerPath])}, 'k-1')`, ws, commonEnv)
          uploads.length = 0
        }

        // Job 1 restore.
        fs.rmSync(path.join(ws, 'B'), {recursive: true, force: true})
        const out1 = path.join(tmp, 'out1')
        const state1 = path.join(tmp, 'state1')
        fs.writeFileSync(out1, '')
        fs.writeFileSync(state1, '')
        const r1 = await runAction('dist/restore.js', {
          ...commonEnv,
          GITHUB_OUTPUT: out1,
          GITHUB_STATE: state1,
          INPUT_KEY: 'k-1',
          'INPUT_RESTORE-KEYS': 'old-',
          INPUT_PATH: order.join('\n'),
        }, ws)
        assert.equal(r1.status, 0, `${name} restore1: ${r1.stderr}${r1.stdout}`)
        const savedState = JSON.parse(parseOutputFile(state1).found)
        assert.deepEqual(savedState.rest, ['B'], name)
        assert.equal(savedState.restKey, restKey, name)
        if (restKey === 'k-1') {
          assert.equal(fs.readFileSync(path.join(ws, 'B', 'v.txt'), 'utf8'), 'b-v1', `${name}: seeded B restored`)
        }

        // Job 1 updates A and ensures B exists for post save.
        fs.mkdirSync(path.join(ws, 'A'), {recursive: true})
        fs.writeFileSync(path.join(ws, 'A', 'v.txt'), 'a-updated')
        fs.mkdirSync(path.join(ws, 'B'), {recursive: true})
        fs.writeFileSync(path.join(ws, 'B', 'v.txt'), 'b-v1')

        // Job 1 save.
        const stateForSave = omittedSavedPaths
          ? {...savedState, paths: undefined}
          : savedState
        const s1 = await runAction('dist/save.js', {
          ...commonEnv,
          INPUT_PATH: order.join('\n'),
          STATE_found: JSON.stringify(stateForSave),
        }, ws)
        assert.equal(s1.status, 0, `${name} save1: ${s1.stderr}${s1.stdout}`)
        assert.equal(uploads.length, expectNormalSaves, `${name}: normal upload count`)

        if (expectSavedPaths) {
          // Verify next restore hits the expected normal cache version and updates A.
          phase = 'restore2'
          const ws2 = path.join(root, 'ws2')
          fs.mkdirSync(ws2, {recursive: true})
          const out2 = path.join(tmp, 'out2')
          const state2 = path.join(tmp, 'state2')
          fs.writeFileSync(out2, '')
          fs.writeFileSync(state2, '')
          const nextTemp = path.join(root, 'runner-2', 'tmp')
          fs.mkdirSync(nextTemp, {recursive: true})
          const r2 = await runAction('dist/restore.js', {
            ...commonEnv,
            RUNNER_TEMP: nextTemp,
            GITHUB_WORKSPACE: ws2,
            GITHUB_OUTPUT: out2,
            GITHUB_STATE: state2,
            INPUT_KEY: 'k-1',
            'INPUT_RESTORE-KEYS': 'old-',
            INPUT_PATH: order.join('\n'),
          }, ws2)
          assert.equal(r2.status, 0, `${name} restore2: ${r2.stderr}${r2.stdout}`)
          assert.equal(parseOutputFile(out2)['cache-hit'], expectNextHit, `${name}: next cache-hit`)
          if (expectSavedPaths.includes('A')) {
            assert.equal(fs.readFileSync(path.join(ws2, 'A', 'v.txt'), 'utf8'), 'a-updated', `${name}: updated A restored`)
          }
          // Check whether marker was included in saved archive (using cwd=probeWs).
          const markerPath = path.join(tmp, 'runherd-cache')
          const wantMarker = expectSavedPaths.length < order.length
          const probeWs = path.join(root, 'probe')
          fs.mkdirSync(probeWs, {recursive: true})
          const probeOut = await runCacheCall(
            `const found = await restoreCache(${JSON.stringify(wantMarker ? [...expectSavedPaths, markerPath] : expectSavedPaths)}, 'k-1', [], {lookupOnly: true}); console.log('FOUND=' + String(found))`,
            probeWs,
            {...commonEnv, GITHUB_WORKSPACE: probeWs},
          )
          assert.match(probeOut, /FOUND=k-1/, `${name}: expected saved path set ${JSON.stringify(expectSavedPaths)} (marker=${wantMarker})`)
          if (expectSavedPaths.includes('A')) {
            // Confirm B's version was not overwritten and A's archive really contains updated A.
            assert.equal(uploads.length, 1, name)
            const noMarkerOut = await runCacheCall(
              `const found = await restoreCache(${JSON.stringify(expectSavedPaths)}, 'k-1', [], {lookupOnly: true}); console.log('FOUND=' + String(found))`,
              probeWs,
              {...commonEnv, GITHUB_WORKSPACE: probeWs},
            )
            assert.match(noMarkerOut, wantMarker ? /FOUND=undefined/ : /FOUND=k-1/, `${name}: marker presence check`)
          }
        }
      } finally {
        server.closeAllConnections?.()
        await new Promise(resolve => server.close(resolve))
      }
    }

    // Core regression (#10): A fails, B succeeds, order [A, B] and [B, A].
    await runCase({
      name: 'swapped path [A, B]: A fail, B ok saves A+marker and next restore hits',
      order: ['A', 'B'],
      volSaveResult: {A: 'fail', B: 'ok'},
      restKey: 'k-1',
      expectNormalSaves: 1,
      expectSavedPaths: ['A'],
      expectNextHit: 'true',
    })
    await runCase({
      name: 'swapped path [B, A]: A fail, B ok saves A+marker and next restore hits',
      order: ['B', 'A'],
      volSaveResult: {A: 'fail', B: 'ok'},
      restKey: 'k-1',
      expectNormalSaves: 1,
      expectSavedPaths: ['A'],
      expectNextHit: 'true',
    })
    // Normal controls.
    await runCase({
      name: 'both volume saves succeed: 0 normal saves',
      order: ['A', 'B'],
      volSaveResult: {A: 'ok', B: 'ok'},
      restKey: 'k-1',
      expectNormalSaves: 0,
    })
    await runCase({
      name: 'both volume saves fail: saves [A, B] without marker',
      order: ['A', 'B'],
      volSaveResult: {A: 'fail', B: 'fail'},
      restKey: 'k-1',
      expectNormalSaves: 1,
      expectSavedPaths: ['A', 'B'],
      expectNextHit: 'true',
    })
    await runCase({
      name: 'only A succeeds, B fails: keeps B existing normal cache (0 saves)',
      order: ['A', 'B'],
      volSaveResult: {A: 'ok', B: 'fail'},
      restKey: 'k-1',
      expectNormalSaves: 0,
    })
    await runCase({
      name: 'no primary normal cache (miss): saves A+marker',
      order: ['A', 'B'],
      volSaveResult: {A: 'fail', B: 'ok'},
      restKey: undefined,
      expectNormalSaves: 1,
      expectSavedPaths: ['A'],
      expectNextHit: 'true',
    })
    await runCase({
      name: 'legacy state without savedPaths does not falsely skip save',
      order: ['A', 'B'],
      volSaveResult: {A: 'fail', B: 'ok'},
      restKey: 'k-1',
      omittedSavedPaths: true,
      expectNormalSaves: 1,
      expectSavedPaths: ['A'],
      expectNextHit: 'true',
    })
  })

  it('rejects ambiguous Windows segments and ADS in all entry and link targets while keeping valid paths', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const home = path.join(root, 'home')
    const tmp = path.join(root, 'tmp')
    fs.mkdirSync(path.join(ws, 'node_modules'), {recursive: true})
    fs.mkdirSync(home, {recursive: true})
    fs.mkdirSync(tmp, {recursive: true})

    // POSIX control: colons and trailing dots/spaces are allowed on non-Windows.
    const posixArchive = path.join(root, 'posix.tgz')
    fs.writeFileSync(posixArchive, buildTarGzBytes([
      {name: 'node_modules/file:1', content: 'colon'},
      {name: 'node_modules/trail.', content: 'dot'},
    ]))
    await withEnv({GITHUB_WORKSPACE: ws, RUNNER_TEMP: tmp}, () =>
      extractTar(posixArchive, 'gzip', ['node_modules']))
    assert.equal(fs.readFileSync(path.join(ws, 'node_modules/file:1'), 'utf8'), 'colon')
    assert.equal(fs.readFileSync(path.join(ws, 'node_modules/trail.'), 'utf8'), 'dot')

    const symCases = [
      {label: 'symlink trailing space dotdot', entries: [{name: 'node_modules/s', type: '2', linkname: '.. /evil.txt'}]},
      {label: 'symlink dot-space-dot', entries: [{name: 'node_modules/s', type: '2', linkname: '.. ./evil.txt'}]},
      {label: 'symlink trailing dot dir', entries: [{name: 'node_modules/s', type: '2', linkname: 'dir./file.txt'}]},
      {label: 'symlink ADS target', entries: [{name: 'node_modules/s', type: '2', linkname: 'ok.txt:stream'}]},
      {label: 'symlink UNC target', entries: [{name: 'node_modules/s', type: '2', linkname: '\\\\server\\share\\x'}]},
      {label: 'symlink drive-relative target', entries: [{name: 'node_modules/s', type: '2', linkname: 'C:evil.txt'}]},
    ]
    const symPaths = symCases.map((c, i) => {
      const p = path.join(root, `sym-${i}.tgz`)
      fs.writeFileSync(p, buildTarGzBytes(c.entries))
      return {label: c.label, path: p}
    })
    const hlBad = path.join(root, 'hl-bad.tgz')
    fs.writeFileSync(hlBad, buildTarGzBytes([
      {name: 'node_modules/ok.txt', content: 'ok'},
      {name: 'node_modules/h', type: '1', linkname: 'node_modules/ok.txt:stream'},
    ]))
    const memberBad = path.join(root, 'member-bad.tgz')
    fs.writeFileSync(memberBad, buildTarGzBytes([
      {name: 'node_modules/.. /.. /evil.txt', content: 'nope'},
    ]))

    const safeTarUrl = new URL('../src/safe-tar.js', import.meta.url).href
    const script = `
      import assert from 'node:assert/strict';
      Object.defineProperty(process, 'platform', { value: 'win32', configurable: true });
      const { buildAllowedRoots, resolveArchiveMember, extractTar } = await import(${JSON.stringify(safeTarUrl)});
      const roots = buildAllowedRoots(['node_modules', '~/.npm'], {
        workspace: ${JSON.stringify(ws)},
        home: ${JSON.stringify(home)},
        marker: '',
      });
      // Legitimate Windows-compatible controls
      assert.equal(resolveArchiveMember('NODE_MODULES/.cache/my file.tar.gz', roots).rel, '.cache/my file.tar.gz');
      assert.equal(resolveArchiveMember('node_modules/./a.b', roots).rel, 'a.b');
      assert.equal(resolveArchiveMember('../../../users/runner/.NPM/pkg.tgz', roots).rel, 'pkg.tgz');
      // Ambiguous member names
      const badMembers = [
        'node_modules/.. /.. /evil.txt',
        'node_modules/.. ./evil.txt',
        'node_modules/.../evil.txt',
        'node_modules/. /evil.txt',
        'node_modules/dir./file.txt',
        'node_modules/dir /file.txt',
        'node_modules/file.txt.',
        'node_modules/file.txt ',
        'node_modules/file.txt\\t',
        'node_modules/file.txt:stream',
        'node_modules/file.txt::$DATA',
        'node_modules/:stream',
        'C:relative.txt',
        'C:',
        '//server/share/evil.txt',
        '\\\\\\\\?\\\\C:\\\\evil.txt',
      ];
      for (const name of badMembers) {
        assert.throws(() => resolveArchiveMember(name, roots), /Windows/, name);
      }
      await assert.rejects(() => extractTar(${JSON.stringify(memberBad)}, 'gzip', ['node_modules']), /Windows/);
      await assert.rejects(() => extractTar(${JSON.stringify(hlBad)}, 'gzip', ['node_modules']), /Windows/);
      for (const s of ${JSON.stringify(symPaths)}) {
        await assert.rejects(() => extractTar(s.path, 'gzip', ['node_modules']), /Windows/, s.label);
      }
      console.log('ok');
    `
    const res = spawnSync(process.execPath, ['--input-type=module', '-e', script], {
      env: {...process.env, GITHUB_WORKSPACE: ws, RUNNER_TEMP: tmp, HOME: home},
      encoding: 'utf8',
    })
    assert.equal(res.status, 0, res.stderr + res.stdout)
    assert.equal(res.stdout.trim(), 'ok')
  })

  it('bounds extracted bytes, stream bytes, entry count, and compression ratio', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const tmp = path.join(root, 'tmp')
    fs.mkdirSync(ws)
    fs.mkdirSync(tmp)

    const smallArchive = path.join(root, 'small.tgz')
    fs.writeFileSync(smallArchive, buildTarGzBytes([
      {name: 'node_modules/a.txt', content: 'A'.repeat(2048)},
      {name: 'node_modules/b.txt', content: 'B'.repeat(2048)},
      {name: 'node_modules/c.txt', content: 'C'.repeat(2048)},
    ]))
    const prevWs = process.env.GITHUB_WORKSPACE
    const prevTmp = process.env.RUNNER_TEMP
    process.env.GITHUB_WORKSPACE = ws
    process.env.RUNNER_TEMP = tmp
    try {
      await assert.rejects(
        () => extractTar(smallArchive, 'gzip', ['node_modules'], {maxExtractedBytes: 3000}),
        /extracted file size exceeds limit/,
      )
      await assert.rejects(
        () => extractTar(smallArchive, 'gzip', ['node_modules'], {maxEntries: 2}),
        /entry count exceeds limit/,
      )
      await assert.rejects(
        () => extractTar(smallArchive, 'gzip', ['node_modules'], {maxStreamBytes: 1024}),
        /decompressed size exceeds limit/,
      )
      assert.equal(fs.existsSync(path.join(ws, 'node_modules/a.txt')), false)

      // Default limits: legitimate small archive succeeds.
      await extractTar(smallArchive, 'gzip', ['node_modules'])
      assert.equal(fs.readFileSync(path.join(ws, 'node_modules/a.txt'), 'utf8').length, 2048)

      // Default compression ratio limit stops a >64 MiB zero-filled gzip bomb (~70 KB compressed).
      const bombPath = path.join(root, 'bomb.tgz')
      const bombData = buildTarBytes([{name: 'node_modules/bomb.bin', content: Buffer.alloc(66 * 1024 * 1024)}])
      fs.writeFileSync(bombPath, zlib.gzipSync(bombData))
      await assert.rejects(
        () => extractTar(bombPath, 'gzip', ['node_modules']),
        /compression ratio limit/,
      )
      assert.equal(fs.existsSync(path.join(ws, 'node_modules/bomb.bin')), false)
    } finally {
      if (prevWs === undefined) delete process.env.GITHUB_WORKSPACE
      else process.env.GITHUB_WORKSPACE = prevWs
      if (prevTmp === undefined) delete process.env.RUNNER_TEMP
      else process.env.RUNNER_TEMP = prevTmp
    }
  })

  it('honors ! exclusion patterns on restore (including globs, dirs, marker, and links)', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const home = path.join(root, 'home')
    const tmp = path.join(root, 'tmp')
    const markerFile = path.join(tmp, 'runherd-cache')
    fs.mkdirSync(ws)
    fs.mkdirSync(home)
    fs.mkdirSync(tmp)

    const roots = buildAllowedRoots(
      ['dist', '!dist/*.map', '!dist/secret/**', '~/.npm', '!~/.npm/_secret', markerFile, `!${markerFile}`],
      {workspace: ws, home, marker: markerFile},
    )
    // Legitimate controls
    assert.equal(resolveArchiveMember('dist/app.js', roots).rel, 'app.js')
    assert.equal(resolveArchiveMember('dist/', roots, {isDir: true}).rel, '')
    assert.equal(resolveArchiveMember('dist/sub/', roots, {isDir: true}).rel, 'sub')
    assert.equal(resolveArchiveMember('../../../home/runner/.npm/ok.tgz', roots).rel, 'ok.tgz')

    // Exclusions always win over positive roots and marker
    assert.throws(() => resolveArchiveMember('dist/app.js.map', roots), /excluded/)
    assert.throws(() => resolveArchiveMember('dist/secret/', roots, {isDir: true}), /excluded/)
    assert.throws(() => resolveArchiveMember('dist/secret/key.txt', roots), /excluded/)
    assert.throws(() => resolveArchiveMember('../../../home/runner/.npm/_secret/tok', roots), /excluded/)
    assert.throws(() => resolveArchiveMember(markerFile, roots), /excluded/)

    // Sub-directory matching non-** exclusion prefix must NOT be wrongly excluded
    const subRoots = buildAllowedRoots(['dist', '!dist/sub/*.map'], {workspace: ws, home, marker: ''})
    assert.equal(resolveArchiveMember('dist/sub/', subRoots, {isDir: true}).rel, 'sub')
    assert.equal(resolveArchiveMember('dist/sub/ok.js', subRoots).rel, 'sub/ok.js')
    assert.throws(() => resolveArchiveMember('dist/sub/bad.map', subRoots), /excluded/)

    // Malformed exclusion fails closed
    assert.throws(
      () => buildAllowedRoots(['dist', '!dist/{a,b'], {workspace: ws, home, marker: ''}),
      /exclusion/,
    )

    // Symlink targeting an excluded path is rejected during extraction
    const prevWs = process.env.GITHUB_WORKSPACE
    const prevTmp = process.env.RUNNER_TEMP
    process.env.GITHUB_WORKSPACE = ws
    process.env.RUNNER_TEMP = tmp
    try {
      const exclLink = path.join(root, 'excl-link.tgz')
      fs.writeFileSync(exclLink, buildTarGzBytes([
        {name: 'dist/link', type: '2', linkname: 'secret/key.txt'},
      ]))
      await assert.rejects(
        () => extractTar(exclLink, 'gzip', ['dist', '!dist/secret/**']),
        /excluded/,
      )
      fs.writeFileSync(exclLink, buildTarGzBytes([{name: 'dist/link', type: '2', linkname: 'secret'}]))
      await assert.rejects(() => extractTar(exclLink, 'gzip', ['dist', '!dist/secret/**']), /excluded/)
      const exclHardlink = path.join(root, 'excl-hl.tgz')
      fs.writeFileSync(exclHardlink, buildTarGzBytes([
        {name: 'dist/hl', type: '1', linkname: 'dist/app.js.map'},
      ]))
      await assert.rejects(
        () => extractTar(exclHardlink, 'gzip', ['dist', '!dist/*.map']),
        /excluded/,
      )
    } finally {
      if (prevWs === undefined) delete process.env.GITHUB_WORKSPACE
      else process.env.GITHUB_WORKSPACE = prevWs
      if (prevTmp === undefined) delete process.env.RUNNER_TEMP
      else process.env.RUNNER_TEMP = prevTmp
    }
  })

  it('supports relative declared paths outside workspace without allowing symlink escapes', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const shared = path.join(root, 'shared')
    const elsewhere = path.join(root, 'elsewhere')
    const tmp = path.join(root, 'tmp')
    fs.mkdirSync(ws)
    fs.mkdirSync(shared)
    fs.mkdirSync(elsewhere)
    fs.mkdirSync(tmp)
    fs.symlinkSync(elsewhere, path.join(ws, 'escape-link'))
    fs.symlinkSync(elsewhere, path.join(root, 'sym-shared'))

    // Legitimate ../shared and ../shared/**/*.json
    const roots = buildAllowedRoots(['../shared', '../shared/**/*.json'], {workspace: ws, home: root, marker: ''})
    assert.equal(resolveArchiveMember('../shared/data.txt', roots).rel, 'data.txt')
    assert.throws(() => resolveArchiveMember('../other/data.txt', roots), /escapes/)

    // Symlink escape from inside workspace or symlink divergence on ../sym-shared still throw
    assert.throws(
      () => buildAllowedRoots(['escape-link'], {workspace: ws, home: root, marker: ''}),
      /symlink/,
    )
    assert.throws(
      () => buildAllowedRoots(['../sym-shared'], {workspace: ws, home: root, marker: ''}),
      /symlink/,
    )

    const prevWs = process.env.GITHUB_WORKSPACE
    const prevTmp = process.env.RUNNER_TEMP
    process.env.GITHUB_WORKSPACE = ws
    process.env.RUNNER_TEMP = tmp
    try {
      const archive = path.join(root, 'shared.tgz')
      fs.writeFileSync(archive, buildTarGzBytes([
        {name: '../shared/ok.txt', content: 'shared-ok'},
      ]))
      await extractTar(archive, 'gzip', ['../shared'])
      assert.equal(fs.readFileSync(path.join(shared, 'ok.txt'), 'utf8'), 'shared-ok')
    } finally {
      if (prevWs === undefined) delete process.env.GITHUB_WORKSPACE
      else process.env.GITHUB_WORKSPACE = prevWs
      if (prevTmp === undefined) delete process.env.RUNNER_TEMP
      else process.env.RUNNER_TEMP = prevTmp
    }
  })

  it('volumes.js recognizes brace globs and fails closed on malformed braces', () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    fs.mkdirSync(ws)
    withEnv({RUNHERD_URL: 'http://127.0.0.1:1', GITHUB_WORKSPACE: ws}, () => {
      assert.deepEqual(volumePaths(['deps/{a,b}']), [])
      assert.deepEqual(volumePaths(['deps/a', 'deps/{a,b}']), [])
      assert.deepEqual(volumePaths(['deps/c', 'deps/{a,b}']), ['deps/c'])
      assert.deepEqual(volumePaths(['deps', 'deps/{a,b}']), [])
      assert.deepEqual(volumePaths(['deps/a', 'deps/{a,b']), [])
      assert.deepEqual(volumePaths(['deps/a', 'deps/' + '{x,y}'.repeat(9)]), [])
    })
  })

  it('normalizes RUNNER_TEMP marker path in cache version hash across runners', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const tmp1 = path.join(root, 'runner-temp-1')
    const tmp2 = path.join(root, 'runner-temp-2')
    fs.mkdirSync(ws)
    fs.mkdirSync(tmp1)
    fs.mkdirSync(tmp2)
    const versions = []
    const server = http.createServer((req, res) => {
      const u = new URL(req.url, 'http://127.0.0.1')
      versions.push(u.searchParams.get('version'))
      res.writeHead(204)
      res.end()
    })
    await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
    try {
      const {port} = server.address()
      const cacheUrl = new URL('../dist/cache.js', import.meta.url).href
      const bin = noZstdPath(root)
      const lookup = async (tmpDir, paths) => {
        const script = `
          const { restoreCache } = await import(${JSON.stringify(cacheUrl)});
          await restoreCache(${JSON.stringify(paths)}, 'k-1', [], { lookupOnly: true });
        `
        await promisify(execFile)(process.execPath, ['--input-type=module', '-e', script], {
          cwd: ws,
          env: {
            ...process.env,
            GITHUB_WORKSPACE: ws,
            RUNNER_TEMP: tmpDir,
            ACTIONS_CACHE_URL: `http://127.0.0.1:${port}/`,
            ACTIONS_RUNTIME_TOKEN: 'tok',
            PATH: bin,
          },
          timeout: 15000,
        })
      }
      await lookup(tmp1, ['B', path.join(tmp1, 'runherd-cache')])
      await lookup(tmp2, ['B', path.join(tmp2, 'runherd-cache')])
      await lookup(tmp1, ['B'])
      assert.equal(versions.length, 3)
      assert.ok(versions[0])
      assert.equal(versions[0], versions[1], 'marker with different RUNNER_TEMP must produce identical version hash')
      assert.notEqual(versions[0], versions[2], 'with marker and without marker must still differ')
    } finally {
      server.closeAllConnections?.()
      await new Promise(resolve => server.close(resolve))
    }
  })

  it('extractTar fails closed when restore paths context is missing', async () => {
    const root = makeTemp()
    const ws = path.join(root, 'ws')
    const tmp = path.join(root, 'tmp')
    fs.mkdirSync(ws)
    fs.mkdirSync(tmp)
    const archive = path.join(root, 'unscoped.tgz')
    fs.writeFileSync(archive, buildTarGzBytes([{name: 'unrequested.txt', content: 'nope'}]))
    const prevWs = process.env.GITHUB_WORKSPACE
    const prevTmp = process.env.RUNNER_TEMP
    process.env.GITHUB_WORKSPACE = ws
    process.env.RUNNER_TEMP = tmp
    try {
      await assert.rejects(
        () => extractTar(archive, 'gzip'),
        /without declared restore paths context/,
      )
      await assert.rejects(
        () => extractTar(archive, 'gzip', null),
        /without declared restore paths context/,
      )
      await assert.rejects(() => extractTar(archive, 'gzip', []), /without declared restore paths context/)
      assert.equal(fs.existsSync(path.join(ws, 'unrequested.txt')), false)
    } finally {
      if (prevWs === undefined) delete process.env.GITHUB_WORKSPACE
      else process.env.GITHUB_WORKSPACE = prevWs
      if (prevTmp === undefined) delete process.env.RUNNER_TEMP
      else process.env.RUNNER_TEMP = prevTmp
    }
  })
})
