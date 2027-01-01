import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { answers, texts } from './static/ja.js';

const here = path.dirname(fileURLToPath(import.meta.url));
const appSource = fs.readFileSync(path.join(here, 'static', 'app.js'), 'utf8')
  .replace(/^import\s+\{[^}]+\}\s+from\s+'\.\/ja\.js';\s*$/m, '');

class FakeNode {
  constructor(tag, text = '') {
    this.tagName = tag;
    this.nodeType = tag === '#text' ? 3 : 1;
    this._text = text;
    this.attrs = new Map();
    this.dataset = {};
    this.style = {};
    this.children = [];
    this.parentNode = null;
    this.listeners = new Map();
    this.hidden = false;
    this.disabled = false;
    this.open = false;
    this.value = '';
    this.returnValue = 'cancel';
    this.focused = false;
    this.onfocus = null;
    this.onblur = null;
  }
  get textContent() {
    if (this.nodeType === 3 || this.children.length === 0) return this._text;
    return this.children.map(c => c.textContent).join('');
  }
  set textContent(value) {
    for (const c of this.children) c.parentNode = null;
    this.children = [];
    this._text = String(value ?? '');
  }
  get childNodes() { return this.children; }
  get childElementCount() { return this.children.filter(c => c.nodeType === 1).length; }
  get dateTime() { return this.attrs.get('datetime') ?? ''; }
  get hash() { return this.attrs.get('href') ?? ''; }
  setAttribute(k, v) {
    this.attrs.set(k, String(v));
    if (k === 'id') this.id = String(v);
    if (k === 'value') this.value = String(v);
    if (k === 'href') this.href = String(v);
    if (k.startsWith('data-')) {
      const prop = k.slice(5).replace(/-([a-z])/g, (_, c) => c.toUpperCase());
      this.dataset[prop] = String(v);
    }
  }
  getAttribute(k) { return this.attrs.get(k) ?? null; }
  toggleAttribute(k, force) {
    const on = force === undefined ? !this.attrs.has(k) : Boolean(force);
    if (on) this.attrs.set(k, '');
    else this.attrs.delete(k);
    return on;
  }
  hasAttribute(k) { return this.attrs.has(k); }
  addEventListener(type, fn, opts) {
    const list = this.listeners.get(type) ?? [];
    list.push({ fn, once: Boolean(opts?.once) });
    this.listeners.set(type, list);
  }
  dispatch(type, event = {}) {
    const list = this.listeners.get(type) ?? [];
    const remaining = [];
    for (const entry of list) {
      if (!entry.once) remaining.push(entry);
      entry.fn({ currentTarget: this, target: this, ...event });
    }
    this.listeners.set(type, remaining);
  }
  click() { return this.dispatch('click'); }
  focus() {
    this.focused = true;
    this.onfocus?.(this);
  }
  blur() {
    this.focused = false;
    this.onblur?.(this);
  }
  showModal() { this.open = true; }
  close(value) {
    this.returnValue = value;
    this.open = false;
    this.dispatch('close');
  }
  _normalize(nodes) {
    const out = [];
    for (const n of nodes) {
      if (n instanceof FakeNode) {
        if (n.parentNode) {
          const i = n.parentNode.children.indexOf(n);
          if (i >= 0) n.parentNode.children.splice(i, 1);
        }
        n.parentNode = this;
        out.push(n);
      } else {
        const t = new FakeNode('#text', String(n));
        t.parentNode = this;
        out.push(t);
      }
    }
    return out;
  }
  append(...nodes) { this.children.push(...this._normalize(nodes)); }
  replaceChildren(...nodes) {
    for (const c of this.children) c.parentNode = null;
    this.children = this._normalize(nodes);
  }
  contains(node) {
    if (node === this) return true;
    return this.children.some(c => c.contains?.(node));
  }
  remove() {
    if (!this.parentNode) return;
    const i = this.parentNode.children.indexOf(this);
    if (i >= 0) this.parentNode.children.splice(i, 1);
    this.parentNode = null;
  }
  querySelector(sel) {
    return this.querySelectorAll(sel)[0] ?? null;
  }
  querySelectorAll(sel) {
    const out = [];
    const match = node => {
      if (node.nodeType !== 1) return false;
      if (sel === 'time[data-form]') return node.tagName === 'time' && node.attrs.has('data-form');
      return node.tagName === sel.toLowerCase();
    };
    const walk = node => {
      for (const c of node.children) {
        if (match(c)) out.push(c);
        walk(c);
      }
    };
    walk(this);
    return out;
  }
  get text() {
    if (this.nodeType === 3) return this.textContent;
    if (this.children.length === 0) return this.textContent;
    return this.children.map(c => c.text).join('');
  }
}

function createHarness({ lang = 'en', hash = '#/', fetcher }) {
  const byId = new Map();
  const wire = el => {
    el.onfocus = node => { document.activeElement = node; };
    el.onblur = node => { if (document.activeElement === node) document.activeElement = document.body; };
    return el;
  };

  const make = (id, tag = 'div') => {
    const el = wire(new FakeNode(tag));
    el.id = id;
    byId.set(id, el);
    return el;
  };
  make('nav', 'nav');
  make('version', 'p');
  make('fresh', 'span');
  make('who', 'span');
  make('notice', 'p').hidden = true;
  const alertBox = make('alert', 'div');
  alertBox.setAttribute('role', 'alert');
  alertBox.hidden = true;
  alertBox.append(make('alert-text', 'span'), make('alert-dismiss', 'button'));
  make('main', 'main');
  const ask = make('ask', 'dialog');
  make('ask-title', 'h2');
  make('ask-text', 'p');
  make('ask-reason', 'span');
  make('ask-cancel', 'button');
  make('ask-ok', 'button');
  const reasonInput = new FakeNode('input');
  reasonInput.setAttribute('name', 'reason');
  ask.append(reasonInput);

  const windowListeners = new Map();
  const docListeners = new Map();
  let nextTimerId = 1;
  const timers = new Map();
  const intervals = [];
  let now = 1_700_000_000_000;
  let replacedLocation = null;

  const document = {
    hidden: false,
    activeElement: null,
    cookie: `runherd-lang=${lang}`,
    documentElement: { lang },
    body: new FakeNode('body'),
    getElementById(id) {
      if (byId.has(id)) return byId.get(id);
      const find = node => {
        if (node.id === id) return node;
        for (const c of node.children) {
          const hit = find(c);
          if (hit) return hit;
        }
        return null;
      };
      return find(byId.get('main'));
    },
    createElement: tag => wire(new FakeNode(tag.toLowerCase())),
    createElementNS: (_ns, tag) => wire(new FakeNode(tag.toLowerCase())),
    querySelectorAll: sel => byId.get('main').querySelectorAll(sel),
    addEventListener(type, fn) {
      const list = docListeners.get(type) ?? [];
      list.push(fn);
      docListeners.set(type, list);
    },
  };
  document.activeElement = document.body;

  const location = { hash, protocol: 'https:', replace(url) { replacedLocation = url; } };

  const fakeDate = class extends Date {
    constructor(...args) { super(...(args.length ? args : [now])); }
    static now() { return now; }
  };

  const selection = { isCollapsed: true };
  const sandbox = {
    answers,
    texts,
    document,
    location,
    navigator: { language: lang },
    Date: fakeDate,
    URL,
    URLSearchParams,
    AbortController,
    encodeURIComponent,
    decodeURIComponent,
    console,
    fetch: (url, init) => fetcher(url, init),
    getSelection: () => selection,
    addEventListener(type, fn) {
      const list = windowListeners.get(type) ?? [];
      list.push(fn);
      windowListeners.set(type, list);
    },
    setTimeout(fn, ms) {
      const id = nextTimerId++;
      timers.set(id, { fn, at: now + ms, ms });
      return id;
    },
    clearTimeout(id) { timers.delete(id); },
    setInterval(fn, ms) { intervals.push({ fn, ms }); return intervals.length; },
    clearInterval() {},
  };

  vm.createContext(sandbox);
  const exports = vm.runInContext(
    `${appSource}\n;({ said, subjectText, gib, isWeb, link, refresh, api, get });`,
    sandbox,
  );

  const flush = async (turns = 6) => {
    for (let i = 0; i < turns; i++) await new Promise(r => setImmediate(r));
  };

  const advance = async ms => {
    now += ms;
    const due = [...timers.entries()].filter(([, t]) => t.at <= now).sort((a, b) => a[1].at - b[1].at);
    for (const [id, t] of due) {
      if (!timers.has(id)) continue;
      timers.delete(id);
      t.fn();
    }
    await flush();
  };

  const navigate = async newHash => {
    location.hash = newHash;
    for (const fn of windowListeners.get('hashchange') ?? []) fn();
    await flush();
  };

  const pendingTimers = () => [...timers.values()].map(t => t.ms);
  const buttonNamed = label => byId.get('main').querySelectorAll('button').find(b => b.text === label)
    ?? byId.get('notice').querySelectorAll('button').find(b => b.text === label);

  const confirm = async (label, reason = '', { restoreFocus = false } = {}) => {
    const btn = buttonNamed(label);
    assert.ok(btn, `button ${label} not found`);
    if (restoreFocus) btn.focus();
    const click = btn.dispatch('click');
    await flush(2);
    assert.equal(ask.open, true);
    reasonInput.value = reason;
    ask.close('ok');
    if (restoreFocus) btn.focus();
    await click;
    await flush();
  };

  const emitWindow = (type, event = {}) => {
    for (const fn of windowListeners.get(type) ?? []) fn(event);
  };

  return {
    ...exports,
    byId,
    ask,
    reasonInput,
    document,
    location,
    selection,
    flush,
    advance,
    navigate,
    pendingTimers,
    buttonNamed,
    confirm,
    emitWindow,
    get replacedLocation() { return replacedLocation; },
  };
}

const jsonResp = (status, body) => ({
  status,
  ok: status >= 200 && status < 300,
  json: async () => body,
});

const emptyOverview = (extra = {}) => ({
  version: 'v1.2.3',
  paused: null,
  running: 0,
  queued: 0,
  machines: [],
  targets: [],
  cache: { bytes: 0, entries: 0, hits: 0, misses: 0 },
  problems: [],
  ...extra,
});

const sampleMachine = {
  id: 'm1',
  name: 'alpha',
  online: true,
  drained: false,
  instances: 1,
  used: { cpu: 2, memory_mib: 512 },
  facts: { platform: { os: 'linux', arch: 'amd64' }, cpus: 4, memory_mib: 1536, agent_version: '1.0' },
  state: { accepting: true, room: { cpu: 4, memory_mib: 1536, disk_gib: 40 }, images: [], tiers: [] },
};

test('B-M7: slow responses (>5s) are not discarded and polling is sequential', async () => {
  let overviewCalls = 0;
  let resolveFirstOverview;
  const aborted = [];

  const h = createHarness({
    fetcher(url, init) {
      init?.signal?.addEventListener('abort', () => aborted.push(url));
      if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'op', role: 'operator' }));
      if (url === '/api/v1/overview') {
        overviewCalls++;
        if (overviewCalls === 1) return new Promise(r => { resolveFirstOverview = r; });
        return Promise.resolve(jsonResp(200, emptyOverview({ running: 7 })));
      }
      if (url === '/api/v1/jobs?limit=15') return Promise.resolve(jsonResp(200, []));
      throw new Error('unexpected ' + url);
    },
  });

  await h.flush();
  assert.equal(overviewCalls, 1);
  // Even after 12 seconds while the first request is in flight, no overlapping poll starts.
  await h.advance(12_000);
  assert.equal(overviewCalls, 1);
  assert.equal(aborted.length, 0);

  // First slow response completes and updates the UI.
  resolveFirstOverview(jsonResp(200, emptyOverview({ running: 3 })));
  await h.flush();
  assert.match(h.byId.get('main').text, /3/);
  assert.deepEqual(h.pendingTimers(), [5000]);

  // Next poll runs 5s after completion.
  await h.advance(5000);
  assert.equal(overviewCalls, 2);
  assert.match(h.byId.get('main').text, /7/);
});

test('B-M7: navigation aborts in-flight requests without showing offline error', async () => {
  let jobsAborted = false;
  let resolveJobs;

  const h = createHarness({
    hash: '#/jobs',
    fetcher(url, init) {
      if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'op', role: 'operator' }));
      if (url.startsWith('/api/v1/jobs?')) {
        init?.signal?.addEventListener('abort', () => { jobsAborted = true; });
        return new Promise((_res, rej) => {
          resolveJobs = () => rej(Object.assign(new Error('aborted'), { name: 'AbortError' }));
        });
      }
      if (url === '/api/v1/machines') return Promise.resolve(jsonResp(200, [sampleMachine]));
      if (url === '/api/v1/overview') return Promise.resolve(jsonResp(200, emptyOverview()));
      throw new Error('unexpected ' + url);
    },
  });

  await h.flush();
  await h.navigate('#/machines');
  assert.equal(jobsAborted, true);
  resolveJobs();
  await h.flush();
  assert.equal(h.byId.get('notice').hidden, true);
  assert.match(h.byId.get('main').text, /alpha/);
});

test('B-M8: initial 503 after whoami auto-recovers on retry', async () => {
  let calls = 0;
  const h = createHarness({
    fetcher(url) {
      if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'op', role: 'operator' }));
      if (url === '/api/v1/overview') {
        calls++;
        if (calls === 1) return Promise.resolve(jsonResp(503, { message: 'starting up' }));
        return Promise.resolve(jsonResp(200, emptyOverview({ running: 2 })));
      }
      if (url === '/api/v1/jobs?limit=15') return Promise.resolve(jsonResp(200, []));
      throw new Error('unexpected ' + url);
    },
  });

  await h.flush();
  assert.equal(calls, 1);
  assert.equal(h.byId.get('notice').hidden, false);
  assert.equal(h.byId.get('notice').dataset.kind, 'offline');
  assert.deepEqual(h.pendingTimers(), [5000]);

  await h.advance(5000);
  assert.equal(calls, 2);
  assert.equal(h.byId.get('notice').hidden, true);
  assert.match(h.byId.get('main').text, /2/);
});

test('B-M8: 403/404 and failed navigation clear stale content and action buttons', async () => {
  const h = createHarness({
    hash: '#/machines/alpha',
    fetcher(url) {
      if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'op', role: 'operator' }));
      if (url === '/api/v1/machines/alpha') return Promise.resolve(jsonResp(200, sampleMachine));
      if (url === '/api/v1/overview') return Promise.resolve(jsonResp(200, emptyOverview()));
      if (url === '/api/v1/jobs/missing') return Promise.resolve(jsonResp(404, { message: 'no such job' }));
      if (url === '/api/v1/audit?limit=200') return Promise.resolve(jsonResp(403, { message: 'forbidden' }));
      if (url === '/api/v1/images') return Promise.resolve(jsonResp(503, { message: 'down' }));
      throw new Error('unexpected ' + url);
    },
  });

  await h.flush();
  assert.ok(h.buttonNamed('Drain'));

  await h.navigate('#/jobs/missing');
  assert.equal(h.buttonNamed('Drain'), undefined);
  assert.match(h.byId.get('main').text, /no such job/);
  assert.equal(h.byId.get('fresh').textContent, '');

  await h.navigate('#/machines/alpha');
  assert.ok(h.buttonNamed('Drain'));
  await h.navigate('#/audit');
  assert.equal(h.buttonNamed('Drain'), undefined);
  assert.match(h.byId.get('main').text, /forbidden/);

  await h.navigate('#/machines/alpha');
  assert.ok(h.buttonNamed('Drain'));
  await h.navigate('#/images');
  assert.equal(h.buttonNamed('Drain'), undefined);
  assert.equal(h.byId.get('notice').dataset.kind, 'offline');
});

test('B-M9: confirmation dialog reason is sent for all mutating actions', async () => {
  const sent = [];
  let paused = { by: 'alice', reason: 'break' };
  let targetPaused = false;
  let machineDrained = false;

  const h = createHarness({
    hash: '#/',
    fetcher(url, init) {
      if (init?.method && init.method !== 'GET') {
        sent.push({ method: init.method, url, body: init.body === undefined ? undefined : JSON.parse(init.body) });
        if (url === '/api/v1/resume') paused = null;
        if (url === '/api/v1/pause') paused = { by: 'adm' };
        if (url === '/api/v1/targets/t1') targetPaused = JSON.parse(init.body).paused;
        if (url === '/api/v1/machines/m1') machineDrained = JSON.parse(init.body).drained;
        return Promise.resolve(jsonResp(204, null));
      }
      if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'adm', role: 'admin' }));
      if (url === '/api/v1/overview') {
        return Promise.resolve(jsonResp(200, emptyOverview({
          paused,
          targets: [{ id: 't1', name: 'acme', paused: targetPaused, running: 0, queued: 0, url: 'https://github.com/acme' }],
        })));
      }
      if (url === '/api/v1/jobs?limit=15') return Promise.resolve(jsonResp(200, []));
      if (url === '/api/v1/machines/alpha') return Promise.resolve(jsonResp(200, { ...sampleMachine, drained: machineDrained }));
      if (url === '/api/v1/images') {
        return Promise.resolve(jsonResp(200, [
          { id: 'img-1', name: 'ubuntu', active: true, usable: false, machines: [] },
          { id: 'img-2', name: 'ubuntu', active: false, usable: true, machines: [] },
        ]));
      }
      if (url === '/api/v1/cache') {
        return Promise.resolve(jsonResp(200, { bytes: 100, entries: 1, hits: 1, misses: 0, repos: [{ repo: 'acme/app', bytes: 100, entries: 1 }] }));
      }
      if (url === '/api/v1/jobs/j1') {
        return Promise.resolve(jsonResp(200, { id: 'j1', name: 'ci', repo: 'acme/app', label: 'linux', state: 'running', instance: 'vm1', machine: 'alpha', queued_at: '2026-01-01T00:00:00Z' }));
      }
      throw new Error('unexpected ' + url);
    },
  });

  await h.flush();
  // Banner resume (overview already paused)
  await h.confirm('Resume', 'back online');
  await h.confirm('Pause everything', 'maint');
  await h.confirm('Pause', 'hold target');
  await h.confirm('Resume', 'go target');

  await h.navigate('#/machines/alpha');
  await h.confirm('Drain', 'kernel update');
  await h.confirm('Resume', 'update done');

  await h.navigate('#/images');
  await h.confirm('Build', 'rebuild');
  await h.confirm('Use', 'promote');

  await h.navigate('#/cache');
  await h.confirm('Clear', 'bad cache');

  await h.navigate('#/jobs/j1');
  await h.confirm('Stop job', 'stuck');

  assert.deepEqual(sent, [
    { method: 'POST', url: '/api/v1/resume', body: { reason: 'back online' } },
    { method: 'POST', url: '/api/v1/pause', body: { reason: 'maint' } },
    { method: 'PATCH', url: '/api/v1/targets/t1', body: { paused: true, reason: 'hold target' } },
    { method: 'PATCH', url: '/api/v1/targets/t1', body: { paused: false, reason: 'go target' } },
    { method: 'PATCH', url: '/api/v1/machines/m1', body: { drained: true, reason: 'kernel update' } },
    { method: 'PATCH', url: '/api/v1/machines/m1', body: { drained: false, reason: 'update done' } },
    { method: 'POST', url: '/api/v1/images/ubuntu/build', body: { reason: 'rebuild' } },
    { method: 'POST', url: '/api/v1/images/img-2/activate', body: { reason: 'promote' } },
    { method: 'DELETE', url: '/api/v1/cache/entries?repo=acme%2Fapp', body: { reason: 'bad cache' } },
    { method: 'POST', url: '/api/v1/jobs/j1/stop', body: { reason: 'stuck' } },
  ]);

  // Empty reason omits body on DELETE cache/entries.
  await h.navigate('#/cache');
  await h.confirm('Clear', '');
  assert.deepEqual(sent.at(-1), { method: 'DELETE', url: '/api/v1/cache/entries?repo=acme%2Fapp', body: undefined });
});

test('B-M10: said() does not translate names/commands/reasons and subjectText respects machine names', async () => {
  const ja = createHarness({
    lang: 'ja',
    fetcher: url => Promise.resolve(url === '/api/v1/whoami' ? jsonResp(200, { name: 'op', role: 'viewer' }) : jsonResp(200, emptyOverview())),
  });
  await ja.flush();

  assert.equal(ja.said('clock'), 'clock');
  assert.equal(ja.said('clock is offline'), 'clock はオフラインです');
  assert.equal(
    ja.said('Check that it runs, that its `runherd agent` service is started, and that it reaches this server. If it is gone for good, remove it with `runherd machine remove clock`.'),
    'マシンの電源、`runherd agent` サービスの起動、このサーバーへの接続を確認してください。もう使わない場合は `runherd machine remove clock` で削除してください。',
  );
  assert.equal(
    ja.said('1 job waits for clock, which no machine can run: clock is offline; clock has 2 CPUs, 4 needed'),
    'ジョブ 1 件が clock を待っていますが、実行できるマシンがありません: clock はオフラインです、clock の CPU は 2 個です（必要: 4 個）',
  );
  assert.equal(ja.said('alice has paused everything: clock'), 'alice がすべて一時停止しました: clock');
  assert.equal(ja.said('Build a new one: `runherd image build clock`.'), '`runherd image build clock` で新しく作成してください。');
  assert.equal(ja.said('Activate it: `runherd image activate clock`.'), '`runherd image activate clock` で有効にしてください。');
  assert.equal(ja.said("The clock of this server is 5m0s ahead of GitHub's."), 'このサーバーの時計は GitHub より 5 分 進んでいます。');
  assert.equal(ja.said('somebody used it in the last 5m0s'), '直近 5 分以内に人が使っていました');
  assert.equal(ja.said('clock somebody used it in the last 10m0s'), 'clock は直近 10 分以内に人が使っていました');
  assert.equal(ja.subjectText({ subject: 'clock', message: 'The machine is offline.' }), 'clock');
  assert.equal(ja.subjectText({ subject: 'clock', message: "The clock of this server is 5m0s ahead of GitHub's." }), '時計');
  assert.equal(ja.subjectText({ subject: 'machines', message: 'There is no machine yet, so nothing can run.' }), 'マシン');
  assert.equal(ja.subjectText({ subject: 'machines', message: 'The machine is offline.' }), 'machines');
  assert.equal(ja.subjectText({ subject: 'targets', message: 'Nothing sends jobs here yet.' }), 'ジョブの取得元');
  assert.equal(ja.subjectText({ subject: 'web interface', message: 'The certificate ends on 2027-01-01' }), '管理画面');
  assert.equal(ja.subjectText({ subject: 'audit log', message: 'Could not write file' }), '監査ログ');

  const en = createHarness({
    lang: 'en',
    fetcher: url => Promise.resolve(url === '/api/v1/whoami' ? jsonResp(200, { name: 'op', role: 'viewer' }) : jsonResp(200, emptyOverview())),
  });
  await en.flush();
  assert.equal(en.said("The clock of this server is 5m0s ahead of GitHub's."), "The clock of this server is 5m ahead of GitHub's.");
  assert.equal(en.said('alice has paused everything: 5m0s'), 'alice has paused everything: 5m0s');
});

test('Web UI Low (B + S): ending, stop button, single overview fetch, banner race, scoped links, gib, rel/isWeb', async () => {
  let overviewCalls = 0;
  let resolveSlowBanner;

  const h = createHarness({
    lang: 'ja',
    hash: '#/',
    fetcher(url) {
      if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'op', role: 'operator' }));
      if (url === '/api/v1/overview') {
        overviewCalls++;
        if (overviewCalls === 2) return new Promise(r => { resolveSlowBanner = r; });
        return Promise.resolve(jsonResp(200, emptyOverview()));
      }
      if (url === '/api/v1/jobs?limit=15') return Promise.resolve(jsonResp(200, []));
      if (url === '/api/v1/jobs/queued') {
        return Promise.resolve(jsonResp(200, { id: 'queued', name: 'wait', repo: 'acme/app', label: 'linux', state: 'queued', queued_at: '2026-01-01T00:00:00Z' }));
      }
      if (url === '/api/v1/jobs/ending') {
        return Promise.resolve(jsonResp(200, { id: 'ending', name: 'end', repo: 'acme/app', label: 'linux', state: 'ending', instance: 'vm1', machine: 'alpha', queued_at: '2026-01-01T00:00:00Z' }));
      }
      throw new Error('unexpected ' + url);
    },
  });

  await h.flush();
  assert.equal(overviewCalls, 1, 'overview page must fetch /overview only once');

  // Queued job without VM must not show Stop job button.
  await h.navigate('#/jobs/queued');
  assert.equal(h.buttonNamed('ジョブを停止'), undefined);

  // Ending job state is translated in Japanese.
  await h.navigate('#/jobs/ending');
  assert.match(h.byId.get('main').text, /終了処理中/);

  // gib() avoids integer rounding.
  assert.equal(h.gib(0), '0');
  assert.equal(h.gib(64), '0.06');
  assert.equal(h.gib(512), '0.5');
  assert.equal(h.gib(1024), '1');
  assert.equal(h.gib(1536), '1.5');
  assert.equal(h.gib(131072), '128');

  // isWeb() and link() enforce protocol/hostname/no-credentials and noopener noreferrer.
  assert.equal(h.isWeb('https://github.com/acme/app/actions/runs/1'), true);
  assert.equal(h.isWeb('http://ghes.local/acme/app'), true);
  assert.equal(h.isWeb('javascript:alert(1)'), false);
  assert.equal(h.isWeb('data:text/html,hi'), false);
  assert.equal(h.isWeb('https://'), false);
  assert.equal(h.isWeb('https://user:pass@example.com'), false);
  const anchor = h.link('https://github.com/acme/app', 'acme');
  assert.equal(anchor.getAttribute('rel'), 'noopener noreferrer');
  assert.equal(anchor.getAttribute('target'), '_blank');

  // Stale banner overview response must not clobber version/notice.
  if (resolveSlowBanner) {
    resolveSlowBanner(jsonResp(200, emptyOverview({ version: 'stale', paused: { by: 'ghost' } })));
    await h.flush();
    assert.notEqual(h.byId.get('version').textContent, 'stale');
    assert.equal(h.byId.get('notice').hidden, true);
  }

  // Scoped user does not get a 403 machine link, global cache hit counts, or global Resume button.
  const scoped = createHarness({
    lang: 'en',
    hash: '#/jobs/j1',
    fetcher(url) {
      if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'sc', role: 'operator', targets: ['acme/app'] }));
      if (url === '/api/v1/jobs/j1') {
        return Promise.resolve(jsonResp(200, { id: 'j1', name: 'ci', repo: 'acme/app', label: 'linux', state: 'running', instance: 'vm1', machine: 'alpha', queued_at: '2026-01-01T00:00:00Z' }));
      }
      if (url === '/api/v1/overview') return Promise.resolve(jsonResp(200, emptyOverview({ paused: { by: 'adm' } })));
      if (url === '/api/v1/jobs?limit=15') return Promise.resolve(jsonResp(200, []));
      if (url === '/api/v1/cache') return Promise.resolve(jsonResp(200, { bytes: 100, entries: 1, hits: 0, misses: 0, repos: [] }));
      throw new Error('unexpected ' + url);
    },
  });
  await scoped.flush();
  const machineLinks = scoped.byId.get('main').querySelectorAll('a').filter(a => a.hash === '#/machines/alpha');
  assert.equal(machineLinks.length, 0);
  assert.match(scoped.byId.get('main').text, /alpha/);

  await scoped.navigate('#/');
  assert.doesNotMatch(scoped.byId.get('main').text, /Cache hits/);
  assert.equal(scoped.buttonNamed('Resume'), undefined);

  await scoped.navigate('#/cache');
  assert.doesNotMatch(scoped.byId.get('main').text, /Cache hits|Found|Not found/);
});

test('confirming an action moves focus off the button and keeps polling alive', async () => {
  let machineDrained = false;
  let running = 1;
  let paused = null;
  let targetPaused = false;
  let showLink = true;
  let showUseImage = true;

  const h = createHarness({
    hash: '#/machines/alpha',
    fetcher(url, init) {
      if (init?.method === 'PATCH' && url === '/api/v1/machines/m1') {
        machineDrained = JSON.parse(init.body).drained;
        return Promise.resolve(jsonResp(204, null));
      }
      if (init?.method === 'PATCH' && url === '/api/v1/targets/t1') {
        targetPaused = JSON.parse(init.body).paused;
        return Promise.resolve(jsonResp(204, null));
      }
      if (init?.method === 'POST' && url === '/api/v1/resume') {
        paused = null;
        return Promise.resolve(jsonResp(204, null));
      }
      if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'adm', role: 'admin' }));
      if (url === '/api/v1/machines/alpha') return Promise.resolve(jsonResp(200, { ...sampleMachine, drained: machineDrained }));
      if (url === '/api/v1/overview') {
        return Promise.resolve(jsonResp(200, emptyOverview({
          paused,
          running,
          targets: [{ id: 't1', name: 'acme', paused: targetPaused, running: 0, queued: 0, url: 'https://github.com/acme' }],
        })));
      }
      if (url === '/api/v1/jobs?limit=15') {
        return Promise.resolve(jsonResp(200, showLink
          ? [{ id: 'j1', name: 'build', repo: 'acme/app', label: 'linux', state: 'running', machine: 'alpha', queued_at: '2026-01-01T00:00:00Z' }]
          : []));
      }
      if (url === '/api/v1/images') {
        const list = [{ id: 'img-1', name: 'ubuntu', active: true, usable: false, machines: [] }];
        if (showUseImage) list.push({ id: 'img-2', name: 'ubuntu', active: false, usable: true, machines: [] });
        return Promise.resolve(jsonResp(200, list));
      }
      throw new Error('unexpected ' + url);
    },
  });

  await h.flush();
  assert.ok(h.buttonNamed('Drain'));

  // Browser restores focus to the Drain button when closing the dialog; action() must move focus to #main.
  await h.confirm('Drain', 'maint', { restoreFocus: true });
  assert.equal(h.document.activeElement, h.byId.get('main'));
  assert.equal(h.buttonNamed('Drain'), undefined);
  assert.ok(h.buttonNamed('Resume'));

  // Subsequent polling continues updating the page.
  await h.navigate('#/');
  const targetPause = h.buttonNamed('Pause');
  assert.ok(targetPause);
  await h.confirm('Pause', 'hold', { restoreFocus: true });
  assert.equal(h.document.activeElement, h.byId.get('main'));
  assert.ok(h.buttonNamed('Resume'));
  running = 9;
  await h.advance(5000);
  assert.match(h.byId.get('main').text, /9/);

  // Canceling the dialog leaves focus on the enabled button, and polling still updates while keeping focus there.
  const resumeTarget = h.buttonNamed('Resume');
  const cancelClick = resumeTarget.dispatch('click');
  await h.flush(2);
  h.ask.close('cancel');
  resumeTarget.focus();
  await cancelClick;
  await h.flush();
  assert.equal(h.document.activeElement, resumeTarget);
  running = 11;
  await h.advance(5000);
  assert.match(h.byId.get('main').text, /11/);
  assert.equal(h.document.activeElement.tagName, 'button');
  assert.equal(h.document.activeElement.text, 'Resume');
  assert.notEqual(h.document.activeElement, resumeTarget, 'DOM should have been replaced');

  // Focused link keeps keyboard focus across refreshes, and falls back to #main when gone.
  const jobLink = h.byId.get('main').querySelectorAll('a').find(a => a.hash === '#/jobs/j1');
  assert.ok(jobLink);
  jobLink.focus();
  running = 12;
  await h.advance(5000);
  assert.match(h.byId.get('main').text, /12/);
  assert.equal(h.document.activeElement.hash, '#/jobs/j1');
  showLink = false;
  await h.advance(5000);
  assert.equal(h.document.activeElement, h.byId.get('main'));

  // Duplicate row names (ubuntu): focus stays on Use and falls back to #main if Use disappears instead of jumping to Build.
  await h.navigate('#/images');
  const useBtn = h.buttonNamed('Use');
  assert.ok(useBtn);
  useBtn.focus();
  await h.advance(5000);
  assert.equal(h.document.activeElement.text, 'Use');
  showUseImage = false;
  await h.advance(5000);
  assert.equal(h.document.activeElement, h.byId.get('main'));

  // Non-collapsed selection, active pointer press, focused input, and focused disabled button still defer updates.
  await h.navigate('#/');
  h.selection.isCollapsed = false;
  running = 21;
  await h.advance(5000);
  assert.doesNotMatch(h.byId.get('main').text, /21/);
  h.selection.isCollapsed = true;
  await h.advance(5000);
  assert.match(h.byId.get('main').text, /21/);

  const content = h.document.getElementById('content');
  h.emitWindow('pointerdown', { target: content, button: 0 });
  running = 22;
  await h.advance(5000);
  assert.doesNotMatch(h.byId.get('main').text, /22/);
  h.emitWindow('pointerup');
  await h.advance(5000);
  assert.match(h.byId.get('main').text, /22/);

  // A context menu or drag can consume the corresponding pointerup.
  for (const [button, end, count] of [[2, null, 31], [0, 'contextmenu', 32], [0, 'dragstart', 33]]) {
    h.emitWindow('pointerdown', { target: content, button });
    if (end) h.emitWindow(end);
    running = count;
    await h.advance(5000);
    assert.match(h.byId.get('main').text, new RegExp(String(count)));
  }

  const fakeInput = h.document.createElement('input');
  h.document.getElementById('content').append(fakeInput);
  fakeInput.focus();
  running = 23;
  await h.advance(5000);
  assert.doesNotMatch(h.byId.get('main').text, /23/);
  fakeInput.blur();
  const disabledBtn = h.buttonNamed('Pause everything');
  disabledBtn.disabled = true;
  disabledBtn.focus();
  running = 24;
  await h.advance(5000);
  assert.doesNotMatch(h.byId.get('main').text, /24/);
  disabledBtn.disabled = false;
  await h.advance(5000);
  assert.match(h.byId.get('main').text, /24/);

  // Banner Resume also moves focus to #main when confirmed.
  paused = { by: 'ops' };
  await h.advance(5000);
  const bannerResume = h.byId.get('notice').querySelectorAll('button').find(b => b.text === 'Resume');
  assert.ok(bannerResume);
  bannerResume.focus();
  await h.advance(5000);
  assert.equal(h.byId.get('notice').querySelector('button'), bannerResume);
  assert.equal(h.document.activeElement, bannerResume);
  paused = { by: 'ops', reason: 'scheduled' };
  await h.advance(5000);
  assert.match(h.byId.get('notice').text, /scheduled/);
  assert.equal(h.byId.get('notice').querySelector('button'), bannerResume);
  const bannerClick = bannerResume.dispatch('click');
  await h.flush(2);
  assert.equal(h.ask.open, true);
  h.reasonInput.value = 'go';
  h.ask.close('ok');
  bannerResume.focus();
  await bannerClick;
  await h.flush();
  assert.equal(h.document.activeElement, h.byId.get('main'));
  assert.equal(h.byId.get('notice').hidden, true);
});

test('malformed percent-encoding in hash shows 404 and keeps polling alive', async () => {
  const h = createHarness({
    lang: 'ja',
    hash: '#/machines/alpha',
    fetcher(url) {
      if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'op', role: 'operator' }));
      if (url === '/api/v1/machines/alpha') return Promise.resolve(jsonResp(200, sampleMachine));
      if (url === '/api/v1/overview') return Promise.resolve(jsonResp(200, emptyOverview({ running: 5 })));
      if (url === '/api/v1/jobs?limit=15') return Promise.resolve(jsonResp(200, []));
      throw new Error('unexpected ' + url);
    },
  });

  await h.flush();
  assert.ok(h.buttonNamed('切り離す'));

  await h.navigate('#/%');
  assert.equal(h.buttonNamed('切り離す'), undefined);
  assert.match(h.byId.get('main').text, /ページが見つかりません。/);
  assert.equal(h.byId.get('fresh').textContent, '');
  assert.deepEqual(h.pendingTimers(), [5000]);

  await h.navigate('#/jobs/%E0%A4%A');
  assert.match(h.byId.get('main').text, /ページが見つかりません。/);
  assert.deepEqual(h.pendingTimers(), [5000]);

  // Polling timer remains active and navigation recovers cleanly.
  await h.advance(5000);
  assert.deepEqual(h.pendingTimers(), [5000]);
  await h.navigate('#/');
  assert.match(h.byId.get('main').text, /5/);
  assert.equal(h.byId.get('notice').hidden, true);
});

test('said(), subjectText(), and compound durations preserve names and translate accurately', async () => {
  const ja = createHarness({
    lang: 'ja',
    fetcher: url => Promise.resolve(url === '/api/v1/whoami' ? jsonResp(200, { name: 'op', role: 'viewer' }) : jsonResp(200, emptyOverview())),
  });
  await ja.flush();

  // Semicolons in machine names must not be split or partially translated.
  assert.equal(ja.said('a; b is offline'), 'a; b is offline');
  assert.equal(
    ja.said('1 job waits for linux, which no machine can run: a; b is offline'),
    'ジョブ 1 件が linux を待っていますが、実行できるマシンがありません: a; b is offline',
  );
  assert.equal(
    ja.said('1 job waits for linux, which no machine can run: alpha is offline; unknown reason'),
    'ジョブ 1 件が linux を待っていますが、実行できるマシンがありません: alpha is offline; unknown reason',
  );
  assert.equal(ja.said('alpha is offline; beta is drained'), 'alpha is offline; beta is drained');
  assert.equal(
    ja.said('1 job waits for clock, which no machine can run: clock is offline; clock has 2 CPUs, 4 needed'),
    'ジョブ 1 件が clock を待っていますが、実行できるマシンがありません: clock はオフラインです、clock の CPU は 2 個です（必要: 4 個）',
  );

  // subjectText("audit log") only translates genuine audit log problems.
  assert.equal(ja.subjectText({ subject: 'audit log', message: 'GitHub: unauthorized' }), 'audit log');
  assert.equal(ja.subjectText({ subject: 'audit log', message: '1 job waits for linux, which no machine can run: alpha is offline' }), 'audit log');
  assert.equal(ja.subjectText({ subject: 'audit log', message: 'The access token of gitlab-runner ends on 2027-01-01.' }), 'audit log');
  assert.equal(ja.subjectText({ subject: 'audit log', message: 'Could not copy new events to audit.file: disk full' }), '監査ログ');
  assert.equal(ja.subjectText({ subject: 'audit log', message: "the server's mark at the end of the audit log was removed" }), '監査ログ');
  assert.equal(ja.subjectText({ subject: 'audit log', message: "the server's mark at the end of the audit log was replaced" }), '監査ログ');
  assert.equal(ja.subjectText({ subject: 'audit log', message: 'the audit log was changed' }), '監査ログ');
  assert.equal(ja.subjectText({ subject: 'audit log', message: 'the audit log was changed: event 3, and maybe some before it, was removed or replaced' }), '監査ログ');
  assert.equal(ja.subjectText({ subject: 'audit log', message: 'the audit log was changed at or before event 3' }), '監査ログ');

  // Compound Go durations are translated in Japanese without breaking simple/unknown durations.
  assert.equal(ja.said('somebody used it in the last 1m30s'), '直近 1 分 30 秒以内に人が使っていました');
  assert.equal(ja.said('somebody used it in the last 1h30m0s'), '直近 1 時間 30 分以内に人が使っていました');
  assert.equal(ja.said('somebody used it in the last 1h0m30s'), '直近 1 時間 30 秒以内に人が使っていました');
  assert.equal(ja.said("The clock of this server is 1h2m3s ahead of GitHub's."), 'このサーバーの時計は GitHub より 1 時間 2 分 3 秒 進んでいます。');
  assert.equal(ja.said('somebody used it in the last 0s'), '直近 0 秒以内に人が使っていました');
  assert.equal(ja.said('somebody used it in the last 0m0s'), '直近 0 秒以内に人が使っていました');
  assert.equal(ja.said('somebody used it in the last 500ms'), '直近 500ms以内に人が使っていました');
});

test('#24: image focus tracks build ID across polling, reorder, removal, 503, and identifies build in dialog (EN/JA)', async () => {
  for (const lang of ['en', 'ja']) {
    const useLabel = lang === 'ja' ? '使用する' : 'Use';
    let images = [
      { id: 'v00-active', name: 'ubuntu', active: true, usable: false, manifest: { runner_version: '2.320.0' }, built_on: 'alpha', created_at: '2026-01-01T00:00:00Z', machines: [] },
      { id: 'v11-old', name: 'ubuntu', active: false, usable: true, manifest: { runner_version: '2.321.0' }, built_on: 'beta', created_at: '2026-01-02T00:00:00Z', machines: [] },
      { id: 'v22-other', name: 'ubuntu', active: false, usable: true, manifest: { runner_version: '2.322.0' }, built_on: 'gamma', created_at: '2026-01-03T00:00:00Z', machines: [] },
      { id: 'd1-other', name: 'debian', active: false, usable: true, manifest: { runner_version: '2.322.0' }, built_on: 'alpha', created_at: '2026-01-03T00:00:00Z', machines: [] },
    ];
    const activations = [];
    let failNextActivate = false;

    const h = createHarness({
      lang,
      hash: '#/images',
      fetcher(url, init) {
        if (init?.method === 'POST' && url.startsWith('/api/v1/images/') && url.endsWith('/activate')) {
          const id = decodeURIComponent(url.slice('/api/v1/images/'.length, -'/activate'.length));
          activations.push({ id, body: JSON.parse(init.body) });
          if (failNextActivate) {
            failNextActivate = false;
            return Promise.resolve(jsonResp(503, { message: 'database busy' }));
          }
          images = images.map(img => img.name === 'ubuntu'
            ? { ...img, active: img.id === id, usable: img.id !== id }
            : img);
          return Promise.resolve(jsonResp(200, images.find(img => img.id === id)));
        }
        if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'adm', role: 'admin' }));
        if (url === '/api/v1/images') return Promise.resolve(jsonResp(200, images));
        if (url === '/api/v1/overview') return Promise.resolve(jsonResp(200, emptyOverview()));
        throw new Error('unexpected ' + url);
      },
    });

    await h.flush();
    const rowUseBtn = id => {
      const tr = h.byId.get('main').querySelectorAll('tr').find(r => r.getAttribute('data-row-key') === `id:${id}`);
      return tr?.querySelectorAll('button').find(b => b.getAttribute('data-action') === 'activate');
    };
    const focusedRowKey = () => {
      let cur = h.document.activeElement;
      while (cur && cur.tagName !== 'tr') cur = cur.parentNode;
      return cur?.getAttribute('data-row-key') ?? null;
    };

    const oldBtn = rowUseBtn('v11-old');
    assert.ok(oldBtn);
    assert.equal(oldBtn.text, useLabel);
    assert.match(oldBtn.getAttribute('aria-label'), /ubuntu \(v11-old\)/);
    assert.match(oldBtn.getAttribute('aria-label'), new RegExp(useLabel));
    oldBtn.focus();

    // Identical 5s poll must keep focus on v11-old (not jump to v22-other).
    await h.advance(5000);
    assert.equal(focusedRowKey(), 'id:v11-old');

    // Reordering rows and prepending a newer same-name build must still keep focus on v11-old.
    images = [
      { id: 'v44-new', name: 'ubuntu', active: false, usable: true, manifest: { runner_version: '2.324.0' }, built_on: 'delta', created_at: '2026-01-04T00:00:00Z', machines: [] },
      images[2],
      images[0],
      images[1],
      images[3],
    ];
    await h.advance(5000);
    assert.equal(focusedRowKey(), 'id:v11-old');

    // Opening confirmation dialog shows identifying build info; canceling preserves focus across poll.
    const cancelClick = h.document.activeElement.dispatch('click');
    await h.flush(2);
    assert.equal(h.ask.open, true);
    assert.match(h.byId.get('ask-title').textContent, /ubuntu \(v11-old\)/);
    assert.match(h.byId.get('ask-text').textContent, /v11-old/);
    assert.match(h.byId.get('ask-text').textContent, /2\.321\.0/);
    assert.match(h.byId.get('ask-text').textContent, /beta/);
    h.ask.close('cancel');
    await cancelClick;
    await h.flush();
    assert.equal(focusedRowKey(), 'id:v11-old');
    await h.advance(5000);
    assert.equal(focusedRowKey(), 'id:v11-old');

    // 503 on activate shows error in #alert, moves focus to #main, and explicit retry succeeds.
    failNextActivate = true;
    const failClick = h.document.activeElement.dispatch('click');
    await h.flush(2);
    h.reasonInput.value = 'promote old';
    h.ask.close('ok');
    await failClick;
    await h.flush();
    assert.equal(h.document.activeElement, h.byId.get('main'));
    assert.equal(h.byId.get('alert').hidden, false);
    assert.match(h.byId.get('alert-text').textContent, /database busy/);
    assert.deepEqual(activations[0], { id: 'v11-old', body: { reason: 'promote old' } });

    // Different image name button stays selectable and distinct.
    const debianBtn = rowUseBtn('d1-other');
    debianBtn.focus();
    await h.advance(5000);
    assert.equal(focusedRowKey(), 'id:d1-other');

    // Re-selecting v11-old and retrying succeeds and clears #alert.
    rowUseBtn('v11-old').focus();
    const retryClick = h.document.activeElement.dispatch('click');
    await h.flush(2);
    h.reasonInput.value = 'retry old';
    h.ask.close('ok');
    await retryClick;
    await h.flush();
    assert.equal(h.byId.get('alert').hidden, true);
    assert.deepEqual(activations[1], { id: 'v11-old', body: { reason: 'retry old' } });

    // If focused build becomes unusable or disappears, focus falls back to #main instead of another build.
    rowUseBtn('v22-other').focus();
    images = images.map(img => img.id === 'v22-other' ? { ...img, usable: false } : img);
    await h.advance(5000);
    assert.equal(h.document.activeElement, h.byId.get('main'));

    rowUseBtn('v44-new').focus();
    images = images.filter(img => img.id !== 'v44-new');
    await h.advance(5000);
    assert.equal(h.document.activeElement, h.byId.get('main'));
  }
});

test('#26: action errors during global pause stay visible in #alert across overview polling (EN/JA)', async () => {
  for (const lang of ['en', 'ja']) {
    const resumeLabel = lang === 'ja' ? '再開' : 'Resume';
    const clearLabel = lang === 'ja' ? '消去' : 'Clear';
    const dismissLabel = lang === 'ja' ? '閉じる' : 'Dismiss';
    let paused = { by: 'alice', reason: 'maint' };
    let failResume = true;
    let failClear = true;
    let delayOverview = false;
    let resolveDelayedOverview = null;

    const h = createHarness({
      lang,
      hash: '#/',
      fetcher(url, init) {
        if (init?.method === 'POST' && url === '/api/v1/resume') {
          if (failResume) return Promise.resolve(jsonResp(503, { message: 'sqlite locked' }));
          paused = null;
          return Promise.resolve(jsonResp(204, null));
        }
        if (init?.method === 'DELETE' && url.startsWith('/api/v1/cache/entries')) {
          if (failClear) return Promise.resolve(jsonResp(503, { message: 'cache clear failed' }));
          return Promise.resolve(jsonResp(200, { deleted: 1 }));
        }
        if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'op', role: 'operator' }));
        if (url === '/api/v1/overview') {
          const resp = jsonResp(200, emptyOverview({ paused }));
          if (delayOverview) {
            delayOverview = false;
            return new Promise(r => { resolveDelayedOverview = () => r(resp); });
          }
          return Promise.resolve(resp);
        }
        if (url === '/api/v1/jobs?limit=15') return Promise.resolve(jsonResp(200, []));
        if (url === '/api/v1/cache') {
          return Promise.resolve(jsonResp(200, { bytes: 100, entries: 1, hits: 1, misses: 0, repos: [{ repo: 'acme/app', bytes: 100, entries: 1 }] }));
        }
        throw new Error('unexpected ' + url);
      },
    });

    await h.flush();
    assert.equal(h.byId.get('notice').hidden, false);
    assert.equal(h.byId.get('notice').dataset.kind, 'paused');
    assert.equal(h.byId.get('alert').hidden, true);
    assert.equal(h.byId.get('alert-dismiss').textContent, dismissLabel);

    // Failed Resume during global pause keeps pause banner in #notice and error in #alert.
    delayOverview = true;
    const resumeBtn = h.byId.get('notice').querySelectorAll('button').find(b => b.text === resumeLabel);
    assert.ok(resumeBtn);
    const click = resumeBtn.dispatch('click');
    await h.flush(2);
    h.reasonInput.value = 'try resume';
    h.ask.close('ok');
    await click;
    await h.flush();
    assert.equal(h.byId.get('alert').hidden, false);
    assert.match(h.byId.get('alert-text').textContent, /sqlite locked/);
    resolveDelayedOverview?.();
    await h.flush();
    assert.equal(h.byId.get('notice').hidden, false);
    assert.equal(h.byId.get('notice').dataset.kind, 'paused');
    assert.equal(h.byId.get('alert').hidden, false);
    assert.match(h.byId.get('alert-text').textContent, /sqlite locked/);

    // Subsequent 5s poll still preserves #alert.
    await h.advance(5000);
    assert.equal(h.byId.get('alert').hidden, false);
    assert.match(h.byId.get('alert-text').textContent, /sqlite locked/);

    // Explicit dismiss hides #alert and moves focus back to #main.
    h.byId.get('alert-dismiss').focus();
    h.byId.get('alert-dismiss').click();
    assert.equal(h.byId.get('alert').hidden, true);
    assert.equal(h.document.activeElement, h.byId.get('main'));

    // Another management action failing while paused (cache clear) stays visible after overview poll.
    await h.navigate('#/cache');
    await h.confirm(clearLabel, 'purge');
    assert.equal(h.byId.get('notice').dataset.kind, 'paused');
    assert.equal(h.byId.get('alert').hidden, false);
    assert.match(h.byId.get('alert-text').textContent, /cache clear failed/);
    await h.advance(5000);
    assert.equal(h.byId.get('alert').hidden, false);
    assert.match(h.byId.get('alert-text').textContent, /cache clear failed/);

    // Navigation clears stale action error.
    await h.navigate('#/');
    assert.equal(h.byId.get('alert').hidden, true);

    // Retry Resume succeeds: clears #alert and hides #notice pause banner.
    await h.confirm(resumeLabel, 'try again');
    assert.equal(h.byId.get('alert').hidden, false);
    assert.match(h.byId.get('alert-text').textContent, /sqlite locked/);
    failResume = false;
    await h.confirm(resumeLabel, 'db recovered');
    assert.equal(h.byId.get('alert').hidden, true);
    assert.equal(h.byId.get('notice').hidden, true);

    // Action error without global pause also stays in #alert and keeps #notice hidden.
    await h.navigate('#/cache');
    await h.confirm(clearLabel, 'still failing');
    assert.equal(h.byId.get('notice').hidden, true);
    assert.equal(h.byId.get('alert').hidden, false);
    assert.match(h.byId.get('alert-text').textContent, /cache clear failed/);
    h.byId.get('who').children[0].dispatch('change', { target: { value: lang === 'ja' ? 'en' : 'ja' } });
    await h.flush();
    assert.equal(h.byId.get('alert').hidden, true);
  }
});

test('#5: a failed jobs refresh after switching languages recovers in the new language', async () => {
  let calls = 0;
  const h = createHarness({
    hash: '#/jobs',
    fetcher(url) {
      if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'op', role: 'operator' }));
      if (url === '/api/v1/overview') return Promise.resolve(jsonResp(200, emptyOverview()));
      if (url.startsWith('/api/v1/jobs?')) {
        return Promise.resolve(++calls === 2 ? jsonResp(503, { message: 'unavailable' }) : jsonResp(200, []));
      }
      throw new Error('unexpected ' + url);
    },
  });
  await h.flush();
  assert.equal(calls, 1);
  h.byId.get('who').children[0].dispatch('change', { target: { value: 'ja' } });
  await h.flush();
  assert.equal(calls, 2);
  assert.equal(h.byId.get('notice').dataset.kind, 'offline');
  await h.advance(5000);
  assert.equal(calls, 3);
  assert.match(h.byId.get('main').text, /該当するジョブはありません/);
});

test('cpu_reserve displays reserved cores and vCPUs while keeping legacy simple', async () => {
  const mixedMachine = {
    id: 'm1',
    name: 'mix',
    online: true,
    drained: false,
    instances: 5,
    used: { cpu: 20, cpu_reserve_milli: 8000, memory_mib: 24 * 1024 },
    facts: { platform: { os: 'linux', arch: 'x64' }, cpus: 8, memory_mib: 64 * 1024, agent_version: '0.2' },
    state: { accepting: true, cpu_ratio: 2, room: { cpu: 8, memory_mib: 64 * 1024, disk_gib: 500 }, images: [], tiers: [] },
  };
  const h = createHarness({
    lang: 'en',
    hash: '#/',
    fetcher(url) {
      if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'op', role: 'viewer' }));
      if (url === '/api/v1/overview') return Promise.resolve(jsonResp(200, emptyOverview({ machines: [mixedMachine] })));
      if (url === '/api/v1/jobs?limit=15') return Promise.resolve(jsonResp(200, []));
      if (url === '/api/v1/machines/mix') return Promise.resolve(jsonResp(200, mixedMachine));
      throw new Error('unexpected ' + url);
    },
  });
  await h.flush();
  assert.match(h.byId.get('main').text, /Cores reserved/);
  assert.match(h.byId.get('main').text, /8 \/ 8 \(20 vCPUs\)/);

  await h.navigate('#/machines/mix');
  assert.match(h.byId.get('main').text, /8 of 8 cores \(20 vCPUs\) and 24 GiB of memory/);

  // Older server without cpu_reserve_milli keeps the simple display.
  const legacyMachine = {
    ...mixedMachine,
    used: { cpu: 4, memory_mib: 8 * 1024 },
  };
  const legacy = createHarness({
    lang: 'en',
    hash: '#/',
    fetcher(url) {
      if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'op', role: 'viewer' }));
      if (url === '/api/v1/overview') return Promise.resolve(jsonResp(200, emptyOverview({ machines: [legacyMachine] })));
      if (url === '/api/v1/jobs?limit=15') return Promise.resolve(jsonResp(200, []));
      throw new Error('unexpected ' + url);
    },
  });
  await legacy.flush();
  assert.match(legacy.byId.get('main').text, /CPUs in use/);
  assert.match(legacy.byId.get('main').text, /4 \/ 16/);
});

test('usage page renders EN/JA metrics, notices, scoped view, and repo click-through', async () => {
  for (const lang of ['en', 'ja']) {
    let priced = true;
    let lastJobsUrl = '';
    const calls = [];
    const h = createHarness({
      lang,
      hash: '#/usage',
      fetcher(url) {
        calls.push(url);
        if (url === '/api/v1/whoami') {
          return Promise.resolve(jsonResp(200, priced ? { name: 'op', role: 'operator' } : { name: 'v', role: 'viewer', targets: ['acme/web'] }));
        }
        if (url === '/api/v1/overview') return Promise.resolve(jsonResp(200, emptyOverview()));
        if (url.startsWith('/api/v1/jobs?')) {
          lastJobsUrl = url;
          return Promise.resolve(jsonResp(200, []));
        }
        if (url.startsWith('/api/v1/usage?')) {
          const base = {
            window: '7d',
            from: '2026-07-01T00:00:00Z',
            to: '2026-07-08T00:00:00Z',
            truncated: true,
            covered_from: '2026-07-03T00:00:00Z',
            total: {
              repos: 2, jobs: 5, vms: 6,
              execution_seconds: 71 * 3600, vm_seconds: 72 * 3600,
              billed_seconds: priced ? 71 * 3600 : 0,
              cost: priced ? '124.50' : '',
              unpriced_jobs: priced ? 2 : 0,
              excluded_jobs: priced ? 1 : 0,
            },
            repos: [
              {
                repo: 'acme/web', host: 'https://github.com',
                jobs: 4, vms: 5, execution_seconds: 71 * 3600, vm_seconds: 72 * 3600,
                avg_wait_seconds: 120, billed_seconds: priced ? 71 * 3600 : 0,
                cost: priced ? '124.50' : '', pricing_excluded: false,
              },
              {
                repo: 'acme/unpriced-only', host: 'https://github.com',
                jobs: 2, vms: 2, execution_seconds: 120, vm_seconds: 140,
                avg_wait_seconds: 10, billed_seconds: 0,
                cost: priced ? '0.00' : '', unpriced_jobs: priced ? 2 : 0, pricing_excluded: false,
              },
            ],
            other_repos: { repos: 1, jobs: 1, vms: 1, execution_seconds: 60, vm_seconds: 70, billed_seconds: 60, cost: '0.00' },
            sizes: [{ size: 'runherd-linux', jobs: 4, vms: 5, execution_seconds: 71 * 3600, vm_seconds: 72 * 3600, billed_seconds: priced ? 71 * 3600 : 0, priced, rate: priced ? '0.016' : '', cost: priced ? '124.50' : '' }],
            gitlab: [{ group: 'acme/gl', size: 'runherd-linux', vms: 2, vm_seconds: 3600 }],
          };
          if (priced) {
            base.pricing = { currency: 'USD', round_to_seconds: 60, min_duration_seconds: 60, rates: { 'runherd-linux': '0.016' } };
            base.overhead = { warm_idle_seconds: 1800, unassigned_vm_seconds: 600, unassigned_vms: 2, failed_before_job_vms: 1 };
          }
          return Promise.resolve(jsonResp(200, base));
        }
        throw new Error('unexpected ' + url);
      },
    });

    await h.flush();
    const text = h.byId.get('main').textContent;
    if (lang === 'en') {
      assert.match(text, /71 h/);
      assert.doesNotMatch(text, /2 days/);
      assert.match(text, /124\.50/);
      assert.match(text, /Unpriced/);
      assert.match(text, /Warm & idle VMs/);
      assert.match(text, /2 unpriced jobs and 1 excluded jobs/);
      assert.match(text, /Scan limit reached/);
      assert.match(text, /VM time only; GitLab jobs are not reported/);
      assert.match(text, /Billed time/);
    } else {
      assert.match(text, /71 時間/);
      assert.match(text, /124\.50/);
      assert.match(text, /未算定/);
      assert.match(text, /待機・未割当 VM/);
      assert.match(text, /未算定ジョブ 2 件と対象外ジョブ 1 件/);
      assert.match(text, /集計上限に達しました/);
      assert.match(text, /VM 時間のみ/);
      assert.match(text, /換算時間/);
    }
    const tables = h.byId.get('main').querySelectorAll('table');
    assert.match(tables[1].textContent, lang === 'en' ? /Billed time/ : /換算時間/);

    // Cost sort option is present when priced.
    const sortSel = h.byId.get('main').querySelectorAll('select')[1];
    assert.ok(sortSel.children.some(o => o.value === 'cost'));

    // Clicking repository navigates to #/jobs filtered by repo and host.
    const repoLink = h.byId.get('main').querySelectorAll('a').find(a => a.text === 'acme/web');
    assert.ok(repoLink);
    repoLink.dispatch('click', { preventDefault() {} });
    assert.equal(h.location.hash, '#/jobs');
    await h.navigate('#/jobs');
    assert.match(lastJobsUrl, /repo=acme%2Fweb/);
    assert.match(lastJobsUrl, /host=https%3A%2F%2Fgithub\.com/);

    // Scoped unpriced caller hides Overhead and removes cost sort option.
    priced = false;
    await h.navigate('#/usage');
    const unscopedText = h.byId.get('main').textContent;
    assert.doesNotMatch(unscopedText, /Warm & idle VMs|待機・未割当 VM/);
    assert.ok(!sortSel.children.some(o => o.value === 'cost') || !h.byId.get('main').querySelectorAll('select')[1].children.some(o => o.value === 'cost'));
  }
});

test('#28: usage sizes and Other distinguish exact zero, partial, unpriced, and excluded (EN/JA)', async () => {
  for (const lang of ['en', 'ja']) {
    const h = createHarness({
      lang,
      hash: '#/usage',
      fetcher(url) {
        if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'admin', role: 'admin' }));
        if (url === '/api/v1/overview') return Promise.resolve(jsonResp(200, emptyOverview()));
        if (url.startsWith('/api/v1/usage?')) {
          return Promise.resolve(jsonResp(200, {
            window: '24h',
            from: '2026-07-09T00:00:00Z',
            to: '2026-07-10T00:00:00Z',
            pricing: { currency: 'USD', round_to_seconds: 60, min_duration_seconds: 0, rates: { zero: '0.1', unk: '0.1', exc: '0.1', mix: '0.1' } },
            total: { repos: 2, jobs: 9, vms: 0, execution_seconds: 300, vm_seconds: 0, billed_seconds: 180, cost: '0.30', unpriced_jobs: 3, excluded_jobs: 4 },
            repos: [],
            other_repos: { repos: 1, jobs: 1, vms: 0, execution_seconds: 125, vm_seconds: 0, billed_seconds: 0, cost: '0.00', unpriced_jobs: 0, excluded_jobs: 1 },
            sizes: [
              { size: 'zero', jobs: 1, vms: 0, execution_seconds: 0, vm_seconds: 0, priced: true, rate: '0.1', priced_jobs: 1, billed_seconds: 0, cost: '0.00' },
              { size: 'unk', jobs: 1, vms: 0, execution_seconds: 0, vm_seconds: 0, priced: true, rate: '0.1', unpriced_jobs: 1, billed_seconds: 0, cost: '0.00' },
              { size: 'exc', jobs: 1, vms: 0, execution_seconds: 125, vm_seconds: 0, priced: true, rate: '0.1', excluded_jobs: 1, billed_seconds: 0, cost: '0.00' },
              { size: 'unkexc', jobs: 2, vms: 0, execution_seconds: 60, vm_seconds: 0, priced: true, rate: '0.1', unpriced_jobs: 1, excluded_jobs: 1, billed_seconds: 0, cost: '0.00' },
              { size: 'mix', jobs: 3, vms: 0, execution_seconds: 125, vm_seconds: 0, priced: true, rate: '0.1', priced_jobs: 1, unpriced_jobs: 1, excluded_jobs: 1, billed_seconds: 180, cost: '0.30' },
              { size: 'norate', jobs: 1, vms: 0, execution_seconds: 60, vm_seconds: 0, priced: false, excluded_jobs: 1 },
              { size: 'vmonly', jobs: 0, vms: 1, execution_seconds: 0, vm_seconds: 30, priced: true, rate: '0.1', billed_seconds: 0, cost: '0.00' },
            ],
            gitlab: [],
          }));
        }
        throw new Error('unexpected ' + url);
      },
    });

    await h.flush();
    const tables = h.byId.get('main').querySelectorAll('table');
    const repoRows = tables[0].querySelector('tbody').querySelectorAll('tr').map(r => r.textContent);
    const sizeRows = tables[1].querySelector('tbody').querySelectorAll('tr').map(r => r.textContent);
    if (lang === 'en') {
      assert.match(repoRows[0], /Other \(1 repo\).*–Excluded$/);
      assert.match(sizeRows[0], /zero.*0\.1 \/ min0 s0\.00 USD/);
      assert.match(sizeRows[1], /unk.*0\.1 \/ min–Unpriced/);
      assert.match(sizeRows[2], /exc.*0\.1 \/ min–Excluded/);
      assert.match(sizeRows[3], /unkexc.*0\.1 \/ min–1 unpriced, 1 excluded/);
      assert.match(sizeRows[4], /mix.*0\.1 \/ min3 min0\.30 USD \(1 unpriced, 1 excluded\)/);
      assert.match(sizeRows[5], /norate.*No rate–Excluded/);
      assert.match(sizeRows[6], /vmonly.*0\.1 \/ min––/);
    } else {
      assert.match(repoRows[0], /その他（1 リポジトリ）.*–対象外$/);
      assert.match(sizeRows[0], /zero.*0\.1 \/ 分0 秒0\.00 USD/);
      assert.match(sizeRows[1], /unk.*0\.1 \/ 分–未算定/);
      assert.match(sizeRows[2], /exc.*0\.1 \/ 分–対象外/);
      assert.match(sizeRows[3], /unkexc.*0\.1 \/ 分–未算定 1 件、対象外 1 件/);
      assert.match(sizeRows[4], /mix.*0\.1 \/ 分3 分0\.30 USD（未算定 1 件、対象外 1 件）/);
      assert.match(sizeRows[5], /norate.*単価なし–対象外/);
      assert.match(sizeRows[6], /vmonly.*0\.1 \/ 分––/);
    }
  }
});

test('#29: multi-host usage link filters jobs by origin and allows clearing host filter (EN/JA)', async () => {
  for (const lang of ['en', 'ja']) {
    const jobsUrls = [];
    const h = createHarness({
      lang,
      hash: '#/usage',
      fetcher(url) {
        if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'admin', role: 'admin' }));
        if (url === '/api/v1/overview') return Promise.resolve(jsonResp(200, emptyOverview()));
        if (url.startsWith('/api/v1/usage?')) {
          return Promise.resolve(jsonResp(200, {
            window: '7d',
            from: '2026-07-01T00:00:00Z',
            to: '2026-07-08T00:00:00Z',
            total: { repos: 3, jobs: 3, vms: 3, execution_seconds: 180, vm_seconds: 180 },
            repos: [
              { repo: 'teamkit/iris', host: 'https://github.com', jobs: 1, vms: 1, execution_seconds: 60, vm_seconds: 60, avg_wait_seconds: 1 },
              { repo: 'teamkit/iris', host: 'https://ghes.example.com', jobs: 1, vms: 1, execution_seconds: 60, vm_seconds: 60, avg_wait_seconds: 1 },
              { repo: 'teamkit/iris', jobs: 1, vms: 1, execution_seconds: 60, vm_seconds: 60, avg_wait_seconds: 1 },
            ],
            sizes: [],
            gitlab: [],
          }));
        }
        if (url.startsWith('/api/v1/jobs?')) {
          jobsUrls.push(url);
          const u = new URL('http://x' + url);
          const host = u.searchParams.get('host');
          const rows = [
            { id: 'ja', target: 'teamkit', host: 'https://github.com', repo: 'teamkit/iris', name: 'build-a', label: 'linux', state: 'completed', result: 'succeeded', queued_at: '2026-07-07T00:00:00Z' },
            { id: 'jb', target: 'ghes', host: 'https://ghes.example.com', repo: 'teamkit/iris', name: 'build-b', label: 'linux', state: 'completed', result: 'succeeded', queued_at: '2026-07-07T01:00:00Z' },
          ];
          return Promise.resolve(jsonResp(200, host ? rows.filter(r => r.host === host) : rows));
        }
        throw new Error('unexpected ' + url);
      },
    });

    await h.flush();
    const links = h.byId.get('main').querySelectorAll('a');
    const aLink = links.find(a => a.text === 'teamkit/iris (https://github.com)');
    const bLink = links.find(a => a.text === 'teamkit/iris (https://ghes.example.com)');
    assert.ok(aLink && bLink);
    assert.equal(links.filter(a => a.text?.startsWith('teamkit/iris')).length, 2);
    assert.match(h.byId.get('main').textContent, lang === 'en' ? /unknown host/ : /ホスト不明/);

    aLink.dispatch('click', { preventDefault() {} });
    await h.navigate('#/jobs');
    assert.equal(jobsUrls[0], '/api/v1/jobs?limit=100&repo=teamkit%2Firis&host=https%3A%2F%2Fgithub.com');

    const chip = h.byId.get('main').querySelectorAll('span').find(el => el.id === 'job-host-filter');
    assert.ok(chip);
    assert.equal(chip.hidden, false);
    assert.match(chip.textContent, lang === 'en' ? /Host: https:\/\/github\.com/ : /ホスト: https:\/\/github\.com/);
    const content = h.byId.get('main').querySelectorAll('div').find(el => el.id === 'content');
    assert.match(content.textContent, /teamkit\/iris \(https:\/\/github\.com\)/);
    assert.doesNotMatch(content.textContent, /build-b/);

    const clearBtn = chip.querySelector('button');
    assert.ok(clearBtn);
    assert.equal(clearBtn.textContent, lang === 'en' ? 'Clear host' : 'ホスト解除');
    clearBtn.focus();
    await h.advance(5000);
    assert.equal(chip.querySelector('button'), clearBtn);
    assert.equal(h.document.activeElement, clearBtn);
    assert.equal(jobsUrls[1], jobsUrls[0]);
    clearBtn.dispatch('click', {});
    await h.flush();
    assert.equal(chip.hidden, true);
    assert.equal(jobsUrls[2], '/api/v1/jobs?limit=100&repo=teamkit%2Firis');
    assert.match(content.textContent, /build-a/);
    assert.match(content.textContent, /build-b/);
  }
});

test('cache repo page filters by prefix, preserves input focus across refresh, and clears matching', async () => {
  const deleted = [];
  const requested = [];
  const h = createHarness({
    lang: 'en',
    hash: '#/cache',
    fetcher(url, init) {
      if (init?.method === 'DELETE') {
        deleted.push(url);
        return Promise.resolve(jsonResp(200, { entries: 1 }));
      }
      requested.push(url);
      if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'op', role: 'operator' }));
      if (url === '/api/v1/overview') return Promise.resolve(jsonResp(200, emptyOverview()));
      if (url === '/api/v1/cache') {
        return Promise.resolve(jsonResp(200, {
          bytes: 200, entries: 2, hits: 1, misses: 1,
          repos: [{ repo: 'acme/app', bytes: 200, entries: 2, used_at: '2026-07-08T00:00:00Z' }],
        }));
      }
      if (url.startsWith('/api/v1/cache/entries?')) {
        const u = new URL('https://x' + url);
        const prefix = u.searchParams.get('prefix') ?? '';
        const rows = [
          { key: 'npm-1', kind: 'actions', scope: 'refs/heads/main', size: 100, created_at: '2026-07-07T00:00:00Z', used_at: '2026-07-08T00:00:00Z' },
          { key: 'go-1', kind: 'actions', scope: 'refs/heads/main', size: 100, created_at: '2026-07-07T00:00:00Z', used_at: '2026-07-08T00:00:00Z' },
        ].filter(r => r.key.startsWith(prefix));
        return Promise.resolve(jsonResp(200, rows));
      }
      throw new Error('unexpected ' + url);
    },
  });

  await h.flush();
  const repoLink = h.byId.get('main').querySelectorAll('a').find(a => a.text === 'acme/app');
  assert.ok(repoLink);
  assert.equal(repoLink.getAttribute('href'), '#/cache/acme%2Fapp');

  await h.navigate('#/cache/acme%2Fapp');
  const input = h.byId.get('main').querySelector('input');
  assert.ok(input);
  input.focus();
  const oldClear = h.buttonNamed('Clear');
  input.value = 'npm-';
  input.dispatch('input');
  assert.equal(oldClear.disabled, true);
  input.dispatch('change');
  oldClear.click();
  assert.equal(h.byId.get('ask').open, false);
  assert.equal(deleted.length, 0);
  await h.flush();

  assert.ok(requested.some(u => u.includes('prefix=npm-')));
  assert.equal(h.document.activeElement, input);
  assert.match(h.byId.get('main').textContent, /npm-1/);
  assert.doesNotMatch(h.byId.get('main').textContent, /go-1/);

  // 5s background refresh keeps input node and focus intact.
  await h.advance(5000);
  assert.equal(h.byId.get('main').querySelector('input'), input);
  assert.equal(h.document.activeElement, input);

  // Operator clears only matching prefix.
  await h.confirm('Clear matching', 'drop npm');
  assert.equal(deleted.length, 1);
  assert.equal(deleted[0], '/api/v1/cache/entries?repo=acme%2Fapp&prefix=npm-');
  input.value = 'npm ';
  input.dispatch('change');
  await h.flush();
  assert.ok(requested.some(u => u.includes('prefix=npm+')));
  await h.confirm('Clear matching', 'literal prefix');
  assert.equal(deleted[1], '/api/v1/cache/entries?repo=acme%2Fapp&prefix=npm%20');
});

test('job details show measured CPU in cores only for jobs with samples', async () => {
  for (const lang of ['en', 'ja']) {
    const h = createHarness({
      lang,
      hash: '#/jobs/measured',
      fetcher(url) {
        if (url === '/api/v1/whoami') return Promise.resolve(jsonResp(200, { name: 'v', role: 'viewer' }));
        if (url === '/api/v1/overview') return Promise.resolve(jsonResp(200, emptyOverview()));
        if (url.startsWith('/api/v1/jobs/')) {
          return Promise.resolve(jsonResp(200, {
            id: 'example', name: 'build', repo: 'acme/web', state: 'completed', label: 'linux',
            queued_at: '2026-12-30T00:00:00Z', started_at: '2026-12-30T00:00:05Z', finished_at: '2026-12-30T00:00:30Z',
            outcome: url.endsWith('/measured') ? { avg_cpu_milli: 2375 } : {},
          }));
        }
        throw new Error('unexpected ' + url);
      },
    });
    await h.flush();
    const main = h.byId.get('main');
    assert.match(main.textContent, lang === 'ja' ? /平均 CPU 使用量2\.375 コア/ : /Average CPU usage2\.375 cores/);
    await h.navigate('#/jobs/legacy');
    assert.doesNotMatch(main.textContent, /Average CPU usage|平均 CPU 使用量/);
  }
});
