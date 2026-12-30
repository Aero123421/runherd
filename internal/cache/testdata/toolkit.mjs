// Uses @actions/cache like a step of a job does.
const [toolkit, call, path, key, ...restoreKeys] = process.argv.slice(2)
const cache = await import(toolkit + '/node_modules/@actions/cache/lib/cache.js')
const result = call === 'save'
  ? await cache.saveCache([path], key)
  : await cache.restoreCache([path], key, restoreKeys)
console.log('RESULT ' + JSON.stringify(result ?? null))
