import assert from 'node:assert/strict'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import test from 'node:test'
import {buildAllowedRoots, createTar, extractTar, resolveArchiveMember} from '../src/safe-tar.js'

test('native tar round trip in a workspace with spaces', async t => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'cache-platform-'))
  const workspace = path.join(root, 'working directory')
  const archive = path.join(root, 'archive')
  const data = path.join(workspace, 'data')
  const member = path.join(data, 'a file')
  const env = {...process.env}
  t.after(() => {
    for (const name of ['GITHUB_WORKSPACE', 'RUNNER_TEMP', 'PATH', 'COPYFILE_DISABLE']) {
      if (env[name] === undefined) delete process.env[name]
      else process.env[name] = env[name]
    }
    fs.rmSync(root, {recursive: true, force: true})
  })
  process.env.GITHUB_WORKSPACE = workspace
  process.env.RUNNER_TEMP = root
  if (process.platform === 'darwin') {
    // Exercise the system bsdtar even when the runner has Homebrew gtar.
    process.env.PATH = '/usr/bin:/bin'
    process.env.COPYFILE_DISABLE = '1'
  }
  fs.mkdirSync(data, {recursive: true})
  fs.mkdirSync(archive)
  fs.writeFileSync(member, 'round trip')
  await createTar(archive, ['data'], 'gzip')
  fs.rmSync(data, {recursive: true})
  await extractTar(path.join(archive, 'cache.tgz'), 'gzip', ['data'])
  assert.equal(fs.readFileSync(member, 'utf8'), 'round trip')

  if (process.platform === 'win32') {
    const roots = buildAllowedRoots(['data'])
    assert.equal(resolveArchiveMember('DATA/a file', roots).rel, 'a file')
    for (const name of ['data/file.', 'data/file ', 'data/file:stream']) {
      assert.throws(() => resolveArchiveMember(name, roots), /Windows/)
    }
  }
})
