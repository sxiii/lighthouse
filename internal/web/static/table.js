// Table tab: hierarchical tree-table with in-place status updates.

const STATUS_NAMES = ['unknown', 'up', 'degraded', 'down', 'paused', 'discovered'];

export class TableView {
  /**
   * @param {HTMLElement} wrap
   * @param {{onNodeClick:(id:string)=>void}} opts
   */
  constructor(wrap, opts) {
    this.wrap = wrap;
    this.opts = opts;
    this.rows = new Map(); // id -> {tr, statusCell, msCell, lastCell}
    this.admin = false;
    this.filter = { search: '', status: '', group: '' };
    this.topo = null;
    try {
      this.collapsed = new Set(JSON.parse(localStorage.getItem('svcmap:v1:table:collapsed') || '[]'));
    } catch { this.collapsed = new Set(); }
  }

  setAdmin(admin) { this.admin = admin; if (this.topo) this.render(this.topo.root, this.topo.nodes); }

  setTopology(root, nodes) {
    this.topo = { root, nodes };
    this.render(root, nodes);
  }

  /** Rebuild rows only when the topology itself changes. */
  render(root, nodes) {
    const children = new Map();
    for (const n of nodes) {
      const p = n.parent || root.id;
      if (!children.has(p)) children.set(p, []);
      children.get(p).push(n);
    }
    const ordered = [];
    const walk = (id, depth) => {
      ordered.push({ id, depth });
      for (const c of children.get(id) || []) walk(c.id, depth + 1);
    };
    walk(root.id, 0);
    this.ordered = ordered;

    this.wrap.textContent = '';
    this.rows.clear();
    const table = document.createElement('table');
    table.className = 'svc';
    const thead = document.createElement('thead');
    const cols = ['Name', 'Status', 'ms', 'FQDN', ...(this.admin ? ['Local IP'] : []), 'Group', 'Last check'];
    const hr = document.createElement('tr');
    for (const c of cols) {
      const th = document.createElement('th');
      th.textContent = c;
      hr.appendChild(th);
    }
    thead.appendChild(hr);
    table.appendChild(thead);
    const tbody = document.createElement('tbody');
    table.appendChild(tbody);

    const byId = new Map([[root.id, { id: root.id, name: root.name, parent: null }], ...nodes.map(n => [n.id, n])]);
    for (const { id, depth } of ordered) {
      const n = byId.get(id);
      if (!n) continue;
      const tr = document.createElement('tr');
      tr.className = 'node-row';
      tr.dataset.nodeId = id;

      const nameCell = document.createElement('td');
      const indent = document.createElement('span');
      indent.className = 'indent';
      indent.textContent = '│ '.repeat(Math.max(0, depth - 1));
      nameCell.appendChild(indent);
      const kids = children.get(id);
      const twisty = document.createElement('span');
      twisty.className = 'twisty';
      if (kids && kids.length) {
        twisty.textContent = this.collapsed.has(id) ? '▸' : '▾';
        twisty.addEventListener('click', e => {
          e.stopPropagation();
          this.toggleCollapse(id);
        });
      } else {
        twisty.textContent = ' ';
      }
      nameCell.appendChild(twisty);
      const label = document.createElement('span');
      label.textContent = n.name || id;
      nameCell.appendChild(label);
      tr.appendChild(nameCell);

      const statusCell = document.createElement('td');
      statusCell.className = 'status-cell';
      const dot = document.createElement('span');
      dot.className = 'status-dot st-unknown';
      const statusText = document.createElement('span');
      statusCell.appendChild(dot);
      statusCell.appendChild(statusText);
      tr.appendChild(statusCell);
      const msCell = document.createElement('td');
      msCell.className = 'ms-cell';
      tr.appendChild(msCell);
      // FQDN: the service's public domain (Coolify-issued or the platform
      // group's own domain), shown WITHOUT internal ports, as a link that
      // opens on 80/443 in a new tab.
      const fqdnCell = document.createElement('td');
      const fqdnUrl = n.external_url || n.platform_url || '';
      if (fqdnUrl) {
        const clean = String(fqdnUrl).replace(/^(https?:\/\/[^/:]+):\d+(\/|$)/i, '$1$2');
        const a = document.createElement('a');
        a.className = 'cell-link';
        a.href = clean;
        a.target = '_blank';
        a.rel = 'noopener';
        a.textContent = clean.replace(/^https?:\/\//, '');
        a.addEventListener('click', e => e.stopPropagation()); // don't select the row
        fqdnCell.appendChild(a);
      }
      tr.appendChild(fqdnCell);
      if (this.admin) {
        // Local IP: LAN address as a clickable http link (new tab).
        const intCell = document.createElement('td');
        if (n.internal_address) {
          const a = document.createElement('a');
          a.className = 'cell-link';
          a.href = /^https?:\/\//.test(n.internal_address) ? n.internal_address : 'http://' + n.internal_address;
          a.target = '_blank';
          a.rel = 'noopener';
          a.textContent = n.internal_address;
          a.addEventListener('click', e => e.stopPropagation());
          intCell.appendChild(a);
        }
        tr.appendChild(intCell);
      }
      const groupCell = document.createElement('td');
      groupCell.textContent = n.group || '';
      tr.appendChild(groupCell);
      const lastCell = document.createElement('td');
      lastCell.className = 'last-cell';
      tr.appendChild(lastCell);

      tr.addEventListener('click', () => this.opts.onNodeClick(id));
      tbody.appendChild(tr);
      this.rows.set(id, { tr, statusCell, dot, statusText, msCell, lastCell });
    }
    this.wrap.appendChild(table);
    this.applyCollapse();
    this.applyFilter();
  }

  toggleCollapse(id) {
    if (this.collapsed.has(id)) this.collapsed.delete(id);
    else this.collapsed.add(id);
    localStorage.setItem('svcmap:v1:table:collapsed', JSON.stringify([...this.collapsed]));
    this.applyCollapse();
  }

  applyCollapse() {
    const hidden = new Set();
    for (const { id } of this.ordered || []) {
      // A row is hidden if any collapsed ancestor exists.
      let p = this.parentOf(id);
      while (p) {
        if (hidden.has(p) || this.collapsed.has(p)) { hidden.add(id); break; }
        p = this.parentOf(p);
      }
    }
    for (const [id, row] of this.rows) {
      row.tr.style.display = hidden.has(id) ? 'none' : '';
    }
  }

  parentOf(id) {
    if (!this.topo) return null;
    if (id === this.topo.root.id) return null;
    const n = this.topo.nodes.find(x => x.id === id);
    return n ? (n.parent || this.topo.root.id) : null;
  }

  /** Update statuses in place: textContent/className of existing cells only. */
  updateStatuses(statuses) {
    this._statuses = statuses;
    for (const [id, row] of this.rows) {
      const st = statuses.get(id);
      const code = st ? st.status : 0;
      const name = STATUS_NAMES[code] || 'unknown';
      row.dot.className = 'status-dot st-' + name;
      row.statusText.textContent = name;
      row.msCell.textContent = st && st.ms >= 0 ? String(st.ms) : '';
      if (st && st.lastCheck) {
        row.lastCell.textContent = new Date(st.lastCheck * 1000).toLocaleTimeString();
      }
    }
  }

  setFilter(filter) {
    this.filter = { ...this.filter, ...filter };
    this.applyFilter();
  }

  applyFilter() {
    const f = this.filter;
    const q = f.search.toLowerCase();
    const keep = new Set();
    for (const [id, row] of this.rows) {
      const st = this._statuses || new Map();
      const text = row.tr.textContent.toLowerCase();
      const group = row.tr.children[5 - (this.admin ? 0 : 1)]?.textContent || '';
      let ok = true;
      if (q && !text.includes(q)) ok = false;
      if (f.status && String(st.get(id)?.status ?? 0) !== f.status) ok = false;
      if (f.group && group !== f.group) ok = false;
      if (ok) {
        keep.add(id);
        let p = this.parentOf(id);
        while (p) { keep.add(p); p = this.parentOf(p); }
      }
    }
    this._keep = keep;
    for (const [id, row] of this.rows) {
      const collapsedHidden = this._isCollapsedHidden(id);
      row.tr.style.display = keep.has(id) && !collapsedHidden ? '' : 'none';
    }
  }

  _isCollapsedHidden(id) {
    const hidden = new Set();
    for (const { id: rid } of this.ordered || []) {
      let p = this.parentOf(rid);
      while (p) {
        if (hidden.has(p) || this.collapsed.has(p)) { hidden.add(rid); break; }
        p = this.parentOf(p);
      }
    }
    return hidden.has(id);
  }

  /** Remember latest statuses for filtering. */
  rememberStatuses(statuses) { this._statuses = statuses; }
}