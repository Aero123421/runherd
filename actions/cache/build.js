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
// extraction, strict root validation, argv-based process spawning), pass
// X-Runherd-Lookup-Only on Runherd lookup-only requests while preserving
// upstream behavior for external servers, and ensure saveCacheV1 resets
// cacheId to -1 on upload failure instead of logging success.
const lookupModule = path.resolve('src/lookup.js')
const replaceOnce = (source, pattern, replacement, label, filePath) => {
  const matches = source.match(new RegExp(pattern.source, 'g')) || []
  if (matches.length !== 1) {
    throw new Error(`Expected exactly 1 ${label} in ${filePath}, found ${matches.length}`)
  }
  return source.replace(pattern, replacement)
}
const safeCacheOverrides = {
  name: 'safe cache overrides',
  setup({onResolve, onLoad}) {
    onResolve({filter: /\.\/internal\/tar\.js$/}, args => {
      if (args.importer.includes('@actions/cache')) {
        return {path: path.resolve('src/safe-tar.js')}
      }
      return undefined
    })
    onLoad({filter: /@actions\/cache[\\/]+lib[\\/]+internal[\\/]+cacheHttpClient\.js$/}, args => {
      let source = readFileSync(args.path, 'utf8')
      source = replaceOnce(
        source,
        /(import \{ getUserAgentString \} from '\.\/shared\/user-agent\.js';)/,
        `$1\nimport { LOOKUP_ONLY_HEADER, isRunherdLookupOnly, recordLookupScope } from ${JSON.stringify(lookupModule)};`,
        'cacheHttpClient import anchor',
        args.path,
      )
      source = replaceOnce(
        source,
        /(const response = yield retryTypedResponse\('getCacheEntry', \(\) => __awaiter\(this, void 0, void 0, function\* \(\) \{ return httpClient\.getJson\(getCacheApiUrl\(resource\)\); \}\)\);)/,
        `const lookupOnly = isRunherdLookupOnly();\n        const response = yield retryTypedResponse('getCacheEntry', () => __awaiter(this, void 0, void 0, function* () { return httpClient.getJson(getCacheApiUrl(resource), lookupOnly ? { [LOOKUP_ONLY_HEADER]: '1' } : {}); }));`,
        'getCacheEntry request',
        args.path,
      )
      source = replaceOnce(
        source,
        /(const cacheDownloadUrl = cacheResult === null \|\| cacheResult === void 0 \? void 0 : cacheResult\.archiveLocation;\r?\n\s*if \(!cacheDownloadUrl\) \{\r?\n\s*\/\/ Cache achiveLocation not found\. This should never happen, and hence bail out\.\r?\n\s*throw new Error\('Cache not found\.'\);\r?\n\s*\}\r?\n\s*core\.setSecret\(cacheDownloadUrl\);)/,
        `const cacheDownloadUrl = cacheResult === null || cacheResult === void 0 ? void 0 : cacheResult.archiveLocation;\n        if (lookupOnly) {\n            recordLookupScope(cacheResult === null || cacheResult === void 0 ? void 0 : cacheResult.scope);\n            if (!(cacheResult === null || cacheResult === void 0 ? void 0 : cacheResult.cacheKey)) {\n                return null;\n            }\n            if (cacheDownloadUrl) {\n                core.setSecret(cacheDownloadUrl);\n            }\n            core.debug(\`Cache Result:\`);\n            core.debug(JSON.stringify(cacheResult));\n            return cacheResult;\n        }\n        if (!cacheDownloadUrl) {\n            // Cache achiveLocation not found. This should never happen, and hence bail out.\n            throw new Error('Cache not found.');\n        }\n        core.setSecret(cacheDownloadUrl);`,
        'getCacheEntry archiveLocation check',
        args.path,
      )
      return {contents: source, loader: 'js'}
    })
    onLoad({filter: /@actions\/cache[\\/]+lib[\\/]+internal[\\/]+shared[\\/]+cacheTwirpClient\.js$/}, args => {
      let source = readFileSync(args.path, 'utf8')
      source = replaceOnce(
        source,
        /(import \{ maskSecretUrls \} from '\.\/util\.js';)/,
        `$1\nimport { LOOKUP_ONLY_HEADER, isRunherdLookupOnly, recordLookupScope } from ${JSON.stringify(lookupModule)};`,
        'cacheTwirpClient import anchor',
        args.path,
      )
      source = replaceOnce(
        source,
        /(const headers = \{\r?\n\s*'Content-Type': contentType\r?\n\s*\};\r?\n\s*try \{\r?\n\s*const \{ body \} = yield this\.retryableRequest\(\(\) => __awaiter\(this, void 0, void 0, function\* \(\) \{ return this\.httpClient\.post\(url, JSON\.stringify\(data\), headers\); \}\)\);)/,
        `const headers = {\n                'Content-Type': contentType\n            };\n            const isLookup = method === 'GetCacheEntryDownloadURL' && isRunherdLookupOnly();\n            if (isLookup) {\n                headers[LOOKUP_ONLY_HEADER] = '1';\n            }\n            try {\n                const { body } = yield this.retryableRequest(() => __awaiter(this, void 0, void 0, function* () { return this.httpClient.post(url, JSON.stringify(data), headers); }), isLookup);`,
        'CacheServiceClient.request',
        args.path,
      )
      source = replaceOnce(
        source,
        /(retryableRequest\(operation\) \{)/,
        `retryableRequest(operation, captureScope = false) {`,
        'CacheServiceClient.retryableRequest signature',
        args.path,
      )
      source = replaceOnce(
        source,
        /(if \(this\.isSuccessStatusCode\(statusCode\)\) \{\r?\n\s*return \{ response, body \};\r?\n\s*\})/,
        `if (this.isSuccessStatusCode(statusCode)) {\n                        if (captureScope && (body === null || body === void 0 ? void 0 : body.ok)) {\n                            recordLookupScope(body.scope);\n                        }\n                        return { response, body };\n                    }`,
        'CacheServiceClient.retryableRequest success branch',
        args.path,
      )
      return {contents: source, loader: 'js'}
    })
    onLoad({filter: /@actions\/cache[\\/]+lib[\\/]+cache\.js$/}, args => {
      let source = readFileSync(args.path, 'utf8')
      source = replaceOnce(
        source,
        /(import \* as core from '@actions\/core';)/,
        `$1\nimport { isRunherdLookupOnly } from ${JSON.stringify(lookupModule)};`,
        'cache.js import anchor',
        args.path,
      )
      source = replaceOnce(
        source,
        /(if \(!\(cacheEntry === null \|\| cacheEntry === void 0 \? void 0 : cacheEntry\.archiveLocation\)\) \{\r?\n\s*\/\/ Cache not found\r?\n\s*return undefined;\r?\n\s*\}\r?\n\s*if \(options === null \|\| options === void 0 \? void 0 : options\.lookupOnly\) \{\r?\n\s*core\.info\('Lookup only - skipping download'\);\r?\n\s*return cacheEntry\.cacheKey;\r?\n\s*\})/,
        `if (options === null || options === void 0 ? void 0 : options.lookupOnly) {\n                if (!(cacheEntry === null || cacheEntry === void 0 ? void 0 : cacheEntry.cacheKey)) {\n                    return undefined;\n                }\n                if (!(cacheEntry === null || cacheEntry === void 0 ? void 0 : cacheEntry.archiveLocation) && !isRunherdLookupOnly()) {\n                    return undefined;\n                }\n                core.info('Lookup only - skipping download');\n                return cacheEntry.cacheKey;\n            }\n            if (!(cacheEntry === null || cacheEntry === void 0 ? void 0 : cacheEntry.archiveLocation)) {\n                // Cache not found\n                return undefined;\n            }`,
        'restoreCacheV1 lookupOnly check',
        args.path,
      )
      source = replaceOnce(
        source,
        /(yield cacheHttpClient\.saveCache\(cacheId, archivePath, '', options\);\r?\n\s*\}\r?\n\s*catch \(error\) \{)/,
        '$1\n            cacheId = -1;',
        'saveCacheV1 catch block',
        args.path,
      )
      return {contents: source, loader: 'js'}
    })
    onLoad({filter: /@actions\/cache[\\/]+lib[\\/]+internal[\\/]+cacheUtils\.js$/}, args => {
      let source = readFileSync(args.path, 'utf8')
      source = replaceOnce(
        source,
        /(import \* as core from '@actions\/core';)/,
        `$1\nimport { normalizeCacheVersionPaths } from ${JSON.stringify(lookupModule)};`,
        'cacheUtils import anchor',
        args.path,
      )
      source = replaceOnce(
        source,
        /(export function getCacheVersion\(paths, compressionMethod, enableCrossOsArchive = false\) \{\r?\n\s*\/\/ don't pass changes upstream\r?\n\s*const components = )paths\.slice\(\);/,
        `$1normalizeCacheVersionPaths(paths);`,
        'getCacheVersion components',
        args.path,
      )
      return {contents: source, loader: 'js'}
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
  const pkgId = `${name}@${version}`
  const licenseFiles = readdirSync(dir)
    .filter(f => /^(licen[cs]e|copying|notice)/i.test(f))
    .sort()
  const sections = []
  for (const file of licenseFiles) {
    const text = readFileSync(`${dir}/${file}`, 'utf8').trim()
    if (text) sections.push(text)
  }
  // The npm tarball omits the repository license. Pin the fallback to this version.
  if (!sections.length && pkgId === '@nodable/entities@3.1.0') {
    const text = readFileSync(`licenses/${pkgId}/LICENSE`, 'utf8').trim()
    if (text) sections.push('Source: https://github.com/nodable/val-parsers/blob/b89ecb0d419969e2989b74c5304bc9b66931727e/LICENSE', text)
  }
  if (sections.length === 0) {
    throw new Error(`Missing license text for bundled package ${pkgId} (${dir})`)
  }
  licenses += `${name} ${version} (${license})\n\n`
  licenses += sections.join('\n\n') + '\n\n'
  licenses += '-'.repeat(80) + '\n\n'
}
writeFileSync('dist/licenses.txt', licenses)
