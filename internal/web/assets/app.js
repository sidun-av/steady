'use strict';
const $ = (id) => document.getElementById(id);
const SVG = 'http://www.w3.org/2000/svg';

// el makes an element. Text always goes in as text, never as HTML.
function el(tag, props, ...kids) {
  const svg = ['svg', 'path', 'line', 'text', 'circle', 'defs', 'linearGradient', 'stop', 'rect', 'g'].includes(tag);
  const e = svg ? document.createElementNS(SVG, tag) : document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (v == null || v === false) continue;
    if (k === 'on') for (const [n, f] of Object.entries(v)) e.addEventListener(n, f);
    else if (k === 'css') for (const [n, x] of Object.entries(v)) e.style.setProperty(n, x);
    else e.setAttribute(k, v === true ? '' : v);
  }
  for (const k of kids.flat()) if (k != null && k !== false) e.append(k);
  return e;
}

let state = null;
let failed = 0;
const sparks = {}; // host → history of the last day
let speedDay = {}; // the speed tests of the last day
let speedSeen = 0; // the result speedDay goes up to
let speedNote = ''; // why Test now did nothing
let sort = { by: 'cpu', down: true };
try { sort = JSON.parse(localStorage.getItem('steady-sort')) || sort; } catch { /* a private window */ }

// ---------- numbers ----------
const digits = (v, n) => v.toLocaleString('en', { minimumFractionDigits: n, maximumFractionDigits: n });
const pct = (v) => [digits(v, v < 10 ? 1 : 0), '%'];
function bytes(v) {
  if (v >= 1e12) return [digits(v / 1024 ** 4, 1), 'TB'];
  if (v >= 1e9) return [digits(v / 1024 ** 3, v / 1024 ** 3 < 10 ? 1 : 0), 'GB'];
  return [digits(v / 1024 ** 2, 0), 'MB'];
}
function speed(v) { // bytes/s in, bits/s out
  const b = v * 8;
  if (b >= 1e9) return [digits(b / 1e9, 1), 'Gbps'];
  if (b >= 1e6) return [digits(b / 1e6, b < 1e7 ? 1 : 0), 'Mbps'];
  return [digits(b / 1e3, 0), 'kbps'];
}
const rate = (v) => speed(v / 8); // bits/s, as a speed test says it
const millis = (v) => [digits(v, v < 10 ? 1 : 0), 'ms'];
const joined = ([v, u]) => (u === '%' ? `${v}%` : `${v} ${u}`);
const big = ([v, u]) => [v, el('small', {}, u === '%' ? '%' : ` ${u}`)];
function span(ms) {
  const m = Math.max(0, Math.round(ms / 60000));
  if (m < 1) return 'less than a minute';
  if (m < 60) return `${m} min`;
  const h = Math.floor(m / 60);
  if (h < 24) return m % 60 ? `${h} h ${m % 60} min` : `${h} h`;
  const d = Math.floor(h / 24);
  return h % 24 && d < 7 ? `${d} d ${h % 24} h` : `${d} d`;
}
const time = (t) => new Date(t).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', hour12: false });
function when(t) {
  const d = new Date(t);
  const day = d.toDateString() === new Date().toDateString() ? 'Today' : d.toLocaleDateString('en', { day: 'numeric', month: 'short' });
  return `${day}, ${time(t)}`;
}
const share = (v) => (v < 0 ? '–' : v >= 0.99995 ? '100%' : `${digits(Math.floor(v * 10000) / 100, 2)}%`);

// ---------- what can be drawn ----------
const KINDS = {
  cpu: { name: 'Processor', keys: ['cpu'], limit: 'cpu', unit: pct, max: 100, pick: (s) => [s.cpu], main: 'Load', second: 'Peaks' },
  mem: { name: 'Memory', keys: ['mem'], limit: 'mem', unit: pct, max: 100, pick: (s) => [100 * s.memUsed / s.memTotal], main: 'In use', second: 'Peaks' },
  temp: { name: 'Temperature', keys: ['temp'], limit: 'temp', unit: (v) => [digits(v, 0), '°C'], max: 100, pick: (s) => [s.temp], main: 'Processor', second: 'Peaks' },
  net: { name: 'Network', keys: ['rx', 'tx'], limit: 'net', unit: speed, pick: (s) => [s.rx, s.tx], main: 'Received', second: 'Sent' },
};
const limitOf = (k) => {
  const l = state.limits[k];
  return k === 'net' ? { high: l.high * 1e6 / 8, crit: l.crit * 1e6 / 8 } : l;
};
const level = (v, l) => (v == null ? 'off' : v >= l.crit ? 'crit' : v >= l.high ? 'warn' : 'ok');

let gradients = 0;
// paint makes the vertical gradient that colours a line by its height.
function paint(limit, max, y0, y1) {
  if (!limit) return { color: 'var(--ok)' };
  const id = `g${++gradients}`;
  const at = (v) => `${100 * Math.min(1, Math.max(0, v / max))}%`;
  const stops = [['var(--ok)', '0%'], ['var(--ok)', at(limit.high)], ['var(--warn)', at(limit.high)], ['var(--warn)', at(limit.crit)], ['var(--crit)', at(limit.crit)], ['var(--crit)', '100%']];
  return {
    color: `url(#${id})`,
    def: el('defs', {}, el('linearGradient', { id, gradientUnits: 'userSpaceOnUse', x1: 0, x2: 0, y1: y0, y2: y1 },
      stops.map(([c, o]) => el('stop', { offset: o, css: { 'stop-color': c } })))),
  };
}

// path draws the known stretches; a hole stays a hole.
function path(points, x, y, base) {
  let d = '', open = null, last = null;
  const close = () => { if (base == null && open != null && open === last) d += 'h0'; if (base != null && open != null) d += `L${x(last)} ${base}L${x(open)} ${base}Z`; open = null; };
  for (const [t, v] of points) {
    if (v == null) { close(); continue; }
    d += `${open == null ? 'M' : 'L'}${x(t).toFixed(1)} ${y(v).toFixed(1)}`;
    if (open == null) open = t;
    last = t;
  }
  close();
  return d;
}

function spark(points, limit, max) {
  const W = 200, H = 40;
  const s = el('svg', { viewBox: `0 0 ${W} ${H}`, preserveAspectRatio: 'none', 'aria-hidden': 'true' });
  const known = points.filter((p) => p[1] != null);
  if (known.length < 2) return s;
  const top = max || Math.max(...known.map((p) => p[1])) * 1.1 || 1;
  const to = Date.now(), from = to - 864e5;
  const x = (t) => W * (t - from) / (to - from), y = (v) => H - 1 - (H - 2) * Math.min(v, top) / top;
  const p = paint(limit, top, H - 1, 1);
  if (p.def) s.append(p.def);
  s.append(el('path', { d: path(points, x, y, H), fill: p.color, opacity: 0.16 }),
    el('path', { d: path(points, x, y), class: 'main', stroke: p.color, 'vector-effect': 'non-scaling-stroke', css: { 'stroke-width': '1.5px' } }));
  return s;
}

// ---------- overview ----------
function metric(host, kind) {
  const k = KINDS[kind], n = host.now, v = n ? k.pick(n)[0] : null, l = limitOf(k.limit);
  const h = sparks[host.name] || {};
  if (kind === 'temp' && v == null) return null;
  return el('button', { class: 'card metric', 'data-key': `${host.name}/${kind}`, on: { click: () => openMetric(host.name, kind) } },
    el('div', { class: 'name' }, k.name),
    el('div', { class: 'value num' }, v == null ? '–' : big(k.unit(v))),
    spark((h[k.keys[0]] || []).map((p) => [p.t, p.a]), l, k.max));
}

function machine(h) {
  const up = h.up && h.now;
  return el('section', {},
    el('h2', {}, h.name, el('small', {}, up ? `Up ${span(state.now - h.now.boot * 1000)}` : h.now ? 'Not responding' : h.error || 'Connecting…')),
    el('div', { class: 'metrics' }, Object.keys(KINDS).map((k) => metric(h, k))),
    up && h.now.disks && h.now.disks.length ? el('div', { class: 'card list disks' }, h.now.disks.map((d) =>
      el('button', { class: 'row disk', 'data-key': `${h.name}/disk${d.mount}`, on: { click: () => openDisk(h.name, d) } },
        el('span', { class: 'name' }, d.mount),
        el('span', { class: `track ${level(d.pct, state.limits.disk)}` }, el('i', { css: { width: `${d.pct}%` } })),
        el('span', { class: 'right num muted' }, `${joined(bytes(d.size - d.used))} free of ${joined(bytes(d.size))}`)))) : null);
}

// ---------- the internet connection ----------
const SPEED = { down: ['Download', rate], up: ['Upload', rate], ping: ['Ping', millis], jitter: ['Jitter', millis] };

function internet() {
  const s = state.speed;
  if (!s) return null;
  const last = s.last || {};
  const note = speedNote || (s.error && !s.running ? `Test at ${time(s.tried)} · ${s.error}` : '');
  return el('section', {},
    el('h2', {}, 'Internet', el('span', { class: 'tools' },
      el('small', { class: 'num' }, s.last ? when(s.last.at) : 'Not tested yet'),
      el('button', { class: 'button', 'data-key': 'speedtest', disabled: s.running, on: { click: testNow } }, s.running ? 'Testing…' : 'Test now'))),
    el('div', { class: 'metrics' }, Object.entries(SPEED).map(([k, [name, unit]]) => el('button', { class: 'card metric', 'data-key': `speed/${k}`, on: { click: () => openSpeed(k) } },
      el('div', { class: 'name' }, name),
      el('div', { class: 'value num' }, last[k] == null ? '–' : big(unit(last[k]))),
      spark(line(speedDay[k]))))),
    note ? el('p', { class: 'note muted', role: 'status' }, note) : null);
}

async function testNow() {
  speedNote = '';
  try {
    const r = await fetch('api/speedtest', { method: 'POST', headers: { 'X-Steady': '1' } });
    if (r.status === 429) {
      speedNote = `Not yet. Try again in ${span(1000 * r.headers.get('Retry-After'))}.`;
      setTimeout(() => { speedNote = ''; render(); }, 10000);
    }
    state = await get('api/state');
  } catch { /* poll tells when steady does not answer */ }
  render();
}

async function loadSpeed() {
  if (!state.speed) return;
  const seen = state.speed.last ? state.speed.last.at : 0;
  try { speedDay = await get(`api/history?${q({ speed: 1, range: '24h', n: 144 })}`); speedSeen = seen; } catch { /* next time */ }
}

function openSpeed(key) {
  const [name, unit] = SPEED[key];
  if (range === 'live' || range === '1h') range = '24h'; // an hour has one test
  const last = () => state.speed.last; // itself: a long range joins several tests into a point
  open({ title: name, unit, floor: unit === rate ? 1e6 : 10, main: name, sparse: true, latest: () => (last() ? [last()[key], `Latest · ${when(last().at)}`] : null),
    load: async (r) => [line((await get(`api/history?${q({ speed: 1, range: r, n: width() })}`))[key]), []] });
}

const checkLevel = (c) => (!c.known ? 'off' : c.up ? 'ok' : 'crit');
function dayline(c, n) {
  const today = Math.floor(state.now / 864e5), by = {};
  for (const d of c.days) by[d.t] = d;
  const out = [];
  for (let t = today - n + 1; t <= today; t++) {
    const d = by[t], all = d ? d.up + d.down : 0, u = all ? d.up / all : 0;
    const date = new Date(t * 864e5).toLocaleDateString('en', { day: 'numeric', month: 'short', timeZone: 'UTC' });
    out.push(el('i', { class: !all ? 'off' : u >= 0.999 ? 'ok' : u >= 0.95 ? 'warn' : 'crit', title: all ? `${date}: ${share(u)}` : `${date}: no data` }));
  }
  return el('span', { class: 'dayline', 'aria-hidden': 'true' }, out);
}

function checks() {
  const groups = new Map();
  for (const c of state.checks) {
    if (['host', 'disk', 'temperature', 'memory', 'speed'].includes(c.kind)) { if (!c.known || c.up) continue; } // shown above already
    const g = c.group || 'Checks';
    if (!groups.has(g)) groups.set(g, []);
    groups.get(g).push(c);
  }
  return [...groups].map(([g, list]) => {
    const up = list.filter((c) => c.up).length;
    return el('section', {},
      el('h2', {}, g, el('small', { class: 'num' }, `${up} of ${list.length} up`)),
      el('div', { class: 'card list' }, list.map((c) => el('button', { class: 'row check', 'data-key': `check/${c.name}`, on: { click: () => openCheck(c.name) } },
        el('span', { class: `dot ${checkLevel(c)}`, title: c.known ? (c.up ? 'Up' : 'Down') : 'Not known yet' }),
        el('span', { class: 'name' }, c.name, c.known && !c.up && c.error ? el('span', { class: 'muted' }, `  ${c.error}`) : null),
        dayline(c, 30),
        el('span', { class: 'right num muted' }, share(c.uptime30)),
        el('span', { class: 'right num muted ms' }, c.up && c.ms ? (c.ms < 1 ? '< 1 ms' : `${digits(c.ms, 0)} ms`) : '')))));
  });
}

// ---------- containers ----------
const COLUMNS = { name: 'Name', cpu: 'Processor', mem: 'Memory' };
function containers() {
  const out = [];
  for (const h of state.hosts.filter((x) => x.docker)) {
    const list = [...(h.containers || [])];
    list.sort((a, b) => (sort.by === 'name' ? a.name.localeCompare(b.name) : a[sort.by] - b[sort.by] || b.name.localeCompare(a.name)) * (sort.down ? -1 : 1));
    const total = h.now ? h.now.memTotal : 0;
    const head = (k) => el('button', { class: k === 'name' ? '' : 'right', 'data-key': `sort/${k}`, 'aria-sort': sort.by === k ? (sort.down ? 'descending' : 'ascending') : null,
      on: { click: () => { sort = { by: k, down: sort.by === k ? !sort.down : k !== 'name' }; try { localStorage.setItem('steady-sort', JSON.stringify(sort)); } catch { /* private */ } render(); } } }, COLUMNS[k], sort.by === k ? (sort.down ? ' ↓' : ' ↑') : '');
    out.push(el('section', {},
      el('h2', {}, h.name, el('small', { class: 'num' }, h.dockerUp ? `${list.filter((c) => c.state === 'running').length} of ${list.length} running` : 'Docker does not answer')),
      list.length ? el('div', { class: 'card list' },
        el('div', { class: 'row ct head' }, el('span'), head('name'), el('span', { class: 'since' }), head('cpu'), head('mem')),
        list.map((c) => {
          const on = c.state === 'running', bad = c.health === 'unhealthy' || c.state === 'restarting' || c.state === 'dead';
          return el('button', { class: 'row ct', 'data-key': `ct/${h.name}/${c.name}`, on: { click: () => openContainer(h.name, c.name) } },
            el('span', { class: `dot ${bad ? 'crit' : on ? 'ok' : 'off'}`, title: c.health || c.state }),
            el('span', { class: 'name' }, c.name),
            el('span', { class: 'since muted right' }, bad ? c.health || c.state : c.since.replace(/^Exited \(\d+\) /, 'Stopped ')),
            el('span', { class: 'right num' }, on && c.known ? joined(pct(c.cpu)) : ''),
            el('span', { class: 'right num', title: total && on ? `${digits(100 * c.mem / total, 1)}% of the memory` : null }, on ? joined(bytes(c.mem)) : ''));
        })) : null));
  }
  return out.length ? out : [el('p', { class: 'empty' }, 'No machine has docker in the config.')];
}

// ---------- events ----------
function events() {
  if (!state.events.length) return [el('p', { class: 'empty' }, 'No outages yet.')];
  return [el('section', {}, el('div', { class: 'card list' }, state.events.map((e) => {
    const names = e.services;
    return el('div', { class: 'row event' },
      el('span', { class: `dot ${e.end ? 'ok' : 'crit'}` }),
      el('div', { class: 'name' }, names.length > 3 ? `${names.length} services` : names.join(', '),
        names.length > 3 ? el('details', { class: 'muted' }, el('summary', {}, 'Full list'), names.join(', ')) : null),
      el('div', { class: 'right num muted' }, el('div', {}, when(e.start)), el('div', {}, e.end ? span(e.end - e.start) : 'still down')));
  })))];
}

// ---------- page ----------
const VIEWS = { overview: () => [...state.hosts.map(machine), internet(), ...checks()], containers, events };
function view() { const v = location.hash.slice(1); return VIEWS[v] ? v : 'overview'; }

function render() {
  for (const a of document.querySelectorAll('nav a')) {
    if (a.hash === `#${view()}`) a.setAttribute('aria-current', 'page'); else a.removeAttribute('aria-current');
  }
  if (!state) return;
  const bad = state.checks.filter((c) => c.known && !c.up);
  const text = failed > 2 ? 'Steady does not answer' : !bad.length ? 'Everything works' : bad.length === 1 ? `${bad[0].name} is down` : `${bad.length} problems`;
  $('title').textContent = text;
  document.title = bad.length ? `(${bad.length}) Steady` : 'Steady';
  $('dot').className = `dot ${failed > 2 ? 'off' : bad.length ? 'crit' : 'ok'}`;
  if (document.querySelector('main details[open]')) return; // somebody is reading it
  const key = document.activeElement && document.activeElement.dataset.key;
  gradients = 0;
  $('main').replaceChildren(...VIEWS[view()]().filter(Boolean));
  if (key) { const f = document.querySelector(`[data-key="${CSS.escape(key)}"]`); if (f) f.focus({ preventScroll: true }); }
}

async function get(url) {
  const r = await fetch(url);
  if (!r.ok) throw new Error(r.status);
  return r.json();
}
const q = (o) => new URLSearchParams(o).toString();

async function poll() {
  if (!document.hidden) {
    try { state = await get('api/state'); failed = 0; } catch { failed++; }
    if (state && state.speed && state.speed.last && state.speed.last.at !== speedSeen) await loadSpeed();
    render();
  }
  setTimeout(poll, 5000);
}
async function pollSparks() {
  if (state && !document.hidden) {
    await Promise.all(state.hosts.map(async (h) => {
      try { sparks[h.name] = await get(`api/history?${q({ host: h.name, keys: 'cpu,mem,temp,rx', range: '24h', n: 144 })}`); } catch { /* next time */ }
    }));
    await loadSpeed();
    render();
  }
  setTimeout(pollSparks, state ? 60000 : 300);
}

// ---------- the sheet with a graph ----------
const RANGES = { live: ['2 min', 12e4], '1h': ['1 h', 36e5], '24h': ['24 h', 864e5], '7d': ['7 d', 6048e5], '30d': ['30 d', 2592e6], '1y': ['1 y', 31536e6] };
let range = '1h';
let sheet = null; // what is open; a new object for every opening

function plot(o, main, second, from, to) {
  const box = $('plot');
  const W = Math.max(280, box.clientWidth), H = 220, R = 62, B = 20, T = 8;
  const values = [...main, ...second].map((p) => p[1]).filter((v) => v != null);
  const top = o.max || nice(Math.max(...values, o.floor || 1) * 1.05, o.unit);
  const x = (t) => (W - R) * (t - from) / (to - from), y = (v) => T + (H - B - T) * (1 - Math.min(v, top) / top);
  const s = el('svg', { viewBox: `0 0 ${W} ${H}`, role: 'img', 'aria-label': o.title });
  for (const f of [0, 0.5, 1]) {
    s.append(el('line', { class: 'grid', x1: 0, x2: W - R, y1: y(top * f), y2: y(top * f) }),
      el('text', { x: W - R + 8, y: y(top * f) + 4 }, f === 0 ? '0' : joined(o.unit(top * f))));
  }
  const days = to - from > 2 * 864e5;
  for (let i = 0; i < 4; i++) {
    const t = from + (to - from) * i / 4, d = new Date(t);
    s.append(el('text', { x: x(t), y: H - 3 }, days ? d.toLocaleDateString('en', { day: 'numeric', month: 'short' })
      : d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: to - from < 6e5 ? '2-digit' : undefined, hour12: false })));
  }
  const p = paint(o.limit, top, y(0), y(top));
  if (p.def) s.append(p.def);
  s.append(el('path', { class: 'second', d: path(second, x, y) }), el('path', { d: path(main, x, y, y(0)), fill: p.color, opacity: 0.18 }),
    el('path', { class: 'main', d: path(main, x, y), stroke: p.color }));
  if (o.sparse) { // few results: each is seen as a dot, also one alone
    const few = main.filter((m) => m[1] != null);
    for (const [i, m] of main.entries()) {
      const alone = (main[i - 1] || [])[1] == null && (main[i + 1] || [])[1] == null;
      if (m[1] != null && (alone || few.length <= 60)) s.append(el('circle', { class: 'dotted', cx: x(m[0]), cy: y(m[1]), r: 2.5 }));
    }
  }
  if (!values.length) s.append(el('text', { x: (W - R) / 2, y: H / 2, 'text-anchor': 'middle' }, 'No data yet'));
  const cross = el('line', { class: 'grid', y1: T, y2: y(0), visibility: 'hidden' });
  s.append(cross);
  box.replaceChildren(s);
  const known = main.filter((m) => m[1] != null);
  const now = () => {
    const [v, label] = (o.latest && o.latest()) || [known.length ? known[known.length - 1][1] : null, 'Now'];
    head(o, v, label);
    cross.setAttribute('visibility', 'hidden');
  };
  const move = (e) => {
    const r = s.getBoundingClientRect(), t = from + (e.clientX - r.left) * (W / r.width) / (W - R) * (to - from);
    let best = null;
    for (const m of known) if (!best || Math.abs(m[0] - t) < Math.abs(best[0] - t)) best = m;
    if (!best) return;
    cross.setAttribute('x1', x(best[0])); cross.setAttribute('x2', x(best[0])); cross.setAttribute('visibility', 'visible');
    sheet.hover = e;
    head(o, best[1], days ? when(best[0]) : new Date(best[0]).toLocaleTimeString([], { hour12: false }));
  };
  s.addEventListener('pointermove', move);
  s.addEventListener('pointerleave', () => { sheet.hover = null; now(); });
  if (sheet.hover) move(sheet.hover); else now();
  const sum = known.reduce((a, m) => a + m[1], 0);
  const all = [...known, ...(o.peaks ? second.filter((m) => m[1] != null) : [])].map((m) => m[1]);
  $('stats').replaceChildren(...(known.length ? [['Average', sum / known.length], ['Lowest', Math.min(...known.map((m) => m[1]))], ['Highest', Math.max(...all)]] : [])
    .map(([n, v]) => fact(n, joined(o.unit(v)))));
}
// nice rounds the top of the scale in the unit people read.
function nice(v, unit) {
  const k = unit === speed ? 8 : unit === bytes ? 1 / 1024 ** 2 : 1, x = v * k, e = 10 ** Math.floor(Math.log10(x));
  return [1, 2, 4, 5, 10].map((m) => m * e).find((m) => m >= x) / k;
}
function head(o, v, label) {
  $('now').replaceChildren(...(v == null ? ['–'] : big(o.unit(v))));
  $('now-label').textContent = label;
}
const fact = (n, v) => el('div', { class: 'fact' }, el('span', {}, n), el('span', { class: 'num' }, v));
const X = () => el('svg', { viewBox: '0 0 12 12' }, el('path', { d: 'M1 1l10 10M11 1L1 11' }));

function legend(o) {
  const k = (cls, text, line) => el('span', {}, el('i', { class: `${cls} ${line ? 'line' : ''}` }), text);
  const live = range === 'live';
  return [k('ok', o.main, true), o.second && (!live || !o.peaks) ? k('off', o.second, true) : null,
    ...(o.limit ? [k('ok', 'Normal'), k('warn', `from ${joined(o.unit(o.limit.high))}`), k('crit', `from ${joined(o.unit(o.limit.crit))}`)] : [])].filter(Boolean);
}

function open(o) {
  sheet = { o, hover: null };
  if (!o.live && range === 'live') range = '1h';
  const names = Object.keys(RANGES).filter((r) => r !== 'live' || o.live);
  const d = $('dialog');
  d.replaceChildren(el('div', { class: 'sheet' },
    el('div', { class: 'sheet-head' }, el('h2', { id: 'dialog-title' }, o.title), el('button', { class: 'close', 'aria-label': 'Close', on: { click: () => d.close() } }, X())),
    o.load ? [
      el('div', { class: 'segments', role: 'group', 'aria-label': 'Range' }, names.map((r) => el('button', { 'aria-pressed': String(r === range), on: { click: () => { range = r; open(o); } } }, RANGES[r][0]))),
      el('div', { class: 'card graph' }, el('div', { class: 'muted num', id: 'now-label' }, 'Now'), el('div', { class: 'value num', id: 'now' }, '–'),
        el('div', { class: 'keys' }, legend(o)), el('div', { class: 'plot', id: 'plot', css: { 'min-height': '220px' } })),
      el('div', { class: 'card facts', id: 'stats' }),
    ] : null,
    o.facts && o.facts.length ? el('div', { class: 'card facts' }, o.facts) : null,
    o.extra || null));
  if (!d.open) d.showModal();
  if (o.load) refresh(sheet);
}

async function refresh(mine) {
  while (sheet === mine && $('dialog').open) {
    const live = range === 'live';
    try {
      const [main, second] = await mine.o.load(range, mine);
      if (sheet !== mine) return;
      const to = Date.now();
      plot(mine.o, main, second, to - RANGES[range][1], to);
    } catch { /* tried again below */ }
    await new Promise((r) => setTimeout(r, live ? 1000 : range === '1h' ? 10000 : 60000));
  }
}
$('dialog').addEventListener('close', () => { sheet = null; });
$('dialog').addEventListener('click', (e) => { if (e.target === $('dialog')) $('dialog').close(); });

const line = (l, k = 'a') => (l || []).map((p) => [p.t, p[k]]);
const width = () => Math.min(300, Math.max(120, Math.round(innerWidth / 3)));

function openMetric(host, kind) {
  const k = KINDS[kind], peaks = kind !== 'net';
  open({ title: k.name, unit: k.unit, max: k.max, floor: 125000, limit: limitOf(k.limit), main: k.main, second: k.second, peaks, live: true,
    load: async (r, mine) => {
      if (r === 'live') {
        mine.samples = mine.samples || [];
        const last = mine.samples.length ? mine.samples[mine.samples.length - 1].at : 0;
        mine.samples = [...mine.samples, ...await get(`api/live?${q({ host, since: last })}`)].filter((s) => s.at > Date.now() - 125000);
        const pts = mine.samples.map((s) => [s.at, ...k.pick(s)]);
        return [pts.map((p) => [p[0], p[1]]), peaks ? [] : pts.map((p) => [p[0], p[2]])];
      }
      const h = await get(`api/history?${q({ host, keys: k.keys.join(), range: r, n: width() })}`);
      return [line(h[k.keys[0]]), peaks ? line(h[k.keys[0]], 'm') : line(h[k.keys[1]])];
    } });
}
function openDisk(host, d) {
  open({ title: d.mount, unit: pct, max: 100, limit: state.limits.disk, main: 'In use',
    load: async (r) => [line((await get(`api/history?${q({ host, keys: `disk.${d.mount}`, range: r, n: width() })}`))[`disk.${d.mount}`]), []] });
}
function openContainer(host, name) {
  const c = state.hosts.find((h) => h.name === host).containers.find((x) => x.name === name);
  let what = 'cpu';
  const show = () => open({ title: name, unit: what === 'cpu' ? pct : bytes, floor: what === 'cpu' ? 1 : 1024 ** 2, main: what === 'cpu' ? 'Processor' : 'Memory', second: 'Peaks', peaks: true,
    load: async (r) => { const k = `ct.${name}.${what}`, l = (await get(`api/history?${q({ host, keys: k, range: r, n: width() })}`))[k]; return [line(l), line(l, 'm')]; },
    facts: [fact('State', c.health && c.state === 'running' ? c.health : c.state), fact('Since', c.since), fact('Image', c.image)],
    extra: el('div', { class: 'segments', css: { 'margin-top': '14px', 'margin-bottom': '0' }, role: 'group', 'aria-label': 'Shown' }, [['cpu', 'Processor'], ['mem', 'Memory']].map(([k, n]) =>
      el('button', { 'aria-pressed': String(k === what), on: { click: () => { what = k; show(); } } }, n))) });
  show();
}
function openCheck(name) {
  const c = state.checks.find((x) => x.name === name);
  const timed = ['http', 'tcp', 'dns'].includes(c.kind);
  open({ title: name, unit: (v) => [digits(v, v < 10 ? 1 : 0), 'ms'], floor: 10, main: 'Response time', second: 'Peaks', peaks: true,
    load: timed ? async (r) => { const l = (await get(`api/history?${q({ check: name, range: r, n: width() })}`)).ms; return [line(l), line(l, 'm')]; } : null,
    facts: [
      fact('State', !c.known ? 'Not known yet' : c.up ? 'Up' : c.error ? `Down: ${c.error}` : 'Down'),
      c.since ? fact('Since', when(c.since)) : null,
      fact('Uptime', `${share(c.uptime1)} in 24 h · ${share(c.uptime30)} in 30 d`),
      c.target ? fact('Address', c.target) : null,
      c.cert != null ? fact('Certificate', `${c.cert} days left`) : null,
      c.kind === 'push' && c.last ? fact('Last report', when(c.last)) : null,
    ].filter(Boolean) });
}

addEventListener('hashchange', () => { render(); scrollTo(0, 0); });
document.addEventListener('visibilitychange', async () => { if (!document.hidden) { try { state = await get('api/state'); failed = 0; } catch { /* poll goes on */ } render(); } });
render();
poll();
pollSparks();
