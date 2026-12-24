// Admin module: Tools and Settings tabs. Loaded via import() only after a
// valid session; destroy() removes everything (SSE is re-established by the
// page reload afterwards).

let ctx = null;
let ac = null; // AbortController for all listeners
let built = false;

const $ = sel => document.querySelector(sel);

async function api(method, path, body) {
  const opts = { method, credentials: 'same-origin', headers: {} };
  if (body !== undefined) {
    opts.headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(body);
  }
  const resp = await fetch(path, opts);
  if (resp.status === 404) {
    // Session expired: bail out to the public view.
    ctx?.switchView('map');
    throw new Error('session expired');
  }
  if (!resp.ok) {
    let msg = 'error';
    try { msg = (await resp.json()).error || msg; } catch { /* ignore */ }
    throw new Error(msg);
  }
  return resp.status === 204 ? null : resp.json();
}

export async function init(context) {
  ctx = context;
  ac = new AbortController();
  if (!built) {
    buildTools();
    buildSettings();
    addLogoutButton();
    built = true;
  }
  await refreshSettings();
}

export async function destroy() {
  ac?.abort();
  ac = null;
  ctx = null;
  built = false;
  $('#view-tools').textContent = '';
  $('#view-settings').textContent = '';
  for (const name of ['tools', 'settings', 'logout']) {
    $('#tabs').querySelector(`[data-tab="${name}"]`)?.remove();
  }
}

function on(el, ev, fn) {
  el.addEventListener(ev, fn, { signal: ac.signal });
}

function addLogoutButton() {
  const tabs = $('#tabs');
  if (tabs.querySelector('[data-tab="logout"]')) return;
  const btn = document.createElement('button');
  btn.className = 'tab';
  btn.dataset.tab = 'logout';
  btn.textContent = 'Logout';
  on(btn, 'click', async () => {
    try { await fetch('/api/v1/session', { method: 'DELETE', credentials: 'same-origin' }); } catch { /* ignore */ }
    // Unload: module destroy + reload handled by app.disableAdmin via hook.
    window.__svcmapDisableAdmin?.();
  });
  tabs.appendChild(btn);
}

// ---------- Tools tab ----------

function buildTools() {
  const view = $('#view-tools');
  view.textContent = '';

  const card = document.createElement('div');
  card.className = 'card';
  card.innerHTML = '<h3>Manual probe</h3>';

  const form = document.createElement('form');
  const typeSel = document.createElement('select');
  for (const t of ['http', 'tcp', 'icmp']) {
    const o = document.createElement('option');
    o.value = t; o.textContent = t;
    typeSel.appendChild(o);
  }
  const target = document.createElement('input');
  target.placeholder = 'target (host, host:port or URL)';
  target.required = true;
  target.style.minWidth = '240px';
  const submit = document.createElement('button');
  submit.type = 'submit';
  submit.textContent = 'Probe';
  form.append(typeSel, document.createTextNode(' '), target, document.createTextNode(' '), submit);

  const checkNow = document.createElement('button');
  checkNow.textContent = 'Check selected node now';
  checkNow.style.marginTop = '8px';

  const list = document.createElement('ul');
  list.className = 'probe-results';

  card.append(form, checkNow, list);
  view.appendChild(card);

  on(form, 'submit', async e => {
    e.preventDefault();
    await probe(typeSel.value, target.value, list);
  });

  on(checkNow, 'click', async () => {
    const id = ctx?.getSelected?.();
    const n = id && ctx.state.byId.get(id);
    if (!n) { addResult(list, 'no node selected'); return; }
    if (n.external_url) await probe('http', n.external_url, list);
    else if (n.internal_address) await probe('tcp', n.internal_address, list);
    else addResult(list, n.id + ': no endpoints');
  });
}

async function probe(type, target, list) {
  try {
    const res = await api('POST', '/api/v1/tools/probe', { type, target });
    addResult(list, `${type} ${target}: ${res.ok ? 'OK' : 'FAIL'} ${res.latency_ms} ms`);
  } catch (err) {
    addResult(list, `${type} ${target}: ${err.message}`);
  }
}

function addResult(list, text) {
  const li = document.createElement('li');
  li.textContent = new Date().toLocaleTimeString() + '  ' + text;
  list.prepend(li);
  while (list.children.length > 20) list.lastChild.remove();
}

// ---------- Settings tab ----------

function buildSettings() {
  const view = $('#view-settings');
  view.textContent = '';

  const card = document.createElement('div');
  card.className = 'card';
  card.innerHTML = '<h3>Global settings</h3>';
  const fields = {};
  for (const [key, label, type] of [
    ['default_interval', 'Interval', 'text'],
    ['timeout', 'Timeout', 'text'],
    ['degraded_ms', 'Degraded (ms)', 'number'],
    ['fail_threshold', 'Fail threshold', 'number'],
  ]) {
    const row = document.createElement('div');
    const lab = document.createElement('label');
    lab.textContent = label;
    const input = document.createElement('input');
    input.type = type;
    input.name = key;
    row.append(lab, document.createTextNode(' '), input);
    card.appendChild(row);
    fields[key] = input;
  }
  const save = document.createElement('button');
  save.textContent = 'Save';
  on(save, 'click', async () => {
    const body = {};
    for (const [k, el] of Object.entries(fields)) {
      if (!el.value) continue;
      body[k] = el.type === 'number' ? Number(el.value) : el.value;
    }
    try { await api('PATCH', '/api/v1/settings', body); } catch (err) { addResult2(card, err.message); }
  });
  const reload = document.createElement('button');
  reload.textContent = 'Reload config';
  reload.title = 'Server reloads services.yaml on SIGHUP / file change';
  on(reload, 'click', async () => { addResult2(card, 'config hot-reloads on file change or SIGHUP'); });
  const exp = document.createElement('a');
  exp.href = '/api/v1/export';
  exp.textContent = 'Export YAML';
  exp.style.marginLeft = '8px';
  exp.className = 'ghost';
  exp.style.textDecoration = 'none';
  card.append(document.createElement('br'), save, document.createTextNode(' '), reload, document.createTextNode(' '), exp);
  view.appendChild(card);

  // Per-node card.
  const nodeCard = document.createElement('div');
  nodeCard.className = 'card';
  nodeCard.innerHTML = '<h3>Node</h3>';
  const nodeSel = document.createElement('select');
  const nodeInterval = document.createElement('input');
  nodeInterval.placeholder = 'interval (e.g. 30s)';
  nodeInterval.type = 'text';
  const pauseBtn = document.createElement('button');
  pauseBtn.textContent = 'Pause';
  const hideBtn = document.createElement('button');
  hideBtn.textContent = 'Hide';
  nodeCard.append(nodeSel, document.createTextNode(' '), nodeInterval, document.createTextNode(' '), pauseBtn, document.createTextNode(' '), hideBtn);
  view.appendChild(nodeCard);

  ctx.registerNodeSelector?.(nodeSel);
  buildDiscoveryCard(view);

  on(pauseBtn, 'click', async () => {
    const id = nodeSel.value;
    if (!id) return;
    const cur = ctx.state.byId.get(id);
    try {
      await api('PATCH', '/api/v1/nodes/' + encodeURIComponent(id), { pause: !(cur && cur._paused) });
    } catch (err) { addResult2(nodeCard, err.message); }
  });
  on(hideBtn, 'click', async () => {
    const id = nodeSel.value;
    if (!id) return;
    try { await api('PATCH', '/api/v1/nodes/' + encodeURIComponent(id), { hide: true }); } catch (err) { addResult2(nodeCard, err.message); }
  });
  nodeInterval.addEventListener('change', async () => {
    const id = nodeSel.value;
    if (!id || !nodeInterval.value) return;
    try { await api('PATCH', '/api/v1/nodes/' + encodeURIComponent(id), { interval: nodeInterval.value }); } catch (err) { addResult2(nodeCard, err.message); }
  });
}

// Discovery card: connector status + manual sync trigger.
function buildDiscoveryCard(view) {
  const card = document.createElement('div');
  card.className = 'card';
  card.innerHTML = '<h3>Auto-discovery</h3>';
  const status = document.createElement('p');
  status.className = 'muted';
  status.textContent = 'loading…';
  const sync = document.createElement('button');
  sync.textContent = 'Sync now';
  const msg = document.createElement('p');
  msg.className = 'msg muted';

  async function refreshStatus() {
    try {
      const s = await api('GET', '/api/v1/discovery');
      if (!s.enabled) {
        status.textContent = 'not configured (set COOLIFY_URL/TOKEN or XO_URL/TOKEN)';
        return;
      }
      const parts = [];
      for (const src of ['coolify', 'xo']) {
        const c = s[src];
        if (!c) continue;
        let txt = src + ': ' + (c.nodes ?? 0) + ' node(s)';
        if (c.synced_at) txt += ', synced ' + new Date(c.synced_at * 1000).toLocaleTimeString();
        if (c.last_error) txt += ', error: ' + c.last_error;
        parts.push(txt);
      }
      status.textContent = parts.join(' · ') || 'no data yet';
    } catch { status.textContent = 'status unavailable'; }
  }

  on(sync, 'click', async () => {
    sync.disabled = true;
    msg.textContent = 'syncing…';
    try {
      await api('POST', '/api/v1/discovery/sync');
      msg.textContent = '';
    } catch (err) {
      msg.textContent = err.message;
    }
    sync.disabled = false;
    await refreshStatus();
  });

  card.append(status, sync, msg);
  view.appendChild(card);
  refreshStatus();
}

function addResult2(card, msg) {
  let el = card.querySelector('.msg');
  if (!el) {
    el = document.createElement('p');
    el.className = 'msg muted';
    card.appendChild(el);
  }
  el.textContent = msg;
}

async function refreshSettings() {
  try {
    const s = await api('GET', '/api/v1/settings');
    const view = $('#view-settings');
    const inputs = view.querySelectorAll('input[name]');
    for (const el of inputs) {
      if (s[el.name] !== undefined) el.value = s[el.name];
    }
    // Fill node selector from current topology.
    const sel = view.querySelector('select');
    if (sel) {
      sel.textContent = '';
      for (const n of ctx.state.nodes) {
        const o = document.createElement('option');
        o.value = n.id;
        o.textContent = n.name || n.id;
        sel.appendChild(o);
      }
    }
  } catch { /* session may be gone */ }
}