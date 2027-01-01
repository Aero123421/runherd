// The web interface of Runherd. It shows what the admin API says and calls it for
// the few things one does by hand. Text from outside, such as names of jobs, only
// ever becomes text nodes.

import { answers, texts } from './ja.js';

const $ = id => document.getElementById(id);

/** h makes an element. Strings among the children become text. */
function h(tag, props, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(props ?? {})) {
    if (v == null || v === false) continue;
    if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else el.setAttribute(k, v === true ? '' : v);
  }
  el.append(...children.flat().filter(c => c != null && c !== false));
  return el;
}

// ---- languages

// The language is in a cookie because the page to sign in needs it as well.
const languages = { en: 'English', ja: '日本語' };
let language = document.cookie.match(/(?:^|; )runherd-lang=(\w+)/)?.[1];
if (!languages[language]) language = navigator.language.startsWith('ja') ? 'ja' : 'en';

const fill = (text, args) => text.replace(/\{(\d)\}/g, (_, n) => args[n]);

/** t returns a text in the person's language. The English text is its own key. */
const t = (text, ...args) => fill(language === 'ja' ? texts[text] ?? text : text, args);

/** some is a number of things. */
const some = (n, one, many) => t(n === 1 ? one : many, n);

const fixedSubjects = new Set(['machines', 'targets', 'audit log', 'clock', 'web interface']);
const subjectJa = new Map(answers.filter(([text]) => fixedSubjects.has(text)));
// Only placeholders that hold another server message or duration are translated.
const nestedArgs = new Map([
  ["1 job waits for {0}, which no machine can run: {1}", { 1: 'saidList' }],
  ["{0} jobs wait for {1}, which no machine can run: {2}", { 2: 'saidList' }],
  ["VMs fail there before they get a job: {0}", { 0: 'said' }],
  ["The clock of this server is {0} ahead of GitHub's.", { 0: 'duration' }],
  ["The clock of this server is {0} behind of GitHub's.", { 0: 'duration' }],
  ["GitHub: {0}", { 0: 'said' }],
  ["Image {0}: {1}", { 1: 'said' }],
  ["somebody used it in the last {0}", { 0: 'duration' }],
  ["{0} somebody used it in the last {1}", { 1: 'duration' }],
]);

const escape = text => text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
// The server joins reasons with “; ”, so only what follows a colon may have more than one.
const known = answers.filter(([text]) => !fixedSubjects.has(text)).map(([text, ja]) => [
  new RegExp(`^${text.split(/(\{\d\})/).map((s, i, all) =>
    i % 2 ? all[i - 1].endsWith(': ') ? '(.+?)' : '([^;]+?)' : escape(s)).join('')}$`, 's'),
  text,
  ja,
  nestedArgs.get(text) ?? null,
]);

function saidDuration(text) {
  if (language !== 'ja') {
    return text.replace(/\b(\d+h)0m0s\b|\b(\d+m)0s\b/g, '$1$2'); // as Go writes a duration
  }
  const full = text.match(/^(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?$/);
  if (!full || (!full[1] && !full[2] && !full[3])) return text;
  const parts = [['h', full[1], '{0} h'], ['m', full[2], '{0} min'], ['s', full[3], '{0} s']]
    .filter(([, value]) => value !== undefined);
  const nonZero = parts.filter(([, value]) => value !== '0');
  const shown = nonZero.length ? nonZero : [parts[parts.length - 1]];
  return shown.map(([, value, key]) => t(key, value)).join(' ');
}

/**
 * said translates what the server says, leaving names, commands, IDs and free-form
 * reasons untouched. Unknown parts stay as they are.
 */
function said(text, allowList = false) {
  if (!text) return text;
  for (const [pattern, en, ja, nested] of known) {
    const m = text.match(pattern);
    if (!m) continue;
    const args = m.slice(1).map((arg, i) => {
      const kind = nested?.[i];
      if (kind === 'duration') return saidDuration(arg);
      if (kind === 'said') return language === 'ja' ? said(arg, false) : arg;
      if (kind === 'saidList') return language === 'ja' ? said(arg, true) : arg;
      return arg;
    });
    return fill(language === 'ja' ? ja : en, args);
  }
  if (language !== 'ja' || !allowList) return text;
  const parts = text.split('; ');
  if (parts.length < 2) return text;
  const spoken = parts.map(part => said(part, false));
  return spoken.every((part, i) => part !== parts[i]) ? spoken.join('、') : text;
}

/** subjectText only translates built-in problem subjects, not machines with those names. */
function subjectText(p) {
  if (language !== 'ja' || !fixedSubjects.has(p.subject)) return p.subject;
  const msg = p.message ?? '';
  const isFixed =
    (p.subject === 'machines' && msg === 'There is no machine yet, so nothing can run.') ||
    (p.subject === 'targets' && msg === 'Nothing sends jobs here yet.') ||
    (p.subject === 'audit log' && (
      msg.startsWith('Could not ') ||
      msg === "the server's mark at the end of the audit log was removed" ||
      msg === "the server's mark at the end of the audit log was replaced" ||
      msg === 'the audit log was changed' ||
      msg.startsWith('the audit log was changed: ') ||
      msg.startsWith('the audit log was changed at or before event ')
    )) ||
    (p.subject === 'clock' && msg.startsWith('The clock of this server is ')) ||
    (p.subject === 'web interface' && (msg.startsWith('The certificate ') || msg.startsWith('It does not work: ')));
  return isFixed ? (subjectJa.get(p.subject) ?? p.subject) : p.subject;
}

function speak(to) {
  clearError();
  language = to;
  document.cookie = `runherd-lang=${to}; path=/; max-age=31536000; samesite=lax${location.protocol === 'https:' ? '; secure' : ''}`;
  stopTimers();
  started = false;
  shown = null;
  start();
}

// ---- talking to the server

class Failure extends Error {
  constructor(status, message) { super(message); this.status = status; }
}

// What the page asks for by itself does not keep a session alive, so an open page
// that nobody uses ends up signed out.
let used = Date.now(), pressedInContent = false;
for (const kind of ['pointerdown', 'keydown']) addEventListener(kind, () => { used = Date.now(); }, true);
addEventListener('pointerdown', e => { pressedInContent = e.button === 0 && Boolean($('content')?.contains(e.target)); }, true);
for (const kind of ['pointerup', 'pointercancel', 'contextmenu', 'dragstart']) addEventListener(kind, () => { pressedInContent = false; }, true);
addEventListener('blur', () => { pressedInContent = false; });

async function api(method, path, body, options = {}) {
  const headers = {};
  if (body !== undefined) headers['Content-Type'] = 'application/json';
  if (Date.now() - used > 60_000) headers['X-Runherd-Background'] = '1';
  let resp;
  try {
    resp = await fetch('/api/v1/' + path, {
      method,
      headers,
      body: body === undefined ? undefined : JSON.stringify(body),
      signal: options.signal,
    });
  } catch (err) {
    if (options.signal?.aborted || err?.name === 'AbortError') throw err;
    throw new Failure(0, t('The server does not answer.'));
  }
  if (resp.status === 204) return null;
  const answer = await resp.json().catch(() => ({}));
  if (!resp.ok) throw new Failure(resp.status, answer.message ? said(answer.message) : t('The server answers {0}.', resp.status));
  return answer;
}

const get = (path, options) => api('GET', path, undefined, options);
const withReason = (body, reason) => reason ? { ...body, reason } : body;
const part = encodeURIComponent;

// ---- showing things

const units = [[86400 * 2, 86400, '{0} days'], [3600 * 1.5, 3600, '{0} h'], [90, 60, '{0} min'], [0, 1, '{0} s']];

function span(seconds) {
  seconds = Math.max(0, seconds);
  const [, size, name] = units.find(([from]) => seconds >= from);
  return t(name, Math.floor(seconds / size));
}

/** usageTime formats cumulative durations in seconds, minutes or hours (never days). */
function usageTime(seconds) {
  seconds = Math.max(0, Number(seconds) || 0);
  if (seconds < 60) return t('{0} s', Math.round(seconds));
  if (seconds < 3600) return t('{0} min', Math.round(seconds / 60));
  return t('{0} h', (seconds / 3600).toFixed(1).replace(/\.0$/, ''));
}

const secondsBetween = (a, b) => (new Date(b) - new Date(a)) / 1000;
const clock = at => new Date(at).toLocaleString(language);

/** since is a time that stays right while the page is open. */
function since(at, form = '{0} ago') {
  if (!at) return '–';
  const el = h('time', { datetime: at, title: clock(at), 'data-form': form });
  tick(el);
  return el;
}

function tick(el) {
  el.textContent = t(el.dataset.form, span(secondsBetween(el.dateTime, Date.now())));
}

function size(bytes) {
  let unit = 0;
  while (bytes >= 1024 && unit < 4) { bytes /= 1024; unit++; }
  return `${unit && bytes < 100 ? bytes.toFixed(1) : Math.round(bytes)} ${['B', 'KiB', 'MiB', 'GiB', 'TiB'][unit]}`;
}

function gib(mib) {
  const v = mib / 1024;
  if (!v || Number.isInteger(v)) return String(v);
  if (v < 0.1) return v.toFixed(2);
  return v < 100 ? v.toFixed(1).replace(/\.0$/, '') : String(Math.round(v));
}

/** prose shows `commands` in a text of the server as such. */
const prose = text => said(text).split('`').map((s, i) => i % 2 ? h('code', null, s) : s);

const state = (kind, ...text) => h('span', { class: `state ${kind}` }, h('span', null, ...text));

/** use is a number out of a total with a small bar. */
function use(used, total, text) {
  const part = total ? Math.min(1, used / total) : 0, bar = h('b', { class: part > 0.9 && 'full' });
  bar.style.width = `${part * 100}%`;
  return h('span', { class: 'use' }, text, h('i', { 'aria-hidden': true }, bar));
}

/** table takes columns of [title, content of a row, class]. */
function table(columns, rows, empty, rowKey) {
  if (!rows.length) return h('p', { class: 'empty' }, empty);
  return h('div', { class: 'scroll' }, h('table', null,
    h('thead', null, h('tr', null, columns.map(([title, , cls]) => h('th', { scope: 'col', class: cls === 'number' && cls }, title)))),
    h('tbody', null, rows.map(row => h('tr', rowKey ? { 'data-row-key': rowKey(row) } : null, columns.map(([, cell, cls]) => h('td', { class: cls }, cell(row) || '–')))))));
}

/** panel is a box with a title, which may have a note at its right end. */
const panel = (title, note, ...content) => h('section', { class: 'panel' }, title && h('h2', null, title, note && h('span', null, note)), ...content);

const title = (text, ...buttons) => h('div', { class: 'title' }, h('h1', null, text), ...buttons);

/** below is the title of a page about one thing out of a list. */
const below = (list, to, text, ...buttons) => h('div', { class: 'title' },
  h('div', null, h('p', { class: 'path' }, h('a', { href: `#/${to}` }, list)), h('h1', null, text)), ...buttons);

const facts = rows => h('dl', { class: 'facts' }, rows.filter(([, v]) => v).flatMap(([k, v]) => [h('dt', null, k), h('dd', null, v)]));

// Only addresses of web pages become links, whatever the API says.
function isWeb(url) {
  if (typeof url !== 'string' || !/^https?:\/\//i.test(url)) return false;
  try {
    const u = new URL(url);
    return (u.protocol === 'https:' || u.protocol === 'http:') && u.hostname !== '' && !u.username && !u.password;
  } catch {
    return false;
  }
}
const link = (url, text) => isWeb(url) ? h('a', { href: url, rel: 'noopener noreferrer', target: '_blank' }, text) : text;

// ---- doing things

let me = { role: '' };
const ranks = { viewer: 1, operator: 2, admin: 3 };
const may = role => ranks[me.role] >= ranks[role];
const mayAll = role => may(role) && !me.targets?.length;

/** ask returns the reason that was entered, or null when the person said no. */
function ask(title, text, ok) {
  $('ask-title').textContent = title;
  $('ask-text').textContent = text;
  $('ask-reason').textContent = t('Reason, for the audit log');
  $('ask-cancel').textContent = t('Cancel');
  $('ask-ok').textContent = ok;
  const dialog = $('ask'), input = dialog.querySelector('input');
  input.value = '';
  dialog.returnValue = 'cancel';
  dialog.showModal();
  return new Promise(done => dialog.addEventListener('close', () => done(dialog.returnValue === 'ok' ? input.value.trim() : null), { once: true }));
}

/** action is a button that asks first and then calls the server. */
function action(label, title, text, call, key, extra) {
  return h('button', {
    'data-action': key,
    ...extra,
    async onclick(e) {
      const button = e.currentTarget;
      if (button.disabled) return;
      const reason = await ask(title, text, label);
      if (reason === null) return;
      const hadFocus = document.activeElement === button;
      button.disabled = true;
      try {
        clearError();
        await call(reason);
      } catch (err) {
        sayError(err.message);
      }
      button.disabled = false;
      if (hadFocus && (document.activeElement === button || document.activeElement === document.body)) {
        button.blur?.();
        $('main').focus({ preventScroll: true });
      }
      refresh();
    },
  }, label);
}

function say(text, ...more) {
  $('notice').dataset.kind = '';
  $('notice').hidden = !text;
  $('notice').replaceChildren(text ?? '', ...more);
}

function sayError(text) {
  $('alert-text').textContent = text ?? '';
  $('alert').hidden = !text;
}

function clearError() {
  const dismiss = $('alert-dismiss');
  const hadFocus = document.activeElement === dismiss;
  $('alert').hidden = true;
  $('alert-text').textContent = '';
  if (hadFocus) $('main').focus({ preventScroll: true });
}

// ---- pages

const jobStates = { queued: ['warn', () => t('Waiting')], assigned: ['warn', () => t('Starting')], running: ['busy', () => t('Running')], ending: ['busy', () => t('Ending')] };
const results = {
  succeeded: ['good', () => t('Succeeded')], success: ['good', () => t('Succeeded')],
  failed: ['bad', () => t('Failed')], failure: ['bad', () => t('Failed')],
  canceled: ['', () => t('Canceled')], cancelled: ['', () => t('Canceled')],
  '': ['', () => t('Finished')],
};

function jobState(j) {
  const result = (j.result ?? '').toLowerCase();
  const [kind, text] = (j.state === 'completed' ? results[result] : jobStates[j.state]) ?? ['', () => result || j.state];
  return state(kind, text());
}

const jobTook = j => j.started_at && span(secondsBetween(j.started_at, j.finished_at ?? Date.now()));

const jobTable = (jobs, empty, showHost = false) => table([
  [t('State'), jobState],
  [t('Job'), j => h('a', { href: `#/jobs/${part(j.id)}` }, j.name || j.id), 'wide'],
  [t('Repository'), j => showHost && j.host ? `${j.repo} (${j.host})` : j.repo, 'wide'],
  [t('Runs on'), j => h('code', null, j.label)],
  [t('Machine'), j => j.machine && (mayAll('viewer') ? h('a', { href: `#/machines/${part(j.machine)}` }, j.machine) : j.machine)],
  [t('Queued'), j => since(j.queued_at)],
  [t('Duration'), jobTook, 'number'],
], jobs, empty);

function machineState(m) {
  if (!m.online) return state('bad', t('Offline'), ' (', since(m.last_seen, 'for {0}'), ')');
  if (m.drained) return state('warn', t('Drained'));
  if (!m.state.accepting) return state('', t('Not now'), m.state.reason && `: ${said(m.state.reason)}`);
  if (m.resting_until && new Date(m.resting_until) > Date.now()) return state('warn', t('Resting'), m.rest_reason && `: ${said(m.rest_reason)}`);
  if (m.no_github_since) return state('bad', t('Its VMs do not reach GitHub'));
  return state('good', t('Ready'));
}

// Guests may share CPUs, so a machine can give more than it has.
const cpus = m => Math.floor(m.state.room.cpu * Math.max(m.state.cpu_ratio || 1, 1));
const cores = milli => String(Math.round(milli) / 1000);
const legacyMilli = (vcpu, ratio) => vcpu > 0 ? Math.ceil(vcpu * 1000 / Math.max(ratio || 1, 1) - 1e-9) : 0;
const hasReserve = m => m.used.cpu_reserve_milli > 0 && m.used.cpu_reserve_milli !== legacyMilli(m.used.cpu, m.state.cpu_ratio);

const machineTable = machines => table([
  [t('Machine'), m => h('a', { href: `#/machines/${part(m.name)}` }, m.name)],
  [t('State'), machineState, 'wide'],
  [t('System'), m => `${m.facts.platform.os}/${m.facts.platform.arch}`],
  [t('VMs'), m => String(m.instances), 'number'],
  [t('CPUs'), m => hasReserve(m)
    ? use(m.used.cpu_reserve_milli, m.state.room.cpu * 1000, `${cores(m.used.cpu_reserve_milli)} / ${m.state.room.cpu} (${t('{0} vCPUs', m.used.cpu)})`)
    : use(m.used.cpu, cpus(m), `${m.used.cpu} / ${cpus(m)}`)],
  [t('Memory'), m => use(m.used.memory_mib, m.state.room.memory_mib, `${gib(m.used.memory_mib)} / ${gib(m.state.room.memory_mib)} GiB`)],
], machines, t('No machine has joined yet. Run “runherd machine add” on the server.'));

const kinds = { ready: ['good', () => t('Ready')], failed: ['bad', () => t('Failed')], missing: ['warn', () => t('Missing')], building: ['busy', () => t('Being built')], fetching: ['busy', () => t('Being copied')] };

function imageState(phase) {
  const [kind, text] = kinds[phase] ?? ['busy', () => phase];
  return state(kind, text());
}

const rate = c => c.hits + c.misses ? `${Math.round(c.hits / (c.hits + c.misses) * 100)} %` : '–';

function usageCost(row, currency, missingRate = false) {
  if (row.pricing_excluded) return { billed: '–', cost: t('Excluded') };
  const jobs = row.jobs ?? 0;
  let unpriced = row.unpriced_jobs ?? 0;
  const excluded = row.excluded_jobs ?? 0;
  if (missingRate && unpriced === 0 && excluded === 0 && !row.priced_jobs) unpriced = jobs;
  if (jobs === 0) return { billed: '–', cost: '–' };
  if (excluded >= jobs) return { billed: '–', cost: t('Excluded') };
  if (unpriced >= jobs) return { billed: '–', cost: t('Unpriced') };
  if (unpriced + excluded >= jobs) return { billed: '–', cost: t('{0} unpriced, {1} excluded', unpriced, excluded) };
  const billed = usageTime(row.billed_seconds ?? 0);
  const base = row.cost || '0';
  if (unpriced > 0 && excluded > 0) return { billed, cost: t('{0} {1} ({2} unpriced, {3} excluded)', base, currency, unpriced, excluded) };
  if (unpriced > 0) return { billed, cost: t('{0} {1} ({2} unpriced)', base, currency, unpriced) };
  if (excluded > 0) return { billed, cost: t('{0} {1} ({2} excluded)', base, currency, excluded) };
  return { billed, cost: `${base} ${currency}` };
}

/** numbers takes rows of [title, number, what follows it]. */
const numbers = rows => h('dl', { class: 'panel numbers' }, rows.filter(Boolean).map(([k, v, more]) => h('div', null, h('dt', null, k), h('dd', null, String(v), more && h('small', null, more)))));

const pages = {
  async overview(_arg, signal) {
    const [o, jobs] = await Promise.all([get('overview', { signal }), get('jobs?limit=15', { signal })]);
    const on = o.machines.filter(m => m.online), sum = of => on.reduce((n, m) => n + of(m), 0);
    return {
      overview: o,
      content: [
        title(t('Overview'),
          mayAll('operator') && !o.paused && action(t('Pause everything'), t('Pause everything?'), t('Running jobs go on, but nothing new starts until somebody resumes.'), reason => api('POST', 'pause', withReason({}, reason)))),
        numbers([
          [t('Running jobs'), o.running],
          [t('Waiting jobs'), o.queued],
          mayAll('viewer') && [t('Machines online'), on.length, `/ ${o.machines.length}`],
          mayAll('viewer') && (on.some(hasReserve)
            ? [t('Cores reserved'), cores(sum(m => m.used.cpu_reserve_milli || legacyMilli(m.used.cpu, m.state.cpu_ratio))), `/ ${sum(m => m.state.room.cpu)}`]
            : [t('CPUs in use'), sum(m => m.used.cpu), `/ ${sum(cpus)}`]),
          [t('Cache'), size(o.cache.bytes)],
          mayAll('viewer') && [t('Cache hits'), rate(o.cache)],
        ]),
        o.problems?.length ? panel(t('Needs attention'), some(o.problems.length, '{0} entry', '{0} entries'), h('ul', { class: 'problems' }, o.problems.map(p =>
          h('li', null, h('strong', null, subjectText(p)), h('p', null, prose(p.message)), p.fix && h('p', { class: 'soft' }, prose(p.fix)))))) : null,
        panel(t('Latest jobs'), h('a', { href: '#/jobs' }, t('Show all')), jobTable(jobs, t('No jobs yet.'))),
        mayAll('viewer') && panel(t('Machines'), null, machineTable(o.machines)),
        panel(t('Sources of jobs'), null, table([
          [t('Name'), s => link(s.url, s.name), 'wide'],
          [t('State'), s => s.paused ? state('warn', t('Paused')) : s.error ? state('bad', prose(s.error)) : state('good', t('Ready')), 'wide'],
          [t('Running'), s => String(s.running), 'number'],
          [t('Waiting'), s => String(s.queued), 'number'],
          [t('Use it with'), s => s.labels?.map(l => h('div', null, h('code', null, `runs-on: ${l}`)))],
          ['', s => may('operator') && (s.paused
            ? action(t('Resume'), t('Take jobs from {0} again?', s.name), t('Jobs that wait at GitHub start right away.'), reason => api('PATCH', `targets/${part(s.id)}`, withReason({ paused: false }, reason)), 'resume')
            : action(t('Pause'), t('Pause {0}?', s.name), t('Running jobs go on, and the others wait at GitHub for up to a day.'), reason => api('PATCH', `targets/${part(s.id)}`, withReason({ paused: true }, reason)), 'pause')), 'actions'],
        ], o.targets, t('GitHub is not connected yet. Run “runherd github connect”.'), s => s.id)),
      ],
    };
  },

  async jobs(_arg, signal) {
    const q = new URLSearchParams({ limit: '100' });
    if (filter.state) q.set('state', filter.state);
    if (filter.repo) q.set('repo', filter.repo);
    if (filter.host) q.set('host', filter.host);
    const jobs = await get('jobs?' + q, { signal });
    const hosts = new Set(jobs.map(j => j.host).filter(Boolean));
    const showHost = Boolean(filter.host) || hosts.size > 1;
    return [panel(t('Jobs'), jobs.length === 100 ? t('The latest {0}', 100) : some(jobs.length, '{0} entry', '{0} entries'), jobTable(jobs, t('No jobs match.'), showHost))];
  },

  async job(id, signal) {
    const j = await get(`jobs/${part(id)}`, { signal }), o = j.outcome;
    const end = j.finished_at, start = j.started_at, name = j.name || j.id;
    return [
      below(t('Jobs'), 'jobs', name,
        may('operator') && j.state !== 'completed' && Boolean(j.instance) && action(t('Stop job'), t('Stop {0}?', name), t('Its VM is turned off at once and the job fails.'), reason => api('POST', `jobs/${part(j.id)}/stop`, withReason({}, reason)))),
      j.waiting?.length ? panel(t('Why it waits'), null, h('ul', { class: 'plain' }, j.waiting.map(w => h('li', null, prose(w))))) : null,
      panel(t('Details'), null, facts([
        [t('State'), jobState(j)],
        [t('Repository'), j.repo],
        [t('At GitHub'), isWeb(j.url) && link(j.url, t('Open the job'))],
        [t('Workflow'), j.workflow && t('{0}, started by {1}', j.workflow, j.event)],
        [t('Runs on'), h('code', null, j.label)],
        [t('Machine'), j.machine && (mayAll('viewer') ? h('a', { href: `#/machines/${part(j.machine)}` }, j.machine) : j.machine)],
        [t('Queued'), clock(j.queued_at)],
        [t('Waited'), span(secondsBetween(j.queued_at, start ?? end ?? Date.now()))],
        [t('Duration'), jobTook(j)],
        [t('Average CPU usage'), o?.avg_cpu_milli > 0 && (o.avg_cpu_milli === 1000 ? t('1 core') : t('{0} cores', cores(o.avg_cpu_milli)))],
        [t('Memory'), o?.peak_memory_mib && t('up to {0}', size(o.peak_memory_mib * 1048576))],
        [t('Cache'), o && (o.cache_hits || o.cache_misses) ? t('{0} found, {1} not found', o.cache_hits ?? 0, o.cache_misses ?? 0) : null],
        [t('VM'), j.vm?.reason && prose(j.vm.reason)],
        [t('Refused'), j.report?.refused && prose(j.report.refused)],
      ])),
    ];
  },

  async machines(_arg, signal) {
    const machines = await get('machines', { signal });
    return [title(t('Machines')), panel(t('Machines'), some(machines.length, '{0} machine', '{0} machines'), machineTable(machines))];
  },

  async machine(name, signal) {
    const m = await get(`machines/${part(name)}`, { signal }), f = m.facts, room = m.state.room, at = `machines/${part(m.id)}`;
    return [
      below(t('Machines'), 'machines', m.name, mayAll('operator') && (m.drained
        ? action(t('Resume'), t('Give {0} jobs again?', m.name), t('It takes new jobs right away.'), reason => api('PATCH', at, withReason({ drained: false }, reason)))
        : action(t('Drain'), t('Drain {0}?', m.name), t('Its jobs finish, but it gets no new ones. Do this before you work on the machine.'), reason => api('PATCH', at, withReason({ drained: true }, reason))))),
      panel(t('Details'), null, facts([
        [t('State'), machineState(m)],
        [t('Drained because'), m.drained && m.drain_reason],
        [t('System'), t('{0}, {1} CPUs, {2} GiB of memory', f.os_version ?? f.platform.os, f.cpus, gib(f.memory_mib))],
        [t('For jobs'), t('{0} CPUs, {1} GiB of memory, {2} GiB of disk', room.cpu, gib(room.memory_mib), room.disk_gib)],
        [t('In use'), hasReserve(m)
          ? t('{0} of {1} cores ({2} vCPUs) and {3} GiB of memory', cores(m.used.cpu_reserve_milli), room.cpu, m.used.cpu, gib(m.used.memory_mib))
          : t('{0} CPUs and {1} GiB of memory', m.used.cpu, gib(m.used.memory_mib))],
        [t('VMs'), `${m.instances}${m.state.building ? ` (${t('and an image is being built')})` : ''}`],
        [t('Runs'), f.backends?.map(b => `${b.guests.map(g => `${g.os}/${g.arch}`).join(', ')} (${b.name})`).join('; ')],
        [t('Labels'), Object.entries(m.labels ?? {}).map(([k, v]) => `${k}=${v}`).join(', ')],
        [t('Agent'), f.agent_version],
      ])),
      panel(t('Images'), null, table([
        [t('Name'), i => i.name],
        [t('State'), i => imageState(i.phase)],
        [t('Details'), i => i.message && prose(i.message), 'wide'],
      ], m.state.images ?? [], t('None yet.'))),
      panel(t('Cache'), null, table([
        [t('Directory'), d => h('code', null, d.path), 'wide'],
        [t('Disk'), d => d.kind.toUpperCase()],
        [t('Used'), d => use(d.used, d.capacity, `${size(d.used)} / ${size(d.capacity)}`)],
        [t('Files'), d => String(d.blobs), 'number'],
      ], m.state.tiers ?? [], t('None yet.'))),
    ];
  },

  async images(_arg, signal) {
    const images = await get('images', { signal });
    const imageTarget = i => i.id ? `${i.name} (${i.id})` : i.name;
    const imageSummary = i => {
      const parts = [
        i.id && `${t('Build')}: ${i.id}`,
        i.manifest?.runner_version && `${t('Runner')}: ${i.manifest.runner_version}`,
        i.created_at && `${t('Made')}: ${clock(i.created_at)}`,
        i.built_on && `${t('Machine')}: ${i.built_on}`,
      ].filter(Boolean);
      const base = t('All new VMs boot from it. Only do this if you know who made it.');
      return parts.length ? `${base} [${parts.join(' · ')}]` : base;
    };
    return [title(t('Images')), panel(t('Images'), some(images.length, '{0} entry', '{0} entries'), table([
      [t('Image'), i => i.id ? h('span', null, i.name, h('div', { class: 'soft' }, h('code', null, i.id))) : i.name],
      [t('State'), i => i.active ? state('good', t('In use')) : state('', i.usable ? t('Can be used') : t('Not in use'))],
      [t('Made'), i => i.created_at ? since(i.created_at) : t('by each machine')],
      [t('Runner'), i => i.manifest?.runner_version],
      [t('Machines'), i => i.machines?.map(m => h('div', null, m.machine, ' ', imageState(m.phase), m.message && h('div', { class: 'soft' }, prose(m.message)))), 'wide'],
      ['', i => mayAll('admin') && (i.active
        ? action(t('Build'), t('Make a new build of {0}?', i.name), t('One machine makes it now instead of waiting for the weekly build.'), reason => api('POST', `images/${part(i.name)}/build`, withReason({}, reason)), 'build')
        : i.usable && action(t('Use'), t('Use this build of {0}?', imageTarget(i)), imageSummary(i), reason => api('POST', `images/${part(i.id)}/activate`, withReason({}, reason)), 'activate', { 'aria-label': t('Use {0}', imageTarget(i)) })), 'actions'],
    ], images, t('None yet.'), i => i.id ? `id:${i.id}` : `name:${i.name}`))];
  },

  async usage(_arg, signal) {
    const q = new URLSearchParams({ window: usageFilter.window, sort: usageFilter.sort, limit: '50' });
    const u = await get('usage?' + q, { signal });
    const priced = Boolean(u.pricing);
    syncUsageSortCost(priced);
    if (!priced && usageFilter.sort === 'cost') usageFilter.sort = 'execution';
    const hosts = new Set(u.repos.map(r => r.host || ''));
    const multiHost = hosts.size > 1;
    const repoLink = r => {
      // A legacy row with no known origin must not link to every host.
      if (!r.host) return t('{0} (unknown host)', r.repo);
      const label = multiHost ? `${r.repo} (${r.host})` : r.repo;
      return h('a', {
        href: '#/jobs',
        onclick(e) {
          e.preventDefault();
          filter.repo = r.repo;
          filter.host = r.host;
          filter.state = '';
          location.hash = '#/jobs';
        },
      }, label);
    };
    const repoRows = [
      ...u.repos.map(r => ({ ...r, other: false })),
      ...(u.other_repos ? [{
        other: true,
        repo: t('Other ({0})', some(u.other_repos.repos, '{0} repo', '{0} repos')),
        jobs: u.other_repos.jobs,
        vms: u.other_repos.vms,
        execution_seconds: u.other_repos.execution_seconds,
        vm_seconds: u.other_repos.vm_seconds,
        billed_seconds: u.other_repos.billed_seconds,
        cost: u.other_repos.cost,
        unpriced_jobs: u.other_repos.unpriced_jobs ?? 0,
        excluded_jobs: u.other_repos.excluded_jobs ?? 0,
        pricing_excluded: false,
      }] : []),
    ];
    const repoCols = [
      [t('Repository'), r => r.other ? r.repo : repoLink(r), 'wide'],
      [t('Jobs'), r => String(r.jobs), 'number'],
      [t('VMs'), r => String(r.vms), 'number'],
      [t('Execution time'), r => use(r.execution_seconds, u.total.execution_seconds, usageTime(r.execution_seconds))],
      [t('VM time'), r => usageTime(r.vm_seconds), 'number'],
      [t('Avg wait'), r => r.other ? '–' : usageTime(r.avg_wait_seconds), 'number'],
      ...(priced ? [
        [t('Billed time'), r => usageCost(r, u.pricing.currency).billed, 'number'],
        [t('Hosted equivalent'), r => usageCost(r, u.pricing.currency).cost, 'number'],
      ] : []),
    ];
    const sizeCols = [
      [t('Runs on'), s => h('code', null, s.size)],
      [t('Jobs'), s => String(s.jobs), 'number'],
      [t('VMs'), s => String(s.vms), 'number'],
      [t('Execution time'), s => usageTime(s.execution_seconds), 'number'],
      [t('VM time'), s => usageTime(s.vm_seconds), 'number'],
      ...(priced ? [
        [t('Rate'), s => s.priced ? t('{0} / min', s.rate) : t('No rate'), 'number'],
        [t('Billed time'), s => usageCost(s, u.pricing.currency, !s.priced).billed, 'number'],
        [t('Hosted equivalent'), s => usageCost(s, u.pricing.currency, !s.priced).cost, 'number'],
      ] : []),
    ];
    const notes = [];
    if (u.truncated) notes.push(t('Scan limit reached. Oldest covered time: {0}.', clock(u.covered_from)));
    if (priced) {
      notes.push(t('Reference cost multiplies completed GitHub job execution durations (rounded to {0}, minimum {1}) by server.yaml rates. It does not reflect free public repositories, included plan minutes, discounts, or host hardware and power costs.', usageTime(u.pricing.round_to_seconds), usageTime(u.pricing.min_duration_seconds)));
      if ((u.total.unpriced_jobs ?? 0) > 0 || (u.total.excluded_jobs ?? 0) > 0) {
        notes.push(t('{0} unpriced jobs and {1} excluded jobs are omitted from the hosted equivalent total.', u.total.unpriced_jobs ?? 0, u.total.excluded_jobs ?? 0));
      }
    }
    return [
      numbers([
        [t('Completed jobs'), u.total.jobs],
        [t('Execution time'), usageTime(u.total.execution_seconds)],
        [t('VM time'), usageTime(u.total.vm_seconds)],
        u.overhead && [t('Warm & idle VMs'), usageTime(u.overhead.warm_idle_seconds + u.overhead.unassigned_vm_seconds)],
        priced && [t('Billed time'), usageTime(u.total.billed_seconds ?? 0)],
        priced && [t('Hosted equivalent ({0})', u.pricing.currency), u.total.cost || '0'],
      ]),
      notes.length ? h('div', { class: 'panel usage-notes' }, notes.map(n => h('p', { class: 'soft' }, n))) : null,
      panel(t('Repositories'), some(u.total.repos, '{0} repo', '{0} repos'), table(repoCols, repoRows, t('No completed jobs in this period.'))),
      panel(t('Sizes'), null, table(sizeCols, u.sizes ?? [], t('No completed jobs in this period.'))),
      u.gitlab?.length ? panel(t('GitLab VMs'), t('VM time only; GitLab jobs are not reported'), table([
        [t('Group'), g => g.group, 'wide'],
        [t('Runs on'), g => h('code', null, g.size)],
        [t('VMs'), g => String(g.vms), 'number'],
        [t('VM time'), g => usageTime(g.vm_seconds), 'number'],
      ], u.gitlab, t('None yet.'))) : null,
    ];
  },

  async cache(_arg, signal) {
    const c = await get('cache', { signal });
    return [
      title(t('Cache')),
      numbers([
        [t('Size'), size(c.bytes)],
        [t('Entries'), c.entries],
        mayAll('viewer') && [t('Found'), c.hits],
        mayAll('viewer') && [t('Not found'), c.misses],
        mayAll('viewer') && [t('Cache hits'), rate(c)],
      ]),
      panel(t('Repositories'), null, table([
        [t('Repository'), r => h('a', { href: `#/cache/${part(r.repo)}` }, r.repo), 'wide'],
        [t('Size'), r => size(r.bytes), 'number'],
        [t('Entries'), r => String(r.entries), 'number'],
        [t('Last used'), r => since(r.used_at)],
        ['', r => may('operator') && action(t('Clear'), t('Clear the cache of {0}?', r.repo), t('Its next jobs start without a cache.'), reason => api('DELETE', `cache/entries?repo=${part(r.repo)}`, reason ? { reason } : undefined), 'clear'), 'actions'],
      ], c.repos ?? [], t('Nothing is cached yet.'), r => r.repo)),
    ];
  },

  async cacheRepo(repo, signal) {
    if (cacheFilter.repo !== repo) {
      cacheFilter.repo = repo;
      cacheFilter.prefix = '';
    }
    const q = new URLSearchParams({ repo, limit: '100' });
    const clearPrefix = cacheFilter.prefix;
    if (clearPrefix) q.set('prefix', clearPrefix);
    const entries = await get('cache/entries?' + q, { signal });
    const clearButton = may('operator') && (clearPrefix
      ? action(t('Clear matching'), t('Clear cache entries starting with {0} in {1}?', JSON.stringify(clearPrefix), repo), t('Its next jobs start without matching cached entries.'), reason => api('DELETE', `cache/entries?repo=${part(repo)}&prefix=${part(clearPrefix)}`, reason ? { reason } : undefined), 'clear-matching')
      : action(t('Clear'), t('Clear the cache of {0}?', repo), t('Its next jobs start without a cache.'), reason => api('DELETE', `cache/entries?repo=${part(repo)}`, reason ? { reason } : undefined), 'clear'));
    if (clearButton && clearPrefix !== cacheFilter.prefix) clearButton.disabled = true;
    return [
      panel(t('Cache entries'), entries.length === 100 ? t('The latest {0}', 100) : some(entries.length, '{0} entry', '{0} entries'), table([
        [t('Key'), e => h('code', null, e.key), 'wide'],
        [t('Kind'), e => e.kind],
        [t('Branch'), e => e.scope],
        [t('Size'), e => size(e.size), 'number'],
        [t('Saved'), e => since(e.created_at)],
        [t('Last used'), e => since(e.used_at)],
      ], entries, clearPrefix ? t('No cache entries match this prefix.') : t('Nothing is cached yet.'))),
      clearButton ? h('div', { class: 'panel-actions' }, clearButton) : null,
    ];
  },

  async audit(_arg, signal) {
    const events = await get('audit?limit=200', { signal });
    return [title(t('Audit log')), panel(t('What people did'), events.length === 200 ? t('The latest {0}', 200) : some(events.length, '{0} entry', '{0} entries'), table([
      [t('When'), e => h('time', { datetime: e.at }, clock(e.at))],
      [t('Who'), e => e.actor],
      [t('Action'), e => h('code', null, e.action)],
      [t('On'), e => e.object, 'wide'],
      [t('Details'), e => e.detail && Object.entries(e.detail).map(([k, v]) => `${k}: ${typeof v === 'object' ? JSON.stringify(v) : v}`).join(', '), 'wide'],
    ], events, t('Nothing yet.')))];
  },
};

// Each has the lines of its picture.
const nav = [
  [() => t('Operation')],
  ['', () => t('Overview'), () => true, 'M2.5 2.5h5.5v6.5H2.5zM11 2.5h4.5v3.5H11zM11 9h4.5v6.5H11zM2.5 12h5.5v3.5H2.5z'],
  ['jobs', () => t('Jobs'), () => true, 'M2.5 4h1M6.5 4h9M2.5 9h1M6.5 9h9M2.5 14h1M6.5 14h9'],
  ['usage', () => t('Usage'), () => true, 'M3 14.5V9.5M7 14.5V4.5M11 14.5V7.5M15 14.5V3.5'],
  ['machines', () => t('Machines'), () => mayAll('viewer'), 'M2.5 3h13v5h-13zM2.5 10h13v5h-13zM5 5.5h.01M5 12.5h.01M9 5.5h4M9 12.5h4'],
  [() => t('Administration')],
  ['images', () => t('Images'), () => mayAll('viewer'), 'M9 2.2 15.5 5.6 9 9 2.5 5.6zM2.5 9 9 12.4 15.5 9M2.5 12.4 9 15.8 15.5 12.4'],
  ['cache', () => t('Cache'), () => true, 'M3 4.5a6 2.2 0 1 0 12 0a6 2.2 0 1 0-12 0v9c0 1.2 2.7 2.2 6 2.2s6-1 6-2.2v-9M3 9c0 1.2 2.7 2.2 6 2.2s6-1 6-2.2'],
  ['audit', () => t('Audit log'), () => mayAll('admin'), 'M4 2.5h7l3 3v10H4zM11 2.5v3h3M6.5 9h5M6.5 12h5'],
];

function picture(lines) {
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg'), path = document.createElementNS(svg.namespaceURI, 'path');
  svg.setAttribute('viewBox', '0 0 18 18');
  svg.setAttribute('aria-hidden', 'true');
  path.setAttribute('d', lines);
  svg.append(path);
  return svg;
}

// ---- moving between pages and staying up to date

const filter = { state: '', repo: '', host: '' };
const usageFilter = { window: '7d', sort: 'execution' };
const cacheFilter = { repo: '', prefix: '' };
let usageHasPricing = false;
let shown = null, started = false, round = 0, boot = 0; // shown is the address of the page on the screen
let refreshTimer = null, startTimer = null, activeAbort = null, refreshing = false;

function stopTimers() {
  clearTimeout(refreshTimer);
  clearTimeout(startTimer);
  refreshTimer = null;
  startTimer = null;
  activeAbort?.abort();
  activeAbort = null;
  refreshing = false;
}

function scheduleRefresh() {
  clearTimeout(refreshTimer);
  refreshTimer = null;
  if (!started) return;
  refreshTimer = setTimeout(() => {
    refreshTimer = null;
    if (!document.hidden && started && !$('ask').open && !refreshing) refresh();
    else scheduleRefresh();
  }, 5000);
}

function markNav(name) {
  for (const a of $('nav').querySelectorAll('a')) a.toggleAttribute('aria-current', name !== null && a.hash === `#/${name}`);
}

function rowOf(el) {
  let cur = el;
  while (cur && cur.tagName?.toLowerCase() !== 'tr') cur = cur.parentNode;
  return cur;
}

function rowIdentity(tr) {
  const rowKey = tr.getAttribute?.('data-row-key');
  if (rowKey) return { rowKey };
  const first = tr.children[0];
  if (!first) return null;
  const href = first.querySelector?.('a')?.getAttribute('href') ?? '';
  const text = (first.textContent ?? '').trim();
  if (!href && !text) return null;
  return { href, text };
}

function isBusy(box) {
  if (!getSelection().isCollapsed || pressedInContent) return true;
  const active = document.activeElement;
  if (!active || active === document.body || !box.contains(active)) return false;
  const tag = active.tagName?.toLowerCase();
  if (tag === 'input' || tag === 'textarea' || tag === 'select' || active.isContentEditable) return true;
  return tag === 'button' && Boolean(active.disabled);
}

function captureFocus(box) {
  const active = document.activeElement;
  if (!active || active === document.body || !box.contains(active)) return null;
  const tag = active.tagName?.toLowerCase();
  if (tag === 'a') {
    const href = active.getAttribute('href');
    return href ? { tag: 'a', href } : null;
  }
  if (tag === 'button') {
    const tr = rowOf(active);
    if (tr) {
      const id = rowIdentity(tr);
      if (!id) return null;
      const actionKey = active.getAttribute?.('data-action');
      const index = [...tr.querySelectorAll('button')].indexOf(active);
      return { tag: 'button', ...id, actionKey: actionKey ?? null, label: active.textContent, index };
    }
    const buttons = [...box.querySelectorAll('button')].filter(b => !rowOf(b));
    return { tag: 'button', label: active.textContent, index: buttons.indexOf(active) };
  }
  return null;
}

function restoreFocus(box, saved) {
  if (!saved) return;
  let target = null;
  if (saved.tag === 'a') {
    target = [...box.querySelectorAll('a')].find(a => a.getAttribute('href') === saved.href) ?? null;
  } else if (saved.tag === 'button' && ('rowKey' in saved || 'href' in saved)) {
    const rows = [...box.querySelectorAll('tr')].filter(tr => {
      const id = rowIdentity(tr);
      if (!id) return false;
      if ('rowKey' in saved) return id.rowKey === saved.rowKey;
      return id.href === saved.href && id.text === saved.text;
    });
    for (const row of rows) {
      const candidate = saved.actionKey
        ? [...row.querySelectorAll('button')].find(b => b.getAttribute?.('data-action') === saved.actionKey)
        : row.querySelectorAll('button')[saved.index];
      if (candidate && candidate.textContent === saved.label) {
        target = candidate;
        break;
      }
    }
  } else if (saved.tag === 'button') {
    const candidate = [...box.querySelectorAll('button')].filter(b => !rowOf(b))[saved.index];
    if (candidate && candidate.textContent === saved.label) target = candidate;
  }
  if (target) target.focus({ preventScroll: true });
  else $('main').focus({ preventScroll: true });
}

function syncJobHostFilter() {
  const box = $('job-host-filter');
  if (!box || box.dataset.host === filter.host) return;
  box.dataset.host = filter.host;
  if (!filter.host) {
    box.hidden = true;
    box.replaceChildren();
    return;
  }
  box.hidden = false;
  box.replaceChildren(
    h('span', null, t('Host: {0}', filter.host)),
    h('button', {
      type: 'button',
      onclick() {
        filter.host = '';
        syncJobHostFilter();
        $('main').focus({ preventScroll: true });
        refresh();
      },
    }, t('Clear host')),
  );
}

function filters() {
  const options = [['', t('All')], ['queued', t('Waiting')], ['assigned', t('Starting')], ['running', t('Running')], ['completed', t('Finished')]];
  return [title(t('Jobs')), h('div', { class: 'panel filters' },
    h('label', null, t('State'), h('select', { onchange(e) { filter.state = e.target.value; refresh(); } },
      options.map(([v, text]) => h('option', { value: v, selected: v === filter.state }, text)))),
    h('label', null, t('Repository'), h('input', { type: 'search', placeholder: 'owner/name', value: filter.repo, onchange(e) { filter.repo = e.target.value.trim(); refresh(); } })),
    h('span', { id: 'job-host-filter', class: 'filter-host', hidden: !filter.host }))];
}

function syncUsageSortCost(priced) {
  usageHasPricing = priced;
  const sel = $('usage-sort');
  if (!sel) return;
  const existing = [...sel.children].find(o => o.value === 'cost');
  if (priced && !existing) {
    sel.append(h('option', { value: 'cost', selected: usageFilter.sort === 'cost' }, t('Hosted equivalent')));
  } else if (!priced && existing) {
    if (sel.value === 'cost') sel.value = 'execution';
    existing.remove();
  }
}

function usageFilters() {
  const windows = [['24h', t('Last 24 hours')], ['7d', t('Last 7 days')], ['30d', t('Last 30 days')]];
  const sorts = [['execution', t('Execution time')], ['vm', t('VM time')], ['jobs', t('Jobs')]];
  if (usageHasPricing) sorts.push(['cost', t('Hosted equivalent')]);
  return [title(t('Usage')), h('div', { class: 'panel filters' },
    h('label', null, t('Period'), h('select', { onchange(e) { usageFilter.window = e.target.value; refresh(); } },
      windows.map(([v, text]) => h('option', { value: v, selected: v === usageFilter.window }, text)))),
    h('label', null, t('Sort by'), h('select', { id: 'usage-sort', onchange(e) { usageFilter.sort = e.target.value; refresh(); } },
      sorts.map(([v, text]) => h('option', { value: v, selected: v === usageFilter.sort }, text)))))];
}

// A filter edit can blur as the operator presses Clear. Retire the old
// button immediately and let a successful refresh install the new one.
function updateCachePrefix(e) {
  cacheFilter.prefix = e.target.value;
  const clear = $('content')?.querySelector('button');
  if (clear) clear.disabled = true;
}

function cacheFilters(repo) {
  if (cacheFilter.repo !== repo) {
    cacheFilter.repo = repo;
    cacheFilter.prefix = '';
  }
  return [below(t('Cache'), 'cache', repo), h('div', { class: 'panel filters' },
    h('label', null, t('Key prefix'), h('input', {
      type: 'search',
      placeholder: 'Linux-node-',
      value: cacheFilter.prefix,
      oninput: updateCachePrefix,
      onchange(e) { updateCachePrefix(e); refresh(); },
    })))];
}

async function refresh() {
  activeAbort?.abort();
  clearTimeout(refreshTimer);
  refreshTimer = null;
  const controller = new AbortController();
  activeAbort = controller;
  refreshing = true;
  const mine = ++round;
  const here = location.hash;
  let name = null;
  try {
    let arg;
    try {
      [name = '', arg] = here.replace(/^#\/?/, '').split('/').map(decodeURIComponent);
    } catch {
      name = null;
      throw new Failure(404, t('Page not found.'));
    }
    const page = arg ? { jobs: 'job', machines: 'machine', cache: 'cacheRepo' }[name] : name || 'overview';
    const result = await (pages[page] ?? pages.overview)(arg, controller.signal);
    if (mine !== round || controller.signal.aborted) return; // somebody moved on meanwhile
    const content = Array.isArray(result) ? result : result.content;
    const overview = Array.isArray(result) ? null : result.overview;
    if (shown !== here || !$('content')) {
      if (shown !== null && shown !== here) clearError();
      const head = page === 'jobs' ? filters() : page === 'usage' ? usageFilters() : page === 'cacheRepo' ? cacheFilters(arg) : [];
      $('main').replaceChildren(...head, h('div', { id: 'content' }));
      markNav(name);
      if (shown !== null && shown !== here) $('main').focus();
      shown = here;
    }
    if (page === 'jobs') syncJobHostFilter();
    // Do not pull the page away from under a selection, an edited control, or a button being pressed.
    const box = $('content');
    const busy = isBusy(box);
    const next = h('div', null, content);
    if (!busy || box.childElementCount === 0) {
      const savedFocus = captureFocus(box);
      box.replaceChildren(...next.childNodes);
      restoreFocus(box, savedFocus);
      $('fresh').textContent = t('As of {0}', new Date().toLocaleTimeString(language));
    }
    if ($('notice').dataset.kind === 'offline') { say(); $('notice').dataset.kind = ''; }
    await banner(mine, controller.signal, overview);
  } catch (err) {
    if (mine !== round || controller.signal.aborted || err?.name === 'AbortError') return;
    if (err.status === 401) return signIn();
    if (err.status === 403 || err.status === 404) {
      if (shown !== null && shown !== here) clearError();
      $('main').replaceChildren(h('p', { class: 'empty' }, err.message));
      $('fresh').textContent = '';
      markNav(name);
      if ($('notice').dataset.kind === 'offline') { say(); $('notice').dataset.kind = ''; }
      if (shown !== null && shown !== here) $('main').focus();
      shown = here;
    } else {
      if (shown !== here) {
        if (shown !== null) clearError();
        $('main').replaceChildren();
        $('fresh').textContent = '';
        markNav(name);
        shown = null;
      }
      say(err.message);
      $('notice').dataset.kind = 'offline';
    }
  } finally {
    if (mine === round) {
      refreshing = false;
      activeAbort = null;
      scheduleRefresh();
    }
  }
}

/** banner says on every page that nothing starts at the moment. */
async function banner(mine, signal, overview) {
  if (overview) $('version').textContent = overview.version;
  if (me.targets?.length) return;
  const { paused, version } = overview ?? await get('overview', { signal });
  if (mine !== round || signal?.aborted) return;
  $('version').textContent = version;
  const notice = $('notice');
  if (paused) {
    const message = t('Paused by {0}. Nothing new starts.', paused.by) + (paused.reason ? ` ${t('Reason: {0}', paused.reason)}` : '');
    const canResume = mayAll('operator');
    // Polling must not detach the focused Resume button or interrupt a pending action.
    if (notice.dataset.kind === 'paused' && Boolean(notice.querySelector('button')) === canResume) {
      const label = notice.children[0];
      if (label.textContent !== message) label.textContent = message;
      return;
    }
    say(h('span', {}, message),
      canResume ? action(t('Resume'), t('Start jobs again?'), t('Everything that waits starts right away.'), reason => api('POST', 'resume', withReason({}, reason))) : '');
    notice.dataset.kind = 'paused';
  } else if (notice.dataset.kind === 'paused') {
    say();
    notice.dataset.kind = '';
  }
}

/** signIn leaves for the page of the server that signs people in. */
function signIn() {
  stopTimers();
  clearError();
  started = false;
  shown = null;
  location.replace('/auth/login');
}

async function start() {
  const myBoot = ++boot;
  document.documentElement.lang = language;
  $('alert-dismiss').textContent = t('Dismiss');
  try {
    me = await get('whoami');
    if (myBoot !== boot) return;
  } catch (err) {
    if (myBoot !== boot) return;
    if (err.status === 401) return signIn();
    say(err.message);
    clearTimeout(startTimer);
    startTimer = setTimeout(start, 3000);
    return;
  }
  started = true;
  say();
  $('nav').setAttribute('aria-label', t('Pages'));
  $('nav').replaceChildren(...nav.filter(([, , allowed]) => !allowed || allowed()).map(([to, text, , lines]) => text
    ? h('a', { href: `#/${to}` }, picture(lines), text()) : h('h2', null, to())));
  $('who').replaceChildren(
    h('select', { 'aria-label': 'Language / 言語', onchange(e) { speak(e.target.value); } },
      Object.entries(languages).map(([code, name]) => h('option', { value: code, lang: code, selected: code === language }, name))),
    h('span', null, `${me.name} (${{ viewer: t('viewer'), operator: t('operator'), admin: t('administrator') }[me.role] ?? me.role})`),
    h('form', { method: 'post', action: '/auth/logout' }, h('button', null, t('Sign out'))));
  await refresh();
}

$('ask-cancel').addEventListener('click', () => $('ask').close('cancel'));
$('alert-dismiss').addEventListener('click', clearError);
addEventListener('hashchange', refresh);
document.addEventListener('visibilitychange', () => {
  if (!document.hidden && started && !$('ask').open && !refreshing) refresh();
});
setInterval(() => document.querySelectorAll('time[data-form]').forEach(tick), 1000);
start();
