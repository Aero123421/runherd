// The web interface of Runherd. It shows what the admin API says and calls it for
// the few things one does by hand. Text from outside, such as names of jobs, only
// ever becomes text nodes.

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
    throw new Failure(0, 'The server does not answer.');
  }
  if (resp.status === 204) return null;
  const answer = await resp.json().catch(() => ({}));
  if (!resp.ok) throw new Failure(resp.status, answer.message ?? `The server answers ${resp.status}.`);
  return answer;
}

const get = path => api('GET', path);
const part = encodeURIComponent;

// ---- showing things

const units = [[86400 * 2, 86400, 'days'], [3600 * 1.5, 3600, 'h'], [90, 60, 'min'], [0, 1, 's']];

function span(seconds) {
  seconds = Math.max(0, seconds);
  const [, size, name] = units.find(([from]) => seconds >= from);
  return `${Math.floor(seconds / size)} ${name}`;
}

const secondsBetween = (a, b) => (new Date(b) - new Date(a)) / 1000;

/** since is a time that stays right while the page is open. */
function since(at, form = '{} ago') {
  if (!at) return '–';
  const t = h('time', { datetime: at, title: new Date(at).toLocaleString(), 'data-form': form });
  tick(t);
  return t;
}

function tick(t) {
  t.textContent = t.dataset.form.replace('{}', span(secondsBetween(t.dateTime, Date.now())));
}

function size(bytes) {
  let unit = 0;
  while (bytes >= 1024 && unit < 4) { bytes /= 1024; unit++; }
  return `${unit && bytes < 100 ? bytes.toFixed(1) : Math.round(bytes)} ${['B', 'KiB', 'MiB', 'GiB', 'TiB'][unit]}`;
}

/** prose shows `commands` in a text of the server as such. */
const prose = text => text.split('`').map((s, i) => i % 2 ? h('code', null, s) : s);

const count = (n, one, many = one + 's') => `${n} ${n === 1 ? one : many}`;

const state = (kind, ...text) => h('span', { class: `state ${kind}` }, ...text);

/** use is a number out of a total with a small bar. */
function use(used, total, text) {
  const bar = h('b');
  bar.style.width = `${total ? Math.min(100, used / total * 100) : 0}%`;
  return h('span', { class: 'use' }, text, h('i', { 'aria-hidden': true }, bar));
}

/** table takes columns of [title, content of a row, class]. */
function table(columns, rows, empty) {
  if (!rows.length) return h('p', { class: 'empty' }, empty);
  return h('div', { class: 'scroll' }, h('table', null,
    h('thead', null, h('tr', null, columns.map(([title]) => h('th', { scope: 'col' }, title)))),
    h('tbody', null, rows.map(row => h('tr', null, columns.map(([, cell, cls]) => h('td', { class: cls }, cell(row) ?? '–')))))));
}

const block = (title, ...content) => h('section', null, h('h2', null, title), ...content);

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

const jobStates = { queued: ['warn', 'waiting'], assigned: ['warn', 'starting'], running: ['busy', 'running'] };

function jobState(j) {
  if (j.state === 'completed') {
    const result = (j.result || 'finished').toLowerCase();
    return state({ succeeded: 'good', success: 'good', failed: 'bad', failure: 'bad' }[result] ?? '', result);
  }
  return state(...jobStates[j.state] ?? ['', j.state]);
}

function jobTime(j) {
  if (j.finished_at) return [j.started_at ? `took ${span(secondsBetween(j.started_at, j.finished_at))}, ` : '', since(j.finished_at)];
  return since(j.started_at ?? j.queued_at, 'for {}');
}

const jobTable = (jobs, empty) => table([
  ['State', jobState],
  ['Job', j => h('a', { href: `#/jobs/${part(j.id)}` }, j.name || j.id), 'wide'],
  ['Repository', j => j.repo, 'wide'],
  ['Runs on', j => h('code', null, j.label)],
  ['Machine', j => j.machine],
  ['Time', jobTime],
], jobs, empty);

function machineState(m) {
  if (!m.online) return state('bad', 'offline ', since(m.last_seen, 'for {}'));
  if (m.drained) return state('warn', 'drained');
  if (!m.state.accepting) return state('', m.state.reason || 'not now');
  if (m.resting_until && new Date(m.resting_until) > Date.now()) return state('warn', `resting: ${m.rest_reason}`);
  if (m.no_github_since) return state('bad', 'its VMs do not reach GitHub');
  return state('good', 'ready');
}

// Guests may share CPUs, so a machine can give more than it has.
const cpus = m => Math.floor(m.state.room.cpu * Math.max(m.state.cpu_ratio || 1, 1));

function machineTable(machines) {
  return table([
    ['Machine', m => h('a', { href: `#/machines/${part(m.name)}` }, m.name)],
    ['State', machineState, 'wide'],
    ['System', m => `${m.facts.platform.os}/${m.facts.platform.arch}`],
    ['VMs', m => String(m.instances)],
    ['CPUs', m => use(m.used.cpu, cpus(m), `${m.used.cpu} of ${cpus(m)}`)],
    ['Memory', m => use(m.used.memory_mib, m.state.room.memory_mib, `${Math.round(m.used.memory_mib / 1024)} of ${Math.round(m.state.room.memory_mib / 1024)} GiB`)],
  ], machines, 'No machine has joined yet. Run “runherd machine add” on the server.');
}

const pages = {
  async overview() {
    const [o, jobs] = await Promise.all([get('overview'), get('jobs?limit=15')]);
    const online = o.machines.filter(m => m.online).length;
    return [
      h('div', { class: 'title' },
        h('h1', null, `${online} of ${count(o.machines.length, 'machine')} online, ${count(o.running, 'job')} running, ${o.queued} waiting`),
        mayAll('operator') && !o.paused && action('Pause everything', 'Pause everything?', 'Running jobs go on, but nothing new starts until somebody resumes.', reason => api('POST', 'pause', { reason }))),
      o.problems?.length ? h('ul', { class: 'problems', 'aria-label': 'Problems' }, o.problems.map(p =>
        h('li', null, state('warn', h('strong', null, p.subject), ' ', prose(p.message)), p.fix && h('p', null, prose(p.fix))))) : null,
      block('Latest jobs', jobTable(jobs, 'No jobs yet.')),
      block('Machines', machineTable(o.machines)),
      block('Sources of jobs', table([
        ['Name', t => link(t.url, t.name), 'wide'],
        ['State', t => t.paused ? state('warn', 'paused') : t.error ? state('bad', t.error) : state('good', 'ready'), 'wide'],
        ['Running', t => String(t.running)],
        ['Waiting', t => String(t.queued)],
        ['Use it with', t => t.labels?.map(l => h('div', null, h('code', null, `runs-on: ${l}`)))],
        ['', t => may('operator') && (t.paused
          ? action('Resume', `Take jobs from ${t.name} again?`, 'Jobs that wait at GitHub start right away.', () => api('PATCH', `targets/${part(t.id)}`, { paused: false }))
          : action('Pause', `Pause ${t.name}?`, 'Running jobs go on, and the others wait at GitHub for up to a day.', () => api('PATCH', `targets/${part(t.id)}`, { paused: true }))), 'actions'],
      ], o.targets, 'GitHub is not connected yet. Run “runherd github connect”.')),
    ];
  },

  async jobs() {
    const q = new URLSearchParams({ limit: '100' });
    if (filter.state) q.set('state', filter.state);
    if (filter.repo) q.set('repo', filter.repo);
    return [jobTable(await get('jobs?' + q), 'No jobs match.')];
  },

  async job(id) {
    const j = await get(`jobs/${part(id)}`);
    const end = j.finished_at, start = j.started_at;
    return [
      h('div', { class: 'title' }, h('h1', null, j.name || j.id),
        may('operator') && j.state !== 'completed' && action('Stop job', `Stop ${j.name || j.id}?`, 'Its VM is turned off at once and the job fails.', reason => api('POST', `jobs/${part(j.id)}/stop`, { reason }))),
      facts([
        ['State', jobState(j)],
        ['Repository', j.repo],
        ['At GitHub', isWeb(j.url) && link(j.url, 'Open the job')],
        ['Workflow', j.workflow && `${j.workflow}, started by ${j.event}`],
        ['Runs on', j.label],
        ['Machine', j.machine && h('a', { href: `#/machines/${part(j.machine)}` }, j.machine)],
        ['Waited', span(secondsBetween(j.queued_at, start ?? end ?? Date.now()))],
        ['Ran', start && span(secondsBetween(start, end ?? Date.now()))],
        ['Memory', j.outcome?.peak_memory_mib && `up to ${size(j.outcome.peak_memory_mib * 1048576)}`],
        ['Cache', j.outcome && (j.outcome.cache_hits || j.outcome.cache_misses) ? `${count(j.outcome.cache_hits ?? 0, 'hit')}, ${count(j.outcome.cache_misses ?? 0, 'miss', 'misses')}` : null],
        ['VM', j.vm?.reason],
        ['Refused', j.report?.refused],
      ]),
      j.waiting?.length ? block('Why it waits', h('ul', null, j.waiting.map(w => h('li', null, prose(w))))) : null,
    ];
  },

  async machines() { return [h('h1', null, 'Machines'), machineTable(await get('machines'))]; },

  async machine(name) {
    const m = await get(`machines/${part(name)}`), f = m.facts, room = m.state.room, at = `machines/${part(m.id)}`;
    return [
      h('div', { class: 'title' }, h('h1', null, m.name), mayAll('operator') && h('div', { class: 'buttons' }, m.drained
        ? action('Resume', `Give ${m.name} jobs again?`, 'It takes new jobs right away.', () => api('PATCH', at, { drained: false }))
        : action('Drain', `Drain ${m.name}?`, 'Its jobs finish, but it gets no new ones. Do this before you work on the machine.', reason => api('PATCH', at, { drained: true, reason })))),
      facts([
        ['State', machineState(m)],
        ['Drained because', m.drained && m.drain_reason],
        ['System', `${f.os_version ?? f.platform.os}, ${f.cpus} CPUs, ${Math.round(f.memory_mib / 1024)} GiB of memory`],
        ['For jobs', `${room.cpu} CPUs, ${Math.round(room.memory_mib / 1024)} GiB of memory, ${room.disk_gib} GiB of disk`],
        ['In use', `${count(m.instances, 'VM')}${m.state.building ? ' and an image build' : ''} with ${m.used.cpu} CPUs and ${Math.round(m.used.memory_mib / 1024)} GiB`],
        ['Runs', f.backends?.map(b => `${b.guests.map(g => `${g.os}/${g.arch}`).join(' and ')} with ${b.name}`).join('; ')],
        ['Labels', Object.entries(m.labels ?? {}).map(([k, v]) => `${k}=${v}`).join(', ')],
        ['Agent', f.agent_version],
      ]),
      block('Images', table([
        ['Name', i => i.name],
        ['State', i => state({ ready: 'good', failed: 'bad', missing: 'warn' }[i.phase] ?? 'busy', i.phase)],
        ['Details', i => i.message, 'wide'],
      ], m.state.images ?? [], 'None yet.')),
      block('Cache', table([
        ['Directory', t => h('code', null, t.path), 'wide'],
        ['Disk', t => t.kind.toUpperCase()],
        ['Used', t => use(t.used, t.capacity, `${size(t.used)} of ${size(t.capacity)}`)],
        ['Files', t => String(t.blobs)],
      ], m.state.tiers ?? [], 'None yet.')),
    ];
  },

  async images() {
    return [h('h1', null, 'Images'), table([
      ['Image', i => i.name],
      ['State', i => i.active ? state('good', 'in use') : state('', i.usable ? 'can be used' : 'not in use')],
      ['Made', i => i.created_at ? since(i.created_at) : 'by each machine'],
      ['Runner', i => i.manifest?.runner_version],
      ['Machines', i => i.machines?.map(m => h('div', null, `${m.machine}: ${m.phase}`, m.message && h('span', { class: 'soft' }, ` – ${m.message}`))), 'wide'],
      ['', i => mayAll('admin') && (i.active
        ? action('Build', `Make a new build of ${i.name}?`, 'One machine makes it now instead of waiting for the weekly build.', () => api('POST', `images/${part(i.name)}/build`, {}))
        : i.usable && action('Use', `Use this build of ${i.name}?`, 'All new VMs boot from it. Only do this if you know who made it.', () => api('POST', `images/${part(i.id)}/activate`, {}))), 'actions'],
    ], await get('images'), 'None yet.')];
  },

  async cache() {
    const c = await get('cache'), all = c.hits + c.misses;
    return [
      h('h1', null, `${size(c.bytes)} in ${count(c.entries, 'entry', 'entries')}` + (all ? `, ${Math.round(c.hits / all * 100)} % of lookups were hits` : '')),
      table([
        ['Repository', r => r.repo, 'wide'],
        ['Size', r => size(r.bytes)],
        ['Entries', r => String(r.entries)],
        ['Used', r => since(r.used_at)],
        ['', r => may('operator') && action('Clear', `Clear the cache of ${r.repo}?`, 'Its next jobs start without a cache.', () => api('DELETE', `cache/entries?repo=${part(r.repo)}`)), 'actions'],
      ], c.repos ?? [], 'Nothing is cached yet.'),
    ];
  },

  async audit() {
    return [h('h1', null, 'What people did'), table([
      ['When', e => since(e.at)],
      ['Who', e => e.actor],
      ['What', e => e.action],
      ['To', e => e.object, 'wide'],
      ['Details', e => e.detail && Object.entries(e.detail).map(([k, v]) => `${k}: ${typeof v === 'object' ? JSON.stringify(v) : v}`).join(', '), 'wide'],
    ], await get('audit?limit=200'), 'Nothing yet.')];
  },
};

const facts = rows => h('dl', null, rows.filter(([, v]) => v).flatMap(([k, v]) => [h('dt', null, k), h('dd', null, v)]));

const nav = [
  ['', 'Overview', () => true], ['jobs', 'Jobs', () => true], ['machines', 'Machines', () => mayAll('viewer')],
  ['images', 'Images', () => mayAll('viewer')], ['cache', 'Cache', () => true], ['audit', 'Audit log', () => mayAll('admin')],
];

// ---- moving between pages and staying up to date

const filter = { state: '', repo: '' };
let shown = null, round = 0; // shown is the address of the page on the screen

function filters() {
  const options = [['', 'All states'], ['queued', 'Waiting'], ['assigned', 'Starting'], ['running', 'Running'], ['completed', 'Finished']];
  return [h('h1', null, 'Jobs'), h('div', { class: 'filters' },
    h('select', { 'aria-label': 'State', onchange(e) { filter.state = e.target.value; refresh(); } },
      options.map(([v, t]) => h('option', { value: v, selected: v === filter.state }, t))),
    h('input', { type: 'search', placeholder: 'owner/repository', 'aria-label': 'Repository', value: filter.repo, onchange(e) { filter.repo = e.target.value.trim(); refresh(); } }))];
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
      for (const a of $('nav').children) a.toggleAttribute('aria-current', a.hash === `#/${name}`);
      if (shown !== null) $('main').focus();
      shown = here;
    }
    // Do not pull the page away from under a selection or a button in use.
    const box = $('content'), busy = !getSelection().isCollapsed || box.contains(document.activeElement) && document.activeElement !== document.body;
    const next = h('div', null, content);
    if (!busy || box.childElementCount === 0) box.replaceChildren(...next.childNodes);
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
  const { paused } = await get('overview');
  if (paused) {
    say(`Paused by ${paused.by}${paused.reason ? `: ${paused.reason}` : ''}. Nothing new starts.`,
      may('operator') ? action('Resume', 'Start jobs again?', 'Everything that waits starts right away.', () => api('POST', 'resume', {})) : '');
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
  try {
    me = await get('whoami');
  } catch (err) {
    if (err.status === 401) return signIn();
    say(err.message);
    return setTimeout(start, 3000);
  }
  say();
  $('nav').replaceChildren(...nav.filter(([, , allowed]) => allowed()).map(([to, text]) => h('a', { href: `#/${to}` }, text)));
  $('who').replaceChildren(`${me.name} (${me.role})`,
    h('form', { method: 'post', action: '/auth/logout' }, h('button', null, 'Sign out')));
  await refresh();
}

$('ask-cancel').addEventListener('click', () => $('ask').close('cancel'));
addEventListener('hashchange', refresh);
setInterval(() => { if (!document.hidden && shown !== null && !$('ask').open) refresh(); }, 5000);
setInterval(() => document.querySelectorAll('time').forEach(tick), 1000);
start();
