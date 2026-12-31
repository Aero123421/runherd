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
    this.textContent = text;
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
  focus() { this.focused = true; }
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
  const make = (id, tag = 'div') => {
    const el = new FakeNode(tag);
    el.id = id;
    byId.set(id, el);
    return el;
  };
  make('nav', 'nav');
  make('version', 'p');
  make('fresh', 'span');
  make('who', 'span');
  make('notice', 'p').hidden = true;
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
    createElement: tag => new FakeNode(tag.toLowerCase()),
    createElementNS: (_ns, tag) => new FakeNode(tag.toLowerCase()),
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
    console,
    fetch: (url, init) => fetcher(url, init),
    getSelection: () => ({ isCollapsed: true }),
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

  const confirm = async (label, reason = '') => {
    const btn = buttonNamed(label);
    assert.ok(btn, `button ${label} not found`);
    const click = btn.dispatch('click');
    await flush(2);
    assert.equal(ask.open, true);
    reasonInput.value = reason;
    ask.close('ok');
    await click;
    await flush();
  };

  return {
    ...exports,
    byId,
    ask,
    reasonInput,
    document,
    location,
    flush,
    advance,
    navigate,
    pendingTimers,
    buttonNamed,
    confirm,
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
