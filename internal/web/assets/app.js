'use strict';
const $ = (id) => document.getElementById(id);
const SVG = 'http://www.w3.org/2000/svg';

// el makes an element. Text always goes in as text, never as HTML.
function el(tag, props, ...kids) {
  const svg = ['svg', 'path', 'line', 'text', 'circle', 'defs', 'linearGradient', 'stop'].includes(tag);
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
let speedWeek = {}; // the speed tests of the last week
let speedSeen = 0; // the result speedWeek goes up to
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
const ago = (t) => { const m = state.now - t; return m < 60000 ? 'just now' : `${span(m).replace(/ \d+ (min|h)$/, '')} ago`; };
const some = (n, one) => `${n} ${one}${n === 1 ? '' : 's'}`;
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
  if (!limit) return { color: 'var(--data)' };
  const id = `g${++gradients}`;
  const at = (v) => `${100 * Math.min(1, Math.max(0, v / max))}%`;
  const stops = [['var(--data)', '0%'], ['var(--data)', at(limit.high)], ['var(--warn)', at(limit.high)], ['var(--warn)', at(limit.crit)], ['var(--crit)', at(limit.crit)], ['var(--crit)', '100%']];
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

function spark(points, limit, max, { ms = 864e5, dots } = {}) {
  const W = 200, H = 56;
  const s = el('svg', { viewBox: `0 0 ${W} ${H}`, preserveAspectRatio: 'none', 'aria-hidden': 'true' });
  const known = points.filter((p) => p[1] != null);
  s.append(el('line', { class: 'grid', x1: 0, x2: W, y1: H, y2: H, 'vector-effect': 'non-scaling-stroke' }));
  if (known.length < 2) return s;
  const top = max || Math.max(...known.map((p) => p[1])) * 1.15 || 1;
  const to = Date.now(), from = to - ms;
  const x = (t) => W * (t - from) / (to - from), y = (v) => H - 1 - (H - 2) * Math.min(v, top) / top;
  const p = paint(limit, top, H - 1, 1);
  if (p.def) s.append(p.def);
  s.append(el('path', { d: path(points, x, y, H), fill: p.color, opacity: 0.12 }),
    el('path', { d: path(points, x, y), class: 'main', stroke: p.color, 'vector-effect': 'non-scaling-stroke' }));
  // a line without length and with round ends: a dot that stays round when the drawing is stretched
  if (dots) for (const [t, v] of known) s.append(el('path', { d: `M${x(t).toFixed(1)} ${y(v).toFixed(1)}h.01`, class: 'main', stroke: p.color, 'vector-effect': 'non-scaling-stroke', css: { 'stroke-width': '5px' } }));
  return s;
}

const ICONS = { check: 'M5 12.8l4.6 4.6L19 7.2', alert: 'M12 6v7.5M12 17.6v.1', wait: 'M7 12h.1M12 12h.1M17 12h.1' };
const icon = (name) => el('svg', { viewBox: '0 0 24 24', 'aria-hidden': 'true' }, el('path', { d: ICONS[name] }));

// ---------- is everything all right ----------
// What the machines watch by themselves: shown in their own cards, and among
// the services only when it is a problem.
const OWN = ['host', 'disk', 'temperature', 'memory', 'speed', 'proxmox', 'guest', 'backup'];
const services = () => state.checks.filter((c) => !OWN.includes(c.kind));
const resting = (c) => c.optional && c.known && !c.up; // off, and that is all right
const problems = () => state.checks.filter((c) => c.known && !c.up && !c.optional);
const dayOf = (t) => { const d = new Date(t); return Date.UTC(d.getFullYear(), d.getMonth(), d.getDate()) / 864e5; };
const dayName = (n) => new Date(n * 864e5).toLocaleDateString('en', { day: 'numeric', month: 'short', timeZone: 'UTC' });
const names = (l, n) => (l.length > n ? some(l.length, 'service') : l.join(', '));

const startOf = (n) => { const d = new Date(n * 864e5); return new Date(d.getUTCFullYear(), d.getUTCMonth(), d.getUTCDate()).getTime(); };
// times is a stretch as the bar of a day tells it: another day is named.
function times(from, to, day) {
  const at = (t) => (dayOf(t) === day ? time(t) : `${dayName(dayOf(t))}, ${time(t)}`);
  return to && at(from) === at(to) ? at(from) : `${at(from)} – ${to ? at(to) : 'now'}`;
}

// ---------- what a bar stands for ----------
// The browser's own title comes late and is gone with every new drawing.
const tips = new WeakMap(); // bar → its lines
const tipped = (bar, lines) => { tips.set(bar, lines); return bar; };
let pointer = null; // where the mouse or the finger is
function tip() {
  const box = $('tip'), at = pointer && document.elementFromPoint(pointer.x, pointer.y);
  const row = at && at.closest('.days');
  // the nearest bar: there are gaps between them, and short ones
  const bar = row && [...row.children].reduce((a, b) => { const d = (e) => { const r = e.getBoundingClientRect(); return Math.abs(pointer.x - (r.left + r.right) / 2); }; return d(b) < d(a) ? b : a; });
  for (const b of document.querySelectorAll('.days i.at')) if (b !== bar) b.classList.remove('at');
  if (!bar || !tips.has(bar)) { box.hidden = true; return; }
  bar.classList.add('at');
  const [first, ...rest] = tips.get(bar)();
  const lines = rest.length > 5 ? [...rest.slice(0, 4), `${rest.length - 4} more`] : rest;
  box.replaceChildren(el('b', {}, first), ...lines.map((l) => el('span', {}, l)));
  const host = $('dialog').open ? $('dialog') : document.body; // an open dialog covers everything outside it
  if (box.parentNode !== host) host.append(box);
  box.hidden = false;
  const r = bar.getBoundingClientRect(), w = box.offsetWidth, h = box.offsetHeight;
  box.style.left = `${Math.max(8, Math.min(document.documentElement.clientWidth - w - 8, (r.left + r.right) / 2 - w / 2))}px`;
  const above = row.getBoundingClientRect().top - h - 8;
  box.style.top = `${above >= 8 ? above : row.getBoundingClientRect().bottom + 8}px`;
}
for (const n of ['pointermove', 'pointerdown']) addEventListener(n, (e) => { pointer = { x: e.clientX, y: e.clientY, touch: e.pointerType !== 'mouse' }; tip(); });
document.documentElement.addEventListener('pointerleave', (e) => { if (e.pointerType === 'mouse') { pointer = null; tip(); } });
addEventListener('scroll', () => { pointer = null; tip(); }, true);

// outages sums up the last n days: how many, how long, and by day.
function outages(n) {
  const today = dayOf(state.now), first = today - n + 1, by = {}, list = state.events.filter((e) => dayOf(e.end || state.now) >= first);
  let total = 0, longest = 0;
  for (const e of list) {
    const end = e.end || state.now;
    for (let t = Math.max(first, dayOf(e.start)); t <= dayOf(end); t++) {
      const d = by[t] = by[t] || { list: [], ms: 0 }, ms = Math.min(end, startOf(t + 1)) - Math.max(e.start, startOf(t));
      d.list.push(e); d.ms += ms; total += ms;
    }
    longest = Math.max(longest, end - e.start);
  }
  return { list, by, total, longest };
}

function month() {
  const o = outages(30), today = dayOf(state.now);
  const first = Math.min(today, ...state.checks.flatMap((c) => c.days.slice(0, 1).map((d) => d.t)));
  const out = [];
  for (let t = today - 29; t <= today; t++) {
    const d = o.by[t];
    out.push(tipped(el('i', { class: d ? (d.ms >= 18e5 ? 'crit' : 'warn') : t < first ? 'off' : 'ok' }), () => [`${dayName(t)} · ${d ? `${some(d.list.length, 'outage')}, ${span(d.ms)}` : t < first ? 'No data' : 'No outages'}`,
      ...(d ? d.list : []).map((e) => `${times(e.start, e.end, t)}  ${names(e.services, 2)}`)]));
  }
  return el('div', { class: 'month' },
    el('div', { class: 'month-top muted num' }, el('span', {}, 'Last 30 days'), el('span', {}, o.list.length ? `${some(o.list.length, 'outage')}, ${span(o.total)}` : 'No outages')),
    el('div', { class: 'days', 'aria-hidden': 'true' }, out));
}

function hero() {
  const bad = problems(), lost = failed > 2, last = state.events.find((e) => e.end);
  const title = lost ? 'Steady does not answer' : !bad.length ? 'Everything works' : bad.length === 1 ? `${bad[0].name} ${OWN.includes(bad[0].kind) && !['host', 'proxmox', 'guest'].includes(bad[0].kind) ? 'needs attention' : 'is down'}` : `${bad.length} problems`;
  const sub = lost ? `What you see is from ${time(state.now)}` : [some(services().length, 'service'),
    last ? `last outage ${ago(last.start)}: ${names(last.services, 2)}, ${span(last.end - last.start)}` : 'no outages yet'].join(' · ');
  return el('section', { class: 'hero' },
    el('div', { class: 'hero-what', role: 'status' }, el('span', { class: `badge ${lost ? 'off' : bad.length ? 'crit' : 'ok'}` }, icon(lost ? 'wait' : bad.length ? 'alert' : 'check')),
      el('div', {}, el('h1', {}, title), el('p', {}, sub))),
    month());
}

function trouble() {
  const bad = problems();
  if (!bad.length) return null;
  return el('div', { class: 'card list problems' }, bad.map((c) => el('button', { class: 'row problem', 'data-key': `problem/${c.name}`, on: { click: () => openCheck(c.name) } },
    el('span', { class: 'dot crit' }),
    el('div', {}, el('div', { class: 'name' }, c.name), el('div', { class: 'muted' }, c.error || 'down')),
    el('span', { class: 'right num muted' }, `for ${span(state.now - c.since)}`))));
}

// ---------- machines ----------
function metric(host, kind) {
  const k = KINDS[kind], n = host.up ? host.now : null, v = n ? k.pick(n)[0] : null;
  if (kind === 'temp' && (host.now ? k.pick(host.now)[0] : null) == null) return null;
  const day = (sparks[host.name] || {})[k.keys[0]] || [], limit = limitOf(k.limit);
  const peak = Math.max(...day.map((p) => (p.m == null ? -1 : p.m)));
  const more = !n ? '' : kind === 'mem' ? `${joined(bytes(n.memUsed))} of ${joined(bytes(n.memTotal))}`
    : kind === 'net' ? (n.tx == null ? '' : `${joined(speed(n.tx))} sent`) : peak >= 0 ? `Peak ${joined(k.unit(peak))} in 24 h` : '';
  return el('button', { class: 'metric', 'data-key': `${host.name}/${kind}`, on: { click: () => openMetric(host.name, kind) } },
    el('div', { class: 'muted' }, k.name),
    el('div', { class: 'value' }, v == null ? '–' : big(k.unit(v))),
    // up to the first limit, or higher when it was higher: a quiet day is still a readable line
    spark(day.map((p) => [p.t, p.a]), limit, k.max && Math.min(k.max, 1.05 * Math.max(limit.high, ...day.map((p) => p.a || 0)))),
    el('div', { class: 'muted num' }, more || '\u00a0'));
}

const mountName = (m) => (m === '/' ? 'System' : m.split(/[\\/]/).filter(Boolean).pop());

function machine(h) {
  const up = h.up && h.now;
  return el('section', { class: 'card panel' },
    el('h3', {}, h.name, el('small', { class: up ? '' : 'bad' }, up ? (h.now.boot ? `Up for ${span(state.now - h.now.boot * 1000)}` : '') : h.now ? 'Not responding' : h.error || 'Connecting…')),
    ((m) => el('div', { class: `metrics of${m.length}` }, m))(Object.keys(KINDS).map((k) => metric(h, k)).filter(Boolean)),
    up && h.now.disks && h.now.disks.length ? el('div', { class: 'disks' }, h.now.disks.map((d) => {
      const l = level(d.pct, state.limits.disk);
      return el('button', { class: 'disk', title: d.mount, 'data-key': `${h.name}/disk${d.mount}`, on: { click: () => openDisk(h.name, d) } },
        el('div', { class: 'pair' }, el('span', {}, mountName(d.mount)), el('span', { class: 'num muted' }, `${joined(bytes(d.size - d.used))} free`)),
        el('span', { class: `track ${l === 'ok' ? '' : l}` }, el('i', { css: { width: `${d.pct}%` } })));
    })) : null);
}

// ---------- the internet connection ----------
const SPEED = { down: ['Download', rate], up: ['Upload', rate], ping: ['Ping', millis], jitter: ['Jitter', millis] };

function internet() {
  const s = state.speed;
  if (!s) return null;
  const last = s.last || {};
  const note = speedNote || (s.error && !s.running ? `Test at ${time(s.tried)}: ${s.error}` : [s.last ? when(s.last.at) : 'Not tested yet', s.next > state.now ? `next at ${time(s.next)}` : ''].filter(Boolean).join(' · '));
  const one = (k, small) => el('button', { class: `rate ${small ? 'small' : ''}`, 'data-key': `speed/${k}`, on: { click: () => openSpeed(k) } },
    el('div', { class: 'muted' }, SPEED[k][0]), el('div', { class: 'value' }, last[k] == null ? '–' : big(SPEED[k][1](last[k]))));
  return el('section', { class: 'card panel' },
    el('h3', {}, 'Internet', el('button', { class: 'button', 'data-key': 'speedtest', disabled: s.running, on: { click: testNow } }, s.running ? 'Testing…' : 'Test now')),
    el('div', { class: 'rates' }, one('down'), one('up')),
    el('button', { class: 'week', 'data-key': 'speed/week', 'aria-label': 'Download in the last 7 days', on: { click: () => { range = '7d'; openSpeed('down'); } } },
      spark(line(speedWeek.down), null, null, { ms: 6048e5, dots: (speedWeek.down || []).length < 60 }), el('span', { class: 'muted' }, 'Download, 7 days')),
    el('div', { class: 'rates' }, one('ping', true), one('jitter', true)),
    el('p', { class: 'foot muted num', role: 'status' }, note));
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
  try { speedWeek = await get(`api/history?${q({ speed: 1, range: '7d', n: 168 })}`); speedSeen = seen; } catch { /* next time */ }
}

// tests lists the last ones, with those that failed.
function tests() {
  const list = (state.speed.tests || []).slice(0, 8), num = (k, v) => el('span', { class: 'right num' }, v == null ? '–' : joined(SPEED[k][1](v)));
  if (!list.length) return null;
  return el('div', { class: 'card list tests' }, el('div', { class: 'row test head' }, el('span', {}, 'Last tests'), ...['down', 'up', 'ping'].map((k) => el('span', { class: 'right' }, SPEED[k][0]))),
    list.map((t) => el('div', { class: 'row test' }, el('span', { class: 'num' }, when(t.at)),
      t.down == null && t.up == null ? el('span', { class: 'why bad' }, t.error || 'failed') : ['down', 'up', 'ping'].map((k) => num(k, t[k])))));
}

function openSpeed(key) {
  const [name, unit] = SPEED[key];
  if (range === 'live' || range === '1h') range = '7d'; // an hour has one test at most
  const last = () => state.speed.last; // itself: a long range joins several tests into a point
  open({ title: name, unit, floor: unit === rate ? 1e6 : 10, main: name, sparse: true, latest: () => (last() ? [last()[key], when(last().at)] : null),
    after: tests(), facts: [fact('Measured to', state.speed.server)],
    load: async (r) => [line((await get(`api/history?${q({ speed: 1, range: r, n: width() })}`))[key]), []] });
}

// ---------- services ----------
const checkLevel = (c) => (!c.known || resting(c) ? 'off' : c.up ? 'ok' : 'crit');
function dayline(c, n) {
  const today = Math.floor(state.now / 864e5), by = {};
  for (const d of c.days) by[d.t] = d;
  const out = [];
  for (let t = today - n + 1; t <= today; t++) {
    const d = by[t], all = d ? d.up + d.down : 0, u = all ? d.up / all : 0;
    out.push(tipped(el('i', { class: !all ? 'off' : u >= 0.9995 ? 'ok' : u >= 0.95 ? 'warn' : 'crit' }), () => {
      const from = t * 864e5, down = d ? d.down * 1000 : 0;
      const hits = down ? state.events.filter((e) => { const h = e.times[c.name]; return h && h[0] < from + 864e5 && (h[1] || state.now) >= from; }) : [];
      return [`${dayName(t)} · ${!all ? 'No data' : !down ? 'No outages' : `${c.optional ? 'Off' : 'Down'} for ${span(down)}`}`,
        ...hits.map((e) => [times(...e.times[c.name], t), e.why && e.why[c.name]].filter(Boolean).join('  '))];
    }));
  }
  return el('span', { class: 'days', 'aria-hidden': 'true' }, out);
}

// endings finds what several names of a group end with, such as .example.com:
// it is shown quietly, so that the part that differs is read first.
function endings(list) {
  const n = {};
  for (const c of list) { const i = c.name.indexOf('.'); if (i > 0) n[c.name.slice(i)] = (n[c.name.slice(i)] || 0) + 1; }
  return (name) => { const i = name.indexOf('.'); return i > 0 && n[name.slice(i)] >= 3 ? [name.slice(0, i), el('span', {}, name.slice(i))] : [name]; };
}

function tile(c, named) {
  const more = !c.known ? 'Not known yet' : resting(c) ? `Off for ${span(state.now - c.since)}` : !c.up ? `${c.error || 'down'} · ${span(state.now - c.since)}`
    : [c.uptime30 < 0 ? '' : share(c.uptime30), c.kind === 'push' ? `reported ${ago(c.last)}` : c.ms ? (c.ms < 1 ? '< 1 ms' : `${digits(c.ms, 0)} ms`) : ''].filter(Boolean).join(' · ');
  return el('button', { class: 'card tile', 'data-key': `check/${c.name}`, on: { click: () => openCheck(c.name) } },
    el('span', { class: `dot ${checkLevel(c)}`, role: 'img', 'aria-label': c.known ? (c.up ? 'Up' : resting(c) ? 'Off' : 'Down') : 'Not known yet' }),
    el('div', { css: { 'min-width': '0' } }, el('div', { class: 'name' }, named(c.name)), el('div', { class: `muted num ${checkLevel(c) === 'crit' ? 'bad' : ''}` }, more)),
    dayline(c, 14));
}

function groups() {
  const by = new Map();
  for (const c of [...services(), ...state.checks.filter((x) => x.kind === 'host' && resting(x))]) { // a machine that is off needs no card
    const g = c.group || 'Services';
    if (!by.has(g)) by.set(g, []);
    by.get(g).push(c);
  }
  return [...by].map(([g, list]) => {
    const up = list.filter((c) => c.up || resting(c)).length, named = endings(list);
    return el('section', {},
      el('h2', {}, g, el('small', { class: 'num' }, up === list.length ? `${up}` : `${up} of ${list.length} up`)),
      el('div', { class: 'tiles' }, list.map((c) => tile(c, named))));
  });
}

function overview() {
  const [first, ...rest] = state.hosts.filter((h) => h.up && h.now || !h.optional), net = internet();
  const cards = [first && machine(first), net].filter(Boolean);
  return [hero(), trouble(), cards.length ? el('div', { class: `top ${cards.length > 1 ? 'two' : ''}` }, cards) : null,
    rest.length ? el('div', { class: 'top even' }, rest.map(machine)) : null, ...groups()];
}

// ---------- containers ----------
const COLUMNS = { name: 'Name', cpu: 'Processor', mem: 'Memory' };
function containers() {
  const out = [];
  for (const h of state.hosts.filter((x) => x.docker)) {
    const list = [...(h.containers || [])];
    list.sort((a, b) => (sort.by === 'name' ? a.name.localeCompare(b.name) : a[sort.by] - b[sort.by] || b.name.localeCompare(a.name)) * (sort.down ? -1 : 1));
    const total = h.now ? h.now.memTotal : 0, on = list.filter((c) => c.state === 'running');
    const most = { cpu: Math.max(1, ...on.map((c) => c.cpu)), mem: Math.max(1, ...on.map((c) => c.mem)) };
    const head = (k) => el('button', { class: k === 'name' ? '' : 'right', 'data-key': `sort/${h.name}/${k}`, 'aria-sort': sort.by === k ? (sort.down ? 'descending' : 'ascending') : null,
      on: { click: () => { sort = { by: k, down: sort.by === k ? !sort.down : k !== 'name' }; try { localStorage.setItem('steady-sort', JSON.stringify(sort)); } catch { /* private */ } render(); } } }, COLUMNS[k], sort.by === k ? (sort.down ? ' ↓' : ' ↑') : '');
    const use = (k, v, text, title) => el('span', { class: 'use', title }, el('span', { class: 'track' }, el('i', { css: { width: `${100 * v / most[k]}%` } })), el('span', { class: 'right num' }, text));
    const sum = (k) => on.reduce((a, c) => a + c[k], 0);
    out.push(el('section', {},
      el('h2', {}, state.hosts.length > 1 ? h.name : 'Containers', el('small', { class: `num ${h.dockerUp ? '' : 'bad'}` }, h.dockerUp
        ? `${on.length} running${list.length > on.length ? `, ${list.length - on.length} stopped` : ''} · ${joined(pct(sum('cpu')))} of the processor · ${joined(bytes(sum('mem')))} of memory` : 'Docker does not answer')),
      list.length ? el('div', { class: 'card list' },
        el('div', { class: 'row ct head' }, el('span'), head('name'), head('cpu'), head('mem'), el('span', { class: 'since right' }, 'State')),
        list.map((c) => {
          const run = c.state === 'running', bad = c.health === 'unhealthy' || c.state === 'restarting' || c.state === 'dead';
          return el('button', { class: 'row ct', 'data-key': `ct/${h.name}/${c.name}`, on: { click: () => openContainer(h.name, c.name) } },
            el('span', { class: `dot ${bad ? 'crit' : run ? 'ok' : 'off'}`, role: 'img', 'aria-label': c.health || c.state }),
            el('span', { class: 'name' }, c.name),
            run && c.known ? use('cpu', c.cpu, joined(pct(c.cpu))) : el('span'),
            run ? use('mem', c.mem, joined(bytes(c.mem)), total ? `${digits(100 * c.mem / total, 1)}% of the memory` : null) : el('span'),
            el('span', { class: `since right ${bad ? 'bad' : 'muted'}` }, bad ? c.health || c.state : c.since.replace(/^Exited \(\d+\) /, 'Stopped ')));
        })) : null));
  }
  return out.length ? out : [el('p', { class: 'empty' }, 'No machine has docker in the config.')];
}

// ---------- the guests of Proxmox ----------
const guestCheck = (p, g) => state.checks.find((c) => c.kind === 'guest' && c.target === `${p.name}/${g.id}`);
const guestLevel = (p, g) => { const c = guestCheck(p, g); return !p.up ? 'off' : g.state === 'running' ? 'ok' : c && c.known && !c.up && !c.optional ? 'crit' : 'off'; };
const STATES = { running: 'Running', stopped: 'Stopped', unknown: 'Not known' };

// guestsOf: while Proxmox is silent its last numbers are not those of now.
const guestsOf = (p) => (p.up ? p.guests : p.guests.map((g) => ({ ...g, state: 'unknown', boot: 0 })));

function machines() {
  return (state.proxmox || []).map((p) => {
    const guests = guestsOf(p), n = (s) => guests.filter((g) => g.state === s).length;
    const sum = [`${n('running')} running`, n('stopped') && `${n('stopped')} stopped`, n('unknown') && `${n('unknown')} not known`].filter(Boolean).join(', ');
    const use = (part, text, title) => el('span', { class: 'use', title }, el('span', { class: 'track' }, el('i', { css: { width: `${Math.min(100, part)}%` } })), el('span', { class: 'right num' }, text));
    return el('section', {},
      el('h2', {}, p.name, el('small', { class: `num ${p.up ? '' : 'bad'}` }, p.up ? sum : p.error || 'Does not answer')),
      guests.length ? el('div', { class: 'card list' },
        el('div', { class: 'row ct vm head' }, el('span'), el('span', {}, 'Name'), el('span', { class: 'right' }, 'Processor'), el('span', { class: 'right' }, 'Memory'), el('span', { class: 'right backup' }, 'Backup'), el('span', { class: 'right since' }, 'State')),
        guests.map((g) => {
          const run = g.state === 'running', l = guestLevel(p, g), b = g.backup;
          return el('button', { class: 'row ct vm', 'data-key': `guest/${p.name}/${g.id}`, on: { click: () => openGuest(p.name, g.id) } },
            el('span', { class: `dot ${l}`, role: 'img', 'aria-label': STATES[g.state] || g.state }),
            el('span', { class: 'name' }, g.name),
            run ? use(g.cpu, joined(pct(g.cpu))) : el('span'),
            run ? use(100 * g.mem / g.memTotal, joined(bytes(g.mem)), `of ${joined(bytes(g.memTotal))}`) : el('span'),
            el('span', { class: `right backup ${b && !b.ok ? 'bad' : 'muted'}` }, !b ? '–' : b.ok ? ago(b.at) : 'Failed'),
            el('span', { class: `right since ${l === 'crit' ? 'bad' : 'muted'}` }, run && g.boot ? `Up ${span(state.now - g.boot * 1000).replace(/ \d+ (min|h)$/, '')}` : STATES[g.state] || g.state));
        })) : p.up ? el('p', { class: 'empty' }, 'No machines yet.') : null);
  });
}

function openGuest(server, id) {
  const p = (state.proxmox || []).find((x) => x.name === server), g = p && guestsOf(p).find((x) => x.id === id);
  if (!g) return false;
  const c = guestCheck(p, g), b = g.backup, several = new Set(p.guests.map((x) => x.node)).size > 1;
  let what = 'cpu';
  const show = () => open({ title: g.name, level: guestLevel(p, g), unit: what === 'cpu' ? pct : bytes, max: what === 'cpu' ? 100 : g.memTotal, main: what === 'cpu' ? 'Processor' : 'Memory', second: 'Peaks', peaks: true,
    before: el('div', { class: 'segments', role: 'group', 'aria-label': 'Shown' }, [['cpu', 'Processor'], ['mem', 'Memory']].map(([k, n]) =>
      el('button', { 'aria-pressed': String(k === what), on: { click: () => { what = k; show(); } } }, n))),
    load: async (r) => { const l = (await get(`api/history?${q({ proxmox: server, guest: id, keys: what, range: r, n: width() })}`))[what]; return [line(l), line(l, 'm')]; },
    after: c ? el('div', { class: 'card quarter' }, el('div', { class: 'pair muted' }, el('span', {}, 'Uptime'), el('span', {}, '90 days')), dayline(c, 90)) : null,
    facts: [
      fact('State', `${STATES[g.state] || g.state}${g.boot ? ` since ${when(g.boot * 1000)}` : c && c.known && !c.up ? ` since ${when(c.since)}` : ''}`),
      fact(g.kind === 'VM' ? 'Virtual machine' : 'Container', `${id}${several ? ` on ${g.node}` : ''}`),
      fact('Memory', joined(bytes(g.memTotal))),
      g.diskTotal ? fact('Disk', g.disk && g.state === 'running' ? `${joined(bytes(g.disk))} of ${joined(bytes(g.diskTotal))}` : joined(bytes(g.diskTotal))) : null,
      fact('Last backup', !b ? 'None known' : b.ok ? when(b.at) : `Failed ${when(b.at)}${b.error ? ` (${b.error})` : ''}`),
    ].filter(Boolean) });
  show();
  return true;
}

// ---------- history ----------
function historyPage() {
  if (!state.events.length) return [el('p', { class: 'empty' }, 'No outages yet.')];
  const o = outages(30), stat = (n, v) => el('div', { class: 'card stat' }, el('div', { class: 'muted' }, n), el('div', { class: 'value' }, v));
  const months = new Map();
  for (const e of state.events) {
    const m = new Date(e.start).toLocaleDateString('en', { month: 'long', year: 'numeric' });
    if (!months.has(m)) months.set(m, []);
    months.get(m).push(e);
  }
  return [el('section', {}, el('h2', {}, 'Last 30 days'), el('div', { class: 'stats' },
    stat('Outages', `${o.list.length}`), stat('In all', o.list.length ? span(o.total) : '–'), stat('Longest', o.list.length ? span(o.longest) : '–'))),
  ...[...months].map(([m, list]) => el('section', {}, el('h2', {}, m), el('div', { class: 'card list' }, list.map((e) => el('div', { class: 'row event' },
    el('span', { class: `dot ${e.end ? 'off' : 'crit'}` }),
    e.services.length > 4 ? el('details', {}, el('summary', { class: 'name' }, `${e.services.length} services`), el('div', { class: 'muted' }, e.services.join(', '))) : el('div', {}, el('div', { class: 'name' }, e.services.join(', ')), e.why && e.services.length === 1 ? el('div', { class: 'muted' }, e.why[e.services[0]]) : null),
    el('div', { class: 'right num' }, el('div', { class: e.end ? '' : 'bad' }, e.end ? span(e.end - e.start) : 'still down'), el('div', { class: 'muted' }, when(e.start))))))))];
}

// ---------- page ----------
const VIEWS = { overview, machines, containers, history: historyPage };
function view() { const v = location.hash.slice(1); return Object.hasOwn(VIEWS, v) && (v !== 'machines' || !state || state.proxmox) ? v : 'overview'; }

let pressed = false; // between the two halves of a click its element must stay
for (const [n, v] of [['pointerdown', true], ['pointerup', false], ['pointercancel', false]]) addEventListener(n, () => { pressed = v; }, true);

function render(force) {
  for (const a of document.querySelectorAll('nav a')) {
    if (a.hash === `#${view()}`) a.setAttribute('aria-current', 'page'); else a.removeAttribute('aria-current');
  }
  if (!state) { if (failed > 2) $('main').replaceChildren(el('p', { class: 'empty' }, 'Steady does not answer')); return; }
  $('nav-machines').hidden = !state.proxmox;
  const bad = problems().length;
  document.title = bad ? `(${bad}) Steady` : 'Steady';
  if (force !== true && (pressed || document.querySelector('main details[open]'))) return; // somebody is reading or clicking
  const key = document.activeElement && document.activeElement.dataset.key;
  gradients = 0;
  $('main').replaceChildren(...VIEWS[view()]().filter(Boolean));
  if (key) { const f = document.querySelector(`[data-key="${CSS.escape(key)}"]`); if (f) f.focus({ preventScroll: true }); }
  tip();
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
  const W = Math.max(280, box.clientWidth), H = 230, R = 64, B = 24, T = 8;
  const values = [...main, ...second].map((p) => p[1]).filter((v) => v != null);
  const top = o.max || nice(Math.max(...values, o.floor || 1) * 1.05, o.unit);
  const x = (t) => (W - R) * (t - from) / (to - from), y = (v) => T + (H - B - T) * (1 - Math.min(v, top) / top);
  const s = el('svg', { viewBox: `0 0 ${W} ${H}`, role: 'img', tabindex: 0, 'aria-label': `${o.title}: arrow keys read the values` });
  for (const f of [0, 0.5, 1]) {
    s.append(el('line', { class: 'grid', x1: 0, x2: W - R, y1: y(top * f), y2: y(top * f) }),
      el('text', { x: W - R + 10, y: y(top * f) + 4 }, f === 0 ? '0' : joined(o.unit(top * f))));
  }
  const days = to - from > 2 * 864e5;
  for (let i = 0; i < 4; i++) {
    const t = from + (to - from) * i / 4, d = new Date(t);
    s.append(el('text', { x: x(t), y: H - 3 }, days ? d.toLocaleDateString('en', { day: 'numeric', month: 'short' })
      : d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: to - from < 6e5 ? '2-digit' : undefined, hour12: false })));
  }
  for (const [cls, v] of o.limit ? [['warn', o.limit.high], ['crit', o.limit.crit]] : []) {
    if (v < top) s.append(el('line', { class: `limit ${cls}`, x1: 0, x2: W - R, y1: y(v), y2: y(v) }));
  }
  const p = paint(o.limit, top, y(0), y(top));
  if (p.def) s.append(p.def);
  s.append(el('path', { class: 'second', d: path(second, x, y) }), el('path', { d: path(main, x, y, y(0)), fill: p.color, opacity: 0.12 }),
    el('path', { class: 'main', d: path(main, x, y), stroke: p.color }));
  const known = main.filter((m) => m[1] != null);
  if (o.sparse) { // few results: each is seen as a dot, also one alone
    for (const [i, m] of main.entries()) {
      const alone = (main[i - 1] || [])[1] == null && (main[i + 1] || [])[1] == null;
      if (m[1] != null && (alone || known.length <= 60)) s.append(el('circle', { class: 'point', cx: x(m[0]), cy: y(m[1]), r: 4 }));
    }
  }
  if (!values.length) s.append(el('text', { x: (W - R) / 2, y: H / 2, 'text-anchor': 'middle' }, 'No data yet'));
  const cross = el('line', { class: 'cross', y1: T, y2: y(0), visibility: 'hidden' }), dot = el('circle', { class: 'point', r: 5, visibility: 'hidden' });
  s.append(cross, dot);
  const focused = box.contains(document.activeElement);
  box.replaceChildren(s);
  const mine = sheet;
  const now = () => {
    const [v, label] = (o.latest && o.latest()) || [known.length ? known[known.length - 1][1] : null, 'Now'];
    head(o, v, label);
    for (const e of [cross, dot]) e.setAttribute('visibility', 'hidden');
  };
  const show = (m) => {
    cross.setAttribute('x1', x(m[0])); cross.setAttribute('x2', x(m[0]));
    dot.setAttribute('cx', x(m[0])); dot.setAttribute('cy', y(m[1]));
    for (const e of [cross, dot]) e.setAttribute('visibility', 'visible');
    const other = o.second && second.find((k) => k[0] === m[0]);
    head(o, m[1], (days ? when(m[0]) : new Date(m[0]).toLocaleTimeString([], { hour12: false })) + (other && other[1] != null ? ` · ${o.second.toLowerCase()} ${joined(o.unit(other[1]))}` : ''));
  };
  const near = (t) => known.reduce((b, m) => (!b || Math.abs(m[0] - t) < Math.abs(b[0] - t) ? m : b), null);
  const move = (e) => {
    const r = s.getBoundingClientRect(), m = near(from + (e.clientX - r.left) * (W / r.width) / (W - R) * (to - from));
    if (m) { mine.hover = e; mine.at = null; show(m); }
  };
  s.addEventListener('pointermove', move);
  s.addEventListener('pointerleave', () => { mine.hover = null; now(); });
  s.addEventListener('blur', () => { if (s.isConnected) { mine.at = null; now(); } });
  s.addEventListener('keydown', (e) => {
    const step = { ArrowLeft: -1, ArrowRight: 1 }[e.key];
    if (!step || !known.length) return;
    e.preventDefault();
    const i = mine.at == null ? known.length - 1 : known.indexOf(near(mine.at)) + step;
    const m = known[Math.max(0, Math.min(known.length - 1, i))];
    mine.at = m[0];
    show(m);
  });
  if (focused) s.focus({ preventScroll: true });
  if (mine.hover) move(mine.hover); else if (mine.at != null && known.length) show(near(mine.at)); else now();
  const sum = known.reduce((a, m) => a + m[1], 0);
  const all = [...known, ...(o.peaks ? second.filter((m) => m[1] != null) : [])].map((m) => m[1]);
  $('stats').replaceChildren(...[['Average', sum / known.length], ['Lowest', Math.min(...known.map((m) => m[1]))], ['Highest', Math.max(...all)]]
    .map(([n, v]) => fig(n, known.length ? joined(o.unit(v)) : '–')));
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
const fig = (n, v) => el('div', {}, el('span', { class: 'muted' }, n), el('b', { class: 'num' }, v));
const fact = (n, v) => el('div', { class: 'fact' }, el('span', {}, n), el('span', { class: 'num' }, v));
const X = () => el('svg', { viewBox: '0 0 12 12' }, el('path', { d: 'M1 1l10 10M11 1L1 11' }));

function legend(o) {
  const key = (color, text) => el('span', {}, el('i', { css: { background: color } }), text);
  const two = o.second && (range !== 'live' || !o.peaks);
  return [two ? key('var(--data)', o.main) : null, two ? key(o.peaks ? 'var(--peak)' : 'var(--data-2)', o.second) : null,
    ...(o.limit ? [key('var(--warn)', `from ${joined(o.unit(o.limit.high))}`), key('var(--crit)', `from ${joined(o.unit(o.limit.crit))}`)] : [])].filter(Boolean);
}

function open(o) {
  sheet = { o, hover: null, at: null };
  if (!o.live && range === 'live') range = '1h';
  const list = Object.keys(RANGES).filter((r) => (r !== 'live' || o.live) && (r !== '1h' || !o.sparse));
  const d = $('dialog'), held = d.open && document.activeElement && document.activeElement.dataset.range;
  document.body.append($('tip'));
  if (pointer && pointer.touch) pointer = null; // the finger is gone: it did not mean what comes under it now
  d.replaceChildren(el('div', { class: 'sheet' },
    el('div', { class: 'sheet-head' }, o.level ? el('span', { class: `dot ${o.level}` }) : null, el('h2', { id: 'dialog-title', tabindex: -1, autofocus: true }, o.title), o.button || null,
      el('button', { class: 'close', 'aria-label': 'Close', on: { click: () => d.close() } }, X())),
    o.before || null,
    o.load ? [
      el('div', { class: 'segments', role: 'group', 'aria-label': 'Range' }, list.map((r) => el('button', { 'aria-pressed': String(r === range), 'data-range': r, on: { click: () => { range = r; open(o); } } }, RANGES[r][0]))),
      el('div', { class: 'card graph' },
        el('div', { class: 'graph-top' }, el('div', {}, el('div', { class: 'muted num', id: 'now-label' }, 'Now'), el('div', { class: 'value', id: 'now' }, '–')), el('div', { class: 'keys' }, legend(o))),
        el('div', { class: 'plot', id: 'plot', css: { '--second': o.peaks ? 'var(--peak)' : 'var(--data-2)' } })),
      el('div', { class: 'card trio', id: 'stats' }),
    ] : null,
    o.after || null,
    o.facts && o.facts.length ? el('div', { class: 'card facts' }, o.facts) : null));
  if (!d.open) d.showModal();
  if (held) d.querySelector(`[data-range="${held}"]`)?.focus();
  if (o.load) refresh(sheet);
  tip();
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
$('dialog').addEventListener('close', () => { sheet = null; pointer = null; tip(); });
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
  open({ title: mountName(d.mount), unit: pct, max: 100, limit: state.limits.disk, main: 'In use',
    load: async (r) => [line((await get(`api/history?${q({ host, keys: `disk.${d.mount}`, range: r, n: width() })}`))[`disk.${d.mount}`]), []],
    facts: [fact('Path', d.mount), fact('Free', `${joined(bytes(d.size - d.used))} of ${joined(bytes(d.size))}`)] });
}
function openContainer(host, name) {
  const c = state.hosts.find((h) => h.name === host).containers.find((x) => x.name === name);
  let what = 'cpu';
  const show = () => open({ title: name, unit: what === 'cpu' ? pct : bytes, floor: what === 'cpu' ? 1 : 1024 ** 2, main: what === 'cpu' ? 'Processor' : 'Memory', second: 'Peaks', peaks: true,
    before: el('div', { class: 'segments', role: 'group', 'aria-label': 'Shown' }, [['cpu', 'Processor'], ['mem', 'Memory']].map(([k, n]) =>
      el('button', { 'aria-pressed': String(k === what), on: { click: () => { what = k; show(); } } }, n))),
    load: async (r) => { const k = `ct.${name}.${what}`, l = (await get(`api/history?${q({ host, keys: k, range: r, n: width() })}`))[k]; return [line(l), line(l, 'm')]; },
    facts: [fact('State', c.health && c.state === 'running' ? c.health : c.state), fact('Since', c.since), fact('Image', c.image)] });
  show();
}
function openCheck(name) {
  const c = state.checks.find((x) => x.name === name);
  if (c.kind === 'guest') { const i = c.target.lastIndexOf('/'); if (openGuest(c.target.slice(0, i), Number(c.target.slice(i + 1)))) return; }
  const timed = ['http', 'tcp', 'dns', 'ping'].includes(c.kind);
  const today = Math.floor(state.now / 864e5);
  const over = (n) => { let up = 0, all = 0; for (const d of c.days) if (d.t > today - n) { up += d.up; all += d.up + d.down; } return share(all ? up / all : -1); };
  const past = state.events.filter((e) => e.services.includes(name)).slice(0, 5);
  open({ title: name, level: checkLevel(c), unit: (v) => [digits(v, v < 10 ? 1 : 0), 'ms'], floor: 10, main: 'Response time', second: 'Peaks', peaks: true,
    button: el('button', { class: 'button', on: { click: async (e) => {
      const b = e.currentTarget;
      b.disabled = true; b.textContent = 'Checking…';
      try { await fetch(`api/check?${q({ name })}`, { method: 'POST', headers: { 'X-Steady': '1' } }); await new Promise((r) => setTimeout(r, 2500)); state = await get('api/state'); } catch { /* poll tells */ }
      if (b.isConnected && $('dialog').open) { render(); openCheck(name); }
    } } }, 'Check now'),
    load: timed ? async (r) => { const l = (await get(`api/history?${q({ check: name, range: r, n: width() })}`)).ms; return [line(l), line(l, 'm')]; } : null,
    after: [el('div', { class: 'card quarter' }, el('div', { class: 'pair muted' }, el('span', {}, 'Uptime'), el('span', {}, '90 days')), dayline(c, 90)),
      el('div', { class: 'card trio' }, fig('24 hours', share(c.uptime1)), fig('7 days', over(7)), fig('30 days', share(c.uptime30)), fig('90 days', over(90)))],
    facts: [
      fact('State', !c.known ? 'Not known yet' : `${c.up ? 'Up' : resting(c) ? 'Off' : c.error ? `Down (${c.error})` : 'Down'} since ${when(c.since)}`),
      c.url ? fact('Address', el('a', { href: c.url, target: '_blank', rel: 'noreferrer' }, c.url)) : c.target ? fact('Address', c.target) : null,
      c.cert != null ? fact('Certificate', `${some(c.cert, 'day')} left`) : null,
      c.kind === 'push' && c.last ? fact('Last report', when(c.last)) : null,
      ...past.map((e, i) => fact(i ? '' : 'Outages', `${when(e.start)} · ${e.end ? span(e.end - e.start) : 'still down'}`)),
    ].filter(Boolean) });
}

addEventListener('hashchange', () => { render(true); scrollTo(0, 0); });
document.addEventListener('visibilitychange', async () => { if (!document.hidden) { try { state = await get('api/state'); failed = 0; } catch { /* poll goes on */ } render(); } });
render();
poll();
pollSparks();
