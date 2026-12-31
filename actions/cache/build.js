// Bundles the action with its dependencies into dist, which is committed, because
// GitHub's runner starts actions as they are in the repository.
import {build} from 'esbuild'
import {readdirSync, readFileSync, rmSync, writeFileSync} from 'node:fs'
import path from 'node:path'

// Not minified: people should be able to read what they let into their jobs, and
// @actions/cache tells its errors apart by the names of their classes.
const options = {
  outdir: 'dist',
  bundle: true,
  format: 'esm',
  platform: 'node',
  target: 'node24',
  metafile: true,
  // Some dependencies are CommonJS and load parts of node with require.
  banner: {js: "import {createRequire} from 'node:module';const require=createRequire(import.meta.url);"},
}

// @actions/core brings an HTTP client along for something that this action does
// not use. Loading it would take longer than everything else, twice in each job.
const leaveOutUnused = {
  name: 'leave out what is not used',
  setup: ({onResolve, resolve}) =>
    onResolve({filter: /^@actions\/http-client/}, async ({path: id, pluginData, ...from}) =>
      pluginData === 'seen' ? undefined : {...(await resolve(id, {...from, pluginData: 'seen'})), sideEffects: false},
    ),
}

// Route @actions/cache archive operations through src/safe-tar.js (no `tar -P`
// extraction, strict root validation, argv-based process spawning) and ensure
// saveCacheV1 resets cacheId to -1 on upload failure instead of logging success.
const safeCacheOverrides = {
  name: 'safe cache overrides',
  setup({onResolve, onLoad}) {
    onResolve({filter: /\.\/internal\/tar\.js$/}, args => {
      if (args.importer.includes('@actions/cache')) {
        return {path: path.resolve('src/safe-tar.js')}
      }
      return undefined
    })
    onLoad({filter: /@actions\/cache[\\/]+lib[\\/]+cache\.js$/}, args => {
      const source = readFileSync(args.path, 'utf8')
      const pattern = /(yield cacheHttpClient\.saveCache\(cacheId, archivePath, '', options\);\r?\n\s*\}\r?\n\s*catch \(error\) \{)/
      const matches = source.match(new RegExp(pattern.source, 'g')) || []
      if (matches.length !== 1) {
        throw new Error(`Expected exactly 1 saveCacheV1 catch block in ${args.path}, found ${matches.length}`)
      }
      return {
        contents: source.replace(pattern, '$1\n            cacheId = -1;'),
        loader: 'js',
      }
    })
  },
}

rmSync('dist', {recursive: true, force: true})
const results = [
  await build({...options, entryPoints: ['src/cache.js'], plugins: [safeCacheOverrides]}),
  await build({...options, entryPoints: ['src/restore.js', 'src/save.js'], external: ['./cache.js'], plugins: [leaveOutUnused]}),
]

const packages = new Set()
for (const file of results.flatMap(r => Object.keys(r.metafile.inputs))) {
  const dir = file.match(/^.*node_modules\/(@[^/]+\/)?[^/]+/)?.[0]
  if (dir) packages.add(dir)
}
let licenses = ''
for (const dir of [...packages].sort()) {
  const {name, version, license} = JSON.parse(readFileSync(`${dir}/package.json`, 'utf8'))
  licenses += `${name} ${version} (${license})\n\n`
  for (const file of readdirSync(dir).filter(f => /^(licen[cs]e|copying|notice)/i.test(f))) {
    licenses += readFileSync(`${dir}/${file}`, 'utf8').trim() + '\n\n'
  }
  licenses += '-'.repeat(80) + '\n\n'
}
writeFileSync('dist/licenses.txt', licenses)
