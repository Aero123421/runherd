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

const escape = text => text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
// The server joins reasons with “; ”, so only what follows a colon may have more than one.
const known = answers.map(([text, ja]) => [new RegExp(`^${text.split(/(\{\d\})/).map((s, i, all) =>
  i % 2 ? all[i - 1].endsWith(': ') ? '(.+?)' : '([^;]+?)' : escape(s)).join('')}$`, 's'), ja]);

/**
 * said translates what the server says, with its names and numbers. What it says
 * can have parts that are texts of their own. Unknown ones stay as they are.
 */
function said(text) {
  if (!text) return text;
  text = text.replace(/\b(\d+h)0m0s\b|\b(\d+m)0s\b/g, '$1$2'); // as Go writes a duration
  if (language !== 'ja') return text;
  const time = text.match(/^(\d+)([hms])$/);
  if (time) return t({ h: '{0} h', m: '{0} min', s: '{0} s' }[time[2]], time[1]);
  for (const [pattern, ja] of known) {
    const m = text.match(pattern);
    if (m) return fill(ja, m.slice(1).map(said));
  }
  const parts = text.split('; ');
  const spoken = parts.length > 1 ? parts.map(said) : parts;
  return spoken.some((part, i) => part !== parts[i]) ? spoken.join('、') : text;
}

function speak(to) {
  language = to;
  document.cookie = `runherd-lang=${to}; path=/; max-age=31536000; samesite=lax${location.protocol === 'https:' ? '; secure' : ''}`;
  shown = null;
  start();
}

// ---- talking to the server

class Failure extends Error {
  constructor(status, message) { super(message); this.status = status; }
}

// What the page asks for by itself does not keep a session alive, so an open page
// that nobody uses ends up signed out.
let used = Date.now();
for (const kind of ['pointerdown', 'keydown']) addEventListener(kind, () => { used = Date.now(); }, true);

async function api(method, path, body) {
  const headers = {};
  if (body !== undefined) headers['Content-Type'] = 'application/json';
  if (Date.now() - used > 60_000) headers['X-Runherd-Background'] = '1';
  let resp;
  try {
    resp = await fetch('/api/v1/' + path, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) });
  } catch {
    throw new Failure(0, t('The server does not answer.'));
  }
  if (resp.status === 204) return null;
  const answer = await resp.json().catch(() => ({}));
  if (!resp.ok) throw new Failure(resp.status, answer.message ? said(answer.message) : t('The server answers {0}.', resp.status));
  return answer;
}

const get = path => api('GET', path);
const part = encodeURIComponent;

// ---- showing things

const units = [[86400 * 2, 86400, '{0} days'], [3600 * 1.5, 3600, '{0} h'], [90, 60, '{0} min'], [0, 1, '{0} s']];

function span(seconds) {
  seconds = Math.max(0, seconds);
  const [, size, name] = units.find(([from]) => seconds >= from);
  return t(name, Math.floor(seconds / size));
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

const gib = mib => Math.round(mib / 1024);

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
function table(columns, rows, empty) {
  if (!rows.length) return h('p', { class: 'empty' }, empty);
  return h('div', { class: 'scroll' }, h('table', null,
    h('thead', null, h('tr', null, columns.map(([title, , cls]) => h('th', { scope: 'col', class: cls === 'number' && cls }, title)))),
    h('tbody', null, rows.map(row => h('tr', null, columns.map(([, cell, cls]) => h('td', { class: cls }, cell(row) || '–')))))));
}

/** panel is a box with a title, which may have a note at its right end. */
const panel = (title, note, ...content) => h('section', { class: 'panel' }, title && h('h2', null, title, note && h('span', null, note)), ...content);

const title = (text, ...buttons) => h('div', { class: 'title' }, h('h1', null, text), ...buttons);

/** below is the title of a page about one thing out of a list. */
const below = (list, to, text, ...buttons) => h('div', { class: 'title' },
  h('div', null, h('p', { class: 'path' }, h('a', { href: `#/${to}` }, list)), h('h1', null, text)), ...buttons);

const facts = rows => h('dl', { class: 'facts' }, rows.filter(([, v]) => v).flatMap(([k, v]) => [h('dt', null, k), h('dd', null, v)]));

// Only addresses of web pages become links, whatever the API says.
const isWeb = url => /^https?:\/\//.test(url ?? '');
const link = (url, text) => isWeb(url) ? h('a', { href: url, rel: 'noreferrer', target: '_blank' }, text) : text;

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
function action(label, title, text, call) {
  return h('button', {
    async onclick(e) {
      const button = e.currentTarget;
      const reason = await ask(title, text, label);
      if (reason === null) return;
      button.disabled = true;
      try { await call(reason); } catch (err) { say(err.message); }
      button.disabled = false;
      refresh();
    },
  }, label);
}

function say(text, ...more) {
  $('notice').hidden = !text;
  $('notice').replaceChildren(text ?? '', ...more);
}

// ---- pages

const jobStates = { queued: ['warn', () => t('Waiting')], assigned: ['warn', () => t('Starting')], running: ['busy', () => t('Running')] };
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

const jobTable = (jobs, empty) => table([
  [t('State'), jobState],
  [t('Job'), j => h('a', { href: `#/jobs/${part(j.id)}` }, j.name || j.id), 'wide'],
  [t('Repository'), j => j.repo, 'wide'],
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

const machineTable = machines => table([
  [t('Machine'), m => h('a', { href: `#/machines/${part(m.name)}` }, m.name)],
  [t('State'), machineState, 'wide'],
  [t('System'), m => `${m.facts.platform.os}/${m.facts.platform.arch}`],
  [t('VMs'), m => String(m.instances), 'number'],
  [t('CPUs'), m => use(m.used.cpu, cpus(m), `${m.used.cpu} / ${cpus(m)}`)],
  [t('Memory'), m => use(m.used.memory_mib, m.state.room.memory_mib, `${gib(m.used.memory_mib)} / ${gib(m.state.room.memory_mib)} GiB`)],
], machines, t('No machine has joined yet. Run “runherd machine add” on the server.'));

const kinds = { ready: ['good', () => t('Ready')], failed: ['bad', () => t('Failed')], missing: ['warn', () => t('Missing')], building: ['busy', () => t('Being built')], fetching: ['busy', () => t('Being copied')] };

function imageState(phase) {
  const [kind, text] = kinds[phase] ?? ['busy', () => phase];
  return state(kind, text());
}

const rate = c => c.hits + c.misses ? `${Math.round(c.hits / (c.hits + c.misses) * 100)} %` : '–';

/** numbers takes rows of [title, number, what follows it]. */
const numbers = rows => h('dl', { class: 'panel numbers' }, rows.filter(Boolean).map(([k, v, more]) => h('div', null, h('dt', null, k), h('dd', null, String(v), more && h('small', null, more)))));

const pages = {
  async overview() {
    const [o, jobs] = await Promise.all([get('overview'), get('jobs?limit=15')]);
    const on = o.machines.filter(m => m.online), sum = of => on.reduce((n, m) => n + of(m), 0);
    return [
      title(t('Overview'),
        mayAll('operator') && !o.paused && action(t('Pause everything'), t('Pause everything?'), t('Running jobs go on, but nothing new starts until somebody resumes.'), reason => api('POST', 'pause', { reason }))),
      numbers([
        [t('Running jobs'), o.running],
        [t('Waiting jobs'), o.queued],
        mayAll('viewer') && [t('Machines online'), on.length, `/ ${o.machines.length}`],
        mayAll('viewer') && [t('CPUs in use'), sum(m => m.used.cpu), `/ ${sum(cpus)}`],
        [t('Cache'), size(o.cache.bytes)],
        [t('Cache hits'), rate(o.cache)],
      ]),
      o.problems?.length ? panel(t('Needs attention'), some(o.problems.length, '{0} entry', '{0} entries'), h('ul', { class: 'problems' }, o.problems.map(p =>
        h('li', null, h('strong', null, said(p.subject)), h('p', null, prose(p.message)), p.fix && h('p', { class: 'soft' }, prose(p.fix)))))) : null,
      panel(t('Latest jobs'), h('a', { href: '#/jobs' }, t('Show all')), jobTable(jobs, t('No jobs yet.'))),
      mayAll('viewer') && panel(t('Machines'), null, machineTable(o.machines)),
      panel(t('Sources of jobs'), null, table([
        [t('Name'), s => link(s.url, s.name), 'wide'],
        [t('State'), s => s.paused ? state('warn', t('Paused')) : s.error ? state('bad', prose(s.error)) : state('good', t('Ready')), 'wide'],
        [t('Running'), s => String(s.running), 'number'],
        [t('Waiting'), s => String(s.queued), 'number'],
        [t('Use it with'), s => s.labels?.map(l => h('div', null, h('code', null, `runs-on: ${l}`)))],
        ['', s => may('operator') && (s.paused
          ? action(t('Resume'), t('Take jobs from {0} again?', s.name), t('Jobs that wait at GitHub start right away.'), () => api('PATCH', `targets/${part(s.id)}`, { paused: false }))
          : action(t('Pause'), t('Pause {0}?', s.name), t('Running jobs go on, and the others wait at GitHub for up to a day.'), () => api('PATCH', `targets/${part(s.id)}`, { paused: true }))), 'actions'],
      ], o.targets, t('GitHub is not connected yet. Run “runherd github connect”.'))),
    ];
  },

  async jobs() {
    const q = new URLSearchParams({ limit: '100' });
    if (filter.state) q.set('state', filter.state);
    if (filter.repo) q.set('repo', filter.repo);
    const jobs = await get('jobs?' + q);
    return [panel(t('Jobs'), jobs.length === 100 ? t('The latest {0}', 100) : some(jobs.length, '{0} entry', '{0} entries'), jobTable(jobs, t('No jobs match.')))];
  },

  async job(id) {
    const j = await get(`jobs/${part(id)}`), o = j.outcome;
    const end = j.finished_at, start = j.started_at, name = j.name || j.id;
    return [
      below(t('Jobs'), 'jobs', name,
        may('operator') && j.state !== 'completed' && action(t('Stop job'), t('Stop {0}?', name), t('Its VM is turned off at once and the job fails.'), reason => api('POST', `jobs/${part(j.id)}/stop`, { reason }))),
      j.waiting?.length ? panel(t('Why it waits'), null, h('ul', { class: 'plain' }, j.waiting.map(w => h('li', null, prose(w))))) : null,
      panel(t('Details'), null, facts([
        [t('State'), jobState(j)],
        [t('Repository'), j.repo],
        [t('At GitHub'), isWeb(j.url) && link(j.url, t('Open the job'))],
        [t('Workflow'), j.workflow && t('{0}, started by {1}', j.workflow, j.event)],
        [t('Runs on'), h('code', null, j.label)],
        [t('Machine'), j.machine && h('a', { href: `#/machines/${part(j.machine)}` }, j.machine)],
        [t('Queued'), clock(j.queued_at)],
        [t('Waited'), span(secondsBetween(j.queued_at, start ?? end ?? Date.now()))],
        [t('Duration'), jobTook(j)],
        [t('Memory'), o?.peak_memory_mib && t('up to {0}', size(o.peak_memory_mib * 1048576))],
        [t('Cache'), o && (o.cache_hits || o.cache_misses) ? t('{0} found, {1} not found', o.cache_hits ?? 0, o.cache_misses ?? 0) : null],
        [t('VM'), j.vm?.reason && prose(j.vm.reason)],
        [t('Refused'), j.report?.refused && prose(j.report.refused)],
      ])),
    ];
  },

  async machines() {
    const machines = await get('machines');
    return [title(t('Machines')), panel(t('Machines'), some(machines.length, '{0} machine', '{0} machines'), machineTable(machines))];
  },

  async machine(name) {
    const m = await get(`machines/${part(name)}`), f = m.facts, room = m.state.room, at = `machines/${part(m.id)}`;
    return [
      below(t('Machines'), 'machines', m.name, mayAll('operator') && (m.drained
        ? action(t('Resume'), t('Give {0} jobs again?', m.name), t('It takes new jobs right away.'), () => api('PATCH', at, { drained: false }))
        : action(t('Drain'), t('Drain {0}?', m.name), t('Its jobs finish, but it gets no new ones. Do this before you work on the machine.'), reason => api('PATCH', at, { drained: true, reason })))),
      panel(t('Details'), null, facts([
        [t('State'), machineState(m)],
        [t('Drained because'), m.drained && m.drain_reason],
        [t('System'), t('{0}, {1} CPUs, {2} GiB of memory', f.os_version ?? f.platform.os, f.cpus, gib(f.memory_mib))],
        [t('For jobs'), t('{0} CPUs, {1} GiB of memory, {2} GiB of disk', room.cpu, gib(room.memory_mib), room.disk_gib)],
        [t('In use'), t('{0} CPUs and {1} GiB of memory', m.used.cpu, gib(m.used.memory_mib))],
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

  async images() {
    const images = await get('images');
    return [title(t('Images')), panel(t('Images'), some(images.length, '{0} entry', '{0} entries'), table([
      [t('Image'), i => i.name],
      [t('State'), i => i.active ? state('good', t('In use')) : state('', i.usable ? t('Can be used') : t('Not in use'))],
      [t('Made'), i => i.created_at ? since(i.created_at) : t('by each machine')],
      [t('Runner'), i => i.manifest?.runner_version],
      [t('Machines'), i => i.machines?.map(m => h('div', null, m.machine, ' ', imageState(m.phase), m.message && h('div', { class: 'soft' }, prose(m.message)))), 'wide'],
      ['', i => mayAll('admin') && (i.active
        ? action(t('Build'), t('Make a new build of {0}?', i.name), t('One machine makes it now instead of waiting for the weekly build.'), () => api('POST', `images/${part(i.name)}/build`, {}))
        : i.usable && action(t('Use'), t('Use this build of {0}?', i.name), t('All new VMs boot from it. Only do this if you know who made it.'), () => api('POST', `images/${part(i.id)}/activate`, {}))), 'actions'],
    ], images, t('None yet.')))];
  },

  async cache() {
    const c = await get('cache');
    return [
      title(t('Cache')),
      numbers([[t('Size'), size(c.bytes)], [t('Entries'), c.entries], [t('Found'), c.hits], [t('Not found'), c.misses], [t('Cache hits'), rate(c)]]),
      panel(t('Repositories'), null, table([
        [t('Repository'), r => r.repo, 'wide'],
        [t('Size'), r => size(r.bytes), 'number'],
        [t('Entries'), r => String(r.entries), 'number'],
        [t('Last used'), r => since(r.used_at)],
        ['', r => may('operator') && action(t('Clear'), t('Clear the cache of {0}?', r.repo), t('Its next jobs start without a cache.'), () => api('DELETE', `cache/entries?repo=${part(r.repo)}`)), 'actions'],
      ], c.repos ?? [], t('Nothing is cached yet.'))),
    ];
  },

  async audit() {
    const events = await get('audit?limit=200');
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

const filter = { state: '', repo: '' };
let shown = null, round = 0; // shown is the address of the page on the screen

function filters() {
  const options = [['', t('All')], ['queued', t('Waiting')], ['assigned', t('Starting')], ['running', t('Running')], ['completed', t('Finished')]];
  return [title(t('Jobs')), h('div', { class: 'panel filters' },
    h('label', null, t('State'), h('select', { onchange(e) { filter.state = e.target.value; refresh(); } },
      options.map(([v, text]) => h('option', { value: v, selected: v === filter.state }, text)))),
    h('label', null, t('Repository'), h('input', { type: 'search', placeholder: 'owner/name', value: filter.repo, onchange(e) { filter.repo = e.target.value.trim(); refresh(); } })))];
}

async function refresh() {
  const mine = ++round;
  const [name = '', arg] = location.hash.replace(/^#\/?/, '').split('/').map(decodeURIComponent);
  const page = arg ? { jobs: 'job', machines: 'machine' }[name] : name || 'overview';
  const here = location.hash;
  try {
    const content = await (pages[page] ?? pages.overview)(arg);
    if (mine !== round) return; // somebody moved on meanwhile
    if (shown !== here) {
      $('main').replaceChildren(...page === 'jobs' ? filters() : [], h('div', { id: 'content' }));
      for (const a of $('nav').querySelectorAll('a')) a.toggleAttribute('aria-current', a.hash === `#/${name}`);
      if (shown !== null) $('main').focus();
      shown = here;
    }
    // Do not pull the page away from under a selection or a button in use.
    const box = $('content'), busy = !getSelection().isCollapsed || box.contains(document.activeElement) && document.activeElement !== document.body;
    const next = h('div', null, content);
    if (!busy || box.childElementCount === 0) {
      box.replaceChildren(...next.childNodes);
      $('fresh').textContent = t('As of {0}', new Date().toLocaleTimeString(language));
    }
    if ($('notice').dataset.kind === 'offline') { say(); $('notice').dataset.kind = ''; }
    await banner();
  } catch (err) {
    if (mine !== round) return;
    if (err.status === 401) return signIn();
    say(err.message);
    $('notice').dataset.kind = 'offline';
  }
}

/** banner says on every page that nothing starts at the moment. */
async function banner() {
  if (me.targets?.length) return;
  const { paused, version } = await get('overview');
  $('version').textContent = version;
  if (paused) {
    say(t('Paused by {0}. Nothing new starts.', paused.by) + (paused.reason ? ` ${t('Reason: {0}', paused.reason)}` : ''),
      may('operator') ? action(t('Resume'), t('Start jobs again?'), t('Everything that waits starts right away.'), () => api('POST', 'resume', {})) : '');
    $('notice').dataset.kind = 'paused';
  } else if ($('notice').dataset.kind === 'paused') {
    say();
    $('notice').dataset.kind = '';
  }
}

/** signIn leaves for the page of the server that signs people in. */
function signIn() {
  shown = null;
  location.replace('/auth/login');
}

async function start() {
  document.documentElement.lang = language;
  try {
    me = await get('whoami');
  } catch (err) {
    if (err.status === 401) return signIn();
    say(err.message);
    return setTimeout(start, 3000);
  }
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
addEventListener('hashchange', refresh);
setInterval(() => { if (!document.hidden && shown !== null && !$('ask').open) refresh(); }, 5000);
setInterval(() => document.querySelectorAll('time[data-form]').forEach(tick), 1000);
start();
