// SXIII Service Map — public frontend.
// Single EventSource with exponential reconnect, tabs via location.hash,
// #k=<token> admin bootstrap, layout persistence, details panel.

import { MapView } from './map.js';
import { TableView } from './table.js';

const STATUS_NAMES = ['unknown', 'up', 'degraded', 'down', 'paused', 'discovered'];
const HISTORY_LEN = 60;

const state = {
  root: null,
  nodes: [],
  byId: new Map(),
  statuses: new Map(), // id -> {status, ms, lastCheck}
  history: new Map(),  // id -> {buf: Float32Array(60), idx, count}
  pings: new Map(),    // id -> last 5 pings [{status, ms, t}], newest first
  admin: false,
};

let adminModule = null;
let es = null;
let backoff = 1000;
let lastEventId = null;

const $ = sel => document.querySelector(sel);

// ---------- SSE ----------

function connect() {
  if (es) { es.close(); es = null; }
  es = new EventSource('/api/v1/stream');
  es.onopen = () => {
    backoff = 1000;
    $('#conn').className = 'conn ok';
  };
  es.addEventListener('snapshot', e => {
    lastEventId = e.lastEventId;
    applyTopology(JSON.parse(e.data));
  });
  es.addEventListener('delta', e => {
    lastEventId = e.lastEventId;
    applyDelta(JSON.parse(e.data));
  });
  es.onerror = () => {
    $('#conn').className = 'conn bad';
    es.close();
    es = null;
    // Exponential reconnect 1..30 s; server sends a fresh snapshot on
    // reconnect when the gap is too large.
    setTimeout(connect, backoff);
    backoff = Math.min(30000, backoff * 2);
  };
}

function applyTopology(topo) {
  state.root = topo.root;
  state.nodes = topo.nodes || [];
  state.byId = new Map(state.nodes.map(n => [n.id, n]));
  // Seed statuses from the topology itself so lamps/details are correct
  // immediately (SSE deltas only carry CHANGES, not the initial state).
  for (const n of state.nodes) {
    if (typeof n.status === 'number') {
      state.statuses.set(n.id, { status: n.status, ms: n.ms ?? -1, lastCheck: n.last_check || 0 });
    }
  }
  $('#root-name').textContent = topo.root.name || 'Service Map';
  fillGroups();
  applyViewFilter(true);
  pushStatuses();
}

// ---------- global status filter (applies to Map AND Table) ----------

let statusFilter = '1'; // default: only green (Up) hosts
let lastVisKey = '';

function statusOf(n) {
  const st = state.statuses.get(n.id);
  return st ? st.status : (n.status || 0);
}

function passFilter(n) {
  if (!statusFilter) return true; // 'All statuses'
  return statusOf(n) === Number(statusFilter);
}

/**
 * Push the filtered node set into both views. Group cards (Coolify / Xen)
 * are STRUCTURAL: they always stay, so the requested layouts (tree blocks,
 * circles, yin-yang fans) survive at any filter level — only the leaf
 * services are filtered in and out.
 */
function applyViewFilter(force) {
  const root = state.root;
  if (!root) return;
  const view = state.nodes.filter(n =>
    String(n.id).startsWith('group:') || passFilter(n));
  lastVisKey = view.map(n => n.id).join(',');
  map.setTopology(root, view);
  table.setTopology(root, view);
}

function applyDelta(delta) {
  for (const [id, v] of Object.entries(delta.n || {})) {
    const [status, ms] = v;
    state.statuses.set(id, { status, ms, lastCheck: delta.t });
    pushHistory(id, ms);
    pushPing(id, status, ms, delta.t);
  }
  map.setStatuses(statusesForMap());
  table.updateStatuses(state.statuses);
  table.rememberStatuses(state.statuses);
  table.applyFilter();
  // Re-filter views when a status change flips a node in/out of the filter.
  const key = state.nodes
    .filter(n => String(n.id).startsWith('group:') || passFilter(n))
    .map(n => n.id).join(',');
  if (key !== lastVisKey) applyViewFilter();
  if (selected) renderDetails(selected);
}

function statusesForMap() {
  const m = new Map();
  for (const [id, st] of state.statuses) m.set(id, st);
  return m;
}

function pushHistory(id, ms) {
  let h = state.history.get(id);
  if (!h) {
    h = { buf: new Float32Array(HISTORY_LEN), idx: 0, count: 0 };
    state.history.set(id, h);
  }
  h.buf[h.idx] = ms >= 0 ? ms : NaN;
  h.idx = (h.idx + 1) % HISTORY_LEN;
  if (h.count < HISTORY_LEN) h.count++;
}

function pushPing(id, status, ms, t) {
  let pings = state.pings.get(id);
  if (!pings) {
    pings = [];
    state.pings.set(id, pings);
  }
  pings.unshift({ status, ms, t });
  if (pings.length > 5) pings.length = 5;
}

function pushStatuses() {
  map.setStatuses(statusesForMap());
  table.updateStatuses(state.statuses);
  table.rememberStatuses(state.statuses);
}

// ---------- views ----------

const map = new MapView($('#map-canvas'), {
  layoutKey: 'svcmap:v17:public:layout',
  // Ignore node clicks for a moment right after closing the panel: a stray
  // pointerup landing on a card underneath the (just closed) panel must not
  // instantly reopen it.
  onNodeClick: id => {
    if (Date.now() - lastDetailsClose < 300) return;
    openDetails(id);
  },
  onBackgroundClick: () => { if (selected) closeDetails(); },
});

const table = new TableView($('#table-wrap'), {
  onNodeClick: id => {
    if (Date.now() - lastDetailsClose < 300) return;
    openDetails(id);
  },
});

$('#reset-layout').addEventListener('click', () => map.resetLayout());

// Restore the last layout mode so a page Refresh keeps the current view.
try {
  const savedMode = localStorage.getItem('svcmap:mode');
  if (savedMode && savedMode !== map.mode) {
    map.mode = savedMode;
    for (const b of document.querySelectorAll('#layout-modes [data-mode]')) {
      b.classList.toggle('active', b.dataset.mode === savedMode);
    }
  }
} catch { /* private mode etc. */ }

// Layout mode buttons: tree / circles / yin-yang. The active mode's button
// stays "pressed" (.active). Each mode keeps its own saved positions.
for (const btn of document.querySelectorAll('#layout-modes [data-mode]')) {
  btn.addEventListener('click', () => {
    const mode = btn.dataset.mode;
    if (mode === map.mode) return;
    map.setMode(mode);
    try { localStorage.setItem('svcmap:mode', mode); } catch { /* ignore */ }
    for (const b of document.querySelectorAll('#layout-modes [data-mode]')) {
      b.classList.toggle('active', b === btn);
    }
  });
}

// Force refresh: revalidate every static asset through the network
// (cache: 'reload' bypasses the browser cache), then reload the page.
$('#force-refresh').addEventListener('click', async () => {
  const btn = $('#force-refresh');
  btn.disabled = true;
  for (const u of ['/style.css', '/app.js', '/map.js', '/table.js', '/admin.js', '/admin.css']) {
    try { await fetch(u, { cache: 'reload' }); } catch { /* offline: just reload */ }
  }
  location.reload();
});

const VIEWS = ['map', 'table', 'tools', 'settings'];

function switchView(name) {
  if (!VIEWS.includes(name)) name = 'map';
  if ((name === 'tools' || name === 'settings') && !state.admin) name = 'map';
  for (const v of VIEWS) {
    const el = $('#view-' + v);
    if (el) el.hidden = v !== name;
  }
  for (const btn of document.querySelectorAll('.tab')) {
    btn.classList.toggle('active', btn.dataset.tab === name);
  }
  if (location.hash !== '#' + name) {
    suppressHash = true;
    location.hash = '#' + name;
  }
  if (name === 'map') { map.resize(); map.markDirty(); }
}

let suppressHash = false;
addEventListener('hashchange', () => {
  if (suppressHash) { suppressHash = false; return; }
  const h = location.hash.slice(1);
  if (h.startsWith('k=')) {
    // Token appended to the URL after page load (e.g. pasted into the
    // address bar): handle it the same way as at boot, then clean up.
    const token = h.slice(2);
    history.replaceState(null, '', location.pathname + location.search);
    if (token && !state.admin) {
      tryAdminToken(token).then(ok => { if (!ok) switchView('map'); });
    }
    return;
  }
  switchView(h || 'map');
});

for (const btn of document.querySelectorAll('.tab')) {
  btn.addEventListener('click', () => switchView(btn.dataset.tab));
}

// ---------- filters ----------

function fillGroups() {
  const sel = $('#filter-group');
  const groups = [...new Set(state.nodes.map(n => n.group).filter(Boolean))].sort();
  sel.textContent = '';
  const all = document.createElement('option');
  all.value = '';
  all.textContent = 'All groups';
  sel.appendChild(all);
  for (const g of groups) {
    const o = document.createElement('option');
    o.value = g;
    o.textContent = g;
    sel.appendChild(o);
  }
}

$('#search').addEventListener('input', e => table.setFilter({ search: e.target.value }));
$('#filter-group').addEventListener('change', e => table.setFilter({ group: e.target.value }));
// Restore the last status filter across Refresh/reload.
try {
  const savedFilter = localStorage.getItem('svcmap:statusFilter');
  if (savedFilter !== null) {
    statusFilter = savedFilter;
    const sel = $('#status-filter');
    if (sel) sel.value = savedFilter;
  }
} catch { /* ignore */ }
$('#status-filter').addEventListener('change', e => {
  statusFilter = e.target.value;
  try { localStorage.setItem('svcmap:statusFilter', statusFilter); } catch { /* ignore */ }
  lastVisKey = ''; // force re-apply
  applyViewFilter();
});

// Repoll: ask the server to re-check every host right now (admin only).
$('#repoll').addEventListener('click', async () => {
  const btn = $('#repoll');
  btn.disabled = true;
  try { await fetch('/api/v1/repoll', { method: 'POST' }); } catch { /* offline */ }
  setTimeout(() => { btn.disabled = false; }, 5000);
});

// ---------- details panel ----------

let selected = null;

function openDetails(id) {
  selected = id;
  map.setSelected(id);
  renderDetails(id);
  $('#details').hidden = false;
}

let lastDetailsClose = 0;

function closeDetails() {
  selected = null;
  lastDetailsClose = Date.now();
  const d = $('#details');
  if (d) d.hidden = true;
  map.setSelected(null);
}

// Delegated listener: works even if the panel is re-rendered, and catches
// clicks that land on the × via bubbling from any inner node.
document.addEventListener('click', e => {
  if (e.target && e.target.closest && e.target.closest('#details-close')) {
    e.stopPropagation();
    closeDetails();
  }
});
// Escape also closes the details cloud.
document.addEventListener('keydown', e => {
  if (e.key === 'Escape' && selected) closeDetails();
});

function renderDetails(id) {
  let n = state.byId.get(id);
  if (!n && state.root && id === state.root.id) {
    n = { id, name: state.root.name }; // root node: still show something
  }
  if (!n) return;
  $('#details-name').textContent = n.name || id;
  const st = state.statuses.get(id) || { status: 0, ms: -1 };
  const name = STATUS_NAMES[st.status] || 'unknown';
  const p = $('#details-status');
  p.textContent = '';
  const dot = document.createElement('span');
  dot.className = 'status-dot st-' + name;
  p.appendChild(dot);
  p.appendChild(document.createTextNode(name + (st.ms >= 0 ? ' · ' + st.ms + ' ms' : '')));

  const meta = [];
  if (n.group) meta.push('group: ' + n.group);
  if (n.tags && n.tags.length) meta.push('tags: ' + n.tags.join(', '));
  $('#details-meta').textContent = meta.join(' · ');

  // Hide the latency chart entirely when there is no history yet — an empty
  // 60px canvas reads as dead space inside the panel.
  const hasHistory = (state.history.get(id)?.count || 0) > 0;
  $('#details-chart').hidden = !hasHistory;
  if (hasHistory) drawChart(id);
  renderPings(id);

  const ep = $('#details-endpoints');
  if (state.admin) {
    const lines = [];
    if (n.external_url) lines.push('external: ' + n.external_url.replace(/^(https?:\/\/[^/:]+):\d+(\/|$)/i, '$1$2'));
    if (n.internal_address) lines.push('internal: ' + n.internal_address);
    if (n.interval) lines.push('interval: ' + n.interval);
    ep.textContent = lines.join('\n');
    ep.hidden = lines.length === 0;
    ep.style.whiteSpace = 'pre-line';
  } else {
    ep.hidden = true;
  }
}

function renderPings(id) {
  let list = $('#details-pings');
  if (!list) {
    list = document.createElement('ul');
    list.id = 'details-pings';
    list.className = 'ping-list';
    const chart = $('#details-chart');
    chart.after(list);
  }
  const title = $('#details-pings-title');
  const pings = state.pings.get(id) || [];
  if (!title) {
    const h = document.createElement('p');
    h.id = 'details-pings-title';
    h.className = 'muted';
    h.textContent = 'Last 5 pings';
    list.before(h);
  }
  list.textContent = '';
  if (!pings.length) {
    const li = document.createElement('li');
    li.className = 'muted';
    li.textContent = 'no checks yet';
    list.appendChild(li);
    return;
  }
  for (const p of pings) {
    const li = document.createElement('li');
    const dot = document.createElement('span');
    dot.className = 'status-dot st-' + (STATUS_NAMES[p.status] || 'unknown');
    const when = p.t ? new Date(p.t * 1000).toLocaleTimeString() : '—';
    const ms = p.ms >= 0 ? p.ms + ' ms' : 'no reply';
    li.appendChild(dot);
    li.appendChild(document.createTextNode(when + ' · ' + (STATUS_NAMES[p.status] || '?') + ' · ' + ms));
    list.appendChild(li);
  }
}

function drawChart(id) {
  const c = $('#details-chart');
  const ctx = c.getContext('2d');
  ctx.clearRect(0, 0, c.width, c.height);
  const h = state.history.get(id);
  if (!h || !h.count) return;
  const w = c.width, ht = c.height;
  const start = (h.idx - h.count + HISTORY_LEN) % HISTORY_LEN;
  let max = 1;
  for (let i = 0; i < h.count; i++) {
    const v = h.buf[(start + i) % HISTORY_LEN];
    if (Number.isFinite(v) && v > max) max = v;
  }
  const bw = w / HISTORY_LEN;
  ctx.fillStyle = '#58a6ff';
  for (let i = 0; i < h.count; i++) {
    const v = h.buf[(start + i) % HISTORY_LEN];
    if (!Number.isFinite(v)) continue;
    const bh = Math.max(1, (v / max) * (ht - 4));
    ctx.fillRect(i * bw, ht - bh, Math.max(1, bw - 1), bh);
  }
}

// ---------- admin bootstrap ----------

async function tryAdminToken(token) {
  const resp = await fetch('/api/v1/session', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ token }),
    credentials: 'same-origin',
  });
  if (resp.status !== 204) {
    showBanner(resp.status === 404
      ? 'Admin token rejected (#k=). Paste the RAW token (first line of `svcmap token new`), not the SHA-256 hash. Check that its hash is in ADMIN_TOKEN_HASHES in .env.'
      : 'Login failed (HTTP ' + resp.status + '). Showing public view.');
    return false;
  }
  await enableAdmin();
  // The initial SSE connected before the session cookie existed, so we are
  // still subscribed to the public slice. Reconnect to get the admin slice
  // (all nodes, discovered nodes, internal addresses).
  connect();
  return true;
}

export async function enableAdmin() {
  state.admin = true;
  const rb = $('#repoll');
  if (rb) rb.hidden = false; // re-poll is an admin action
  map.opts.layoutKey = 'svcmap:v17:admin:layout';
  map.reloadLayout();
  const tabs = $('#tabs');
  for (const name of ['tools', 'settings']) {
    if (tabs.querySelector(`[data-tab="${name}"]`)) continue;
    const btn = document.createElement('button');
    btn.className = 'tab';
    btn.dataset.tab = name;
    btn.textContent = name[0].toUpperCase() + name.slice(1);
    btn.addEventListener('click', () => switchView(name));
    tabs.appendChild(btn);
  }
  table.setAdmin(true);
  // Lazy-load the admin module; it registers itself for teardown.
  if (!adminModule) {
    adminModule = await import('/admin.js');
  }
  window.__svcmapDisableAdmin = disableAdmin;
  await adminModule.init({
    state,
    switchView,
    refresh: connect,
    getSelected: () => selected,
  });
}

export async function disableAdmin() {
  if (adminModule) {
    await adminModule.destroy();
    adminModule = null;
  }
  // Full teardown: SSE closed, listeners removed, tabs removed, reload.
  location.reload();
}

// Small dismissible banner for login/auth feedback.
function showBanner(text) {
  const el = document.createElement('div');
  el.setAttribute('role', 'alert');
  el.textContent = text;
  el.style.cssText = 'position:fixed;top:8px;left:50%;transform:translateX(-50%);z-index:99;' +
    'background:#3d1f1f;border:1px solid #f85149;color:#ffdcd7;padding:8px 14px;border-radius:8px;' +
    'font-size:13px;max-width:80vw;cursor:pointer;box-shadow:0 4px 16px rgba(0,0,0,.5)';
  el.title = 'Click to dismiss';
  el.addEventListener('click', () => el.remove());
  document.body.appendChild(el);
  setTimeout(() => el.remove(), 30000);
}

// ---------- boot ----------

(function boot() {
  const hash = location.hash.slice(1);
  if (hash.startsWith('k=')) {
    // Remove the fragment immediately so it never reaches Referer/logs.
    history.replaceState(null, '', location.pathname + location.search);
    const token = hash.slice(2);
    if (token) {
      tryAdminToken(token).then(ok => { if (!ok) switchView('map'); });
    }
  }
  switchView(location.hash.slice(1) || 'map');
  connect();
})();