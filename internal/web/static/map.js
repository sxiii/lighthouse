// Map tab: Canvas 2D renderer. Nodes are "clouds" = rounded dashed
// rectangles containing service name, domain, IP and a status lamp.
// Edges are smooth S-curves (bend - line - bend). Drag/pan/zoom, offscreen
// text cache, dirty-flag RAF, localStorage layout.

const STATUS_COLORS = {
  0: '#6e7681', // unknown
  1: '#3fb950', // up
  2: '#d29922', // degraded (recently gone)
  3: '#f85149', // down (several failed checks)
  4: '#6e7681', // paused
  5: '#58a6ff', // discovered
};

const CARD = {
  padX: 12,
  padY: 9,
  lineH: 16,
  lampR: 5,
  lampGap: 10,
  radius: 12,
};

export class MapView {
  /**
   * @param {HTMLCanvasElement} canvas
   * @param {{layoutKey:string, onNodeClick:(id:string)=>void}} opts
   */
  constructor(canvas, opts) {
    this.canvas = canvas;
    this.ctx = canvas.getContext('2d');
    this.opts = opts;
    this.nodes = [];
    this.byId = new Map();
    this.statuses = new Map();
    this.cardCache = new Map(); // id -> {img, w, h}
    this.cam = { x: 0, y: 0, scale: 1 };
    this.dirty = true;
    this.raf = 0;
    this.selected = null;
    this.pointers = new Map();
    this.pinchDist = 0;

    this._onResize = () => { this.resize(); this.markDirty(); };
    addEventListener('resize', this._onResize);
    document.addEventListener('visibilitychange', () => {
      if (document.hidden) { this.stopRAF(); } else { this.markDirty(); }
    });
    this._bindPointer();
    this.resize();
    this._savedLayout = this.readSavedLayout();
    this.markDirty();
  }

  resize() {
    const dpr = devicePixelRatio || 1;
    const rect = this.canvas.getBoundingClientRect();
    this.canvas.width = Math.max(1, Math.round(rect.width * dpr));
    this.canvas.height = Math.max(1, Math.round(rect.height * dpr));
    this.dpr = dpr;
    this.cardCache.clear(); // card images are dpr-scaled
  }

  /** Replace topology; keeps existing positions, places new nodes radially. */
  setTopology(root, nodes) {
    const prev = new Map(this.nodes.map(n => [n.id, n]));
    const children = new Map();
    const all = [{ id: root.id, name: root.name, parent: null, isRoot: true }];
    for (const n of nodes) {
      all.push(n);
      const p = n.parent || root.id;
      if (!children.has(p)) children.set(p, []);
      children.get(p).push(n);
    }
    const depth = new Map([[root.id, 0]]);
    const queue = [root.id];
    while (queue.length) {
      const id = queue.shift();
      for (const c of children.get(id) || []) {
        depth.set(c.id, (depth.get(id) || 0) + 1);
        queue.push(c.id);
      }
    }
    const saved = this._savedLayout || {};
    this.nodes = all.map(a => {
      const old = prev.get(a.id);
      const s = saved[a.id];
      return {
        ...a,
        depth: depth.get(a.id) || 0,
        x: old ? old.x : (s ? s[0] * 1000 : NaN),
        y: old ? old.y : (s ? s[1] * 1000 : NaN),
      };
    });
    this.byId = new Map(this.nodes.map(n => [n.id, n]));
    this.cardCache.clear();
    this.radialLayout(children, depth);
    this.markDirty();
  }

  /** Radial layout by depth for nodes lacking positions. */
  radialLayout(children, depth) {
    const root = this.nodes.find(n => n.isRoot) || this.nodes[0];
    if (!root || Number.isNaN(root.x)) { root.x = 0; root.y = 0; }
    const rings = new Map();
    for (const n of this.nodes) {
      if (n.isRoot || !Number.isNaN(n.x)) continue;
      const d = depth.get(n.id) || 1;
      if (!rings.has(d)) rings.set(d, []);
      rings.get(d).push(n);
    }
    for (const [d, group] of rings) {
      // Ring radius must fit every card with a gap: circumference has to be
      // at least n * (estimated card footprint). Otherwise dense rings
      // (e.g. 26 Coolify services) overlap each other.
      const footprint = 260; // ~card width (name+domain+IP+label) plus gap
      const fitR = (group.length * footprint) / (2 * Math.PI);
      const radius = Math.max(120 + d * 220, fitR);
      group.forEach((n, i) => {
        const angle = (2 * Math.PI * i) / group.length + d * 0.7;
        n.x = Math.cos(angle) * radius;
        n.y = Math.sin(angle) * radius;
      });
    }
    this.saveLayout();
  }

  resetLayout() {
    for (const n of this.nodes) { n.x = NaN; n.y = NaN; }
    this.cam = { x: 0, y: 0, scale: 1 };
    const children = new Map();
    const depth = new Map();
    const rootId = this.nodes.length ? this.nodes[0].id : 'root';
    depth.set(rootId, 0);
    for (const n of this.nodes) {
      const p = n.parent || rootId;
      if (!children.has(p)) children.set(p, []);
      children.get(p).push(n);
    }
    const queue = [rootId];
    while (queue.length) {
      const id = queue.shift();
      for (const c of children.get(id) || []) {
        depth.set(c.id, (depth.get(id) || 0) + 1);
        queue.push(c.id);
      }
    }
    this.radialLayout(children, depth);
    this.markDirty();
  }

  setStatuses(statuses) {
    this.statuses = statuses;
    this.markDirty();
  }

  setSelected(id) {
    this.selected = id;
    this.markDirty();
  }

  readSavedLayout() {
    try {
      return JSON.parse(localStorage.getItem(this.opts.layoutKey) || '{}');
    } catch { return {}; }
  }

  /** Re-read the saved layout (e.g. after switching public/admin key). */
  reloadLayout() {
    this._savedLayout = this.readSavedLayout();
    for (const n of this.nodes) {
      const s = this._savedLayout[n.id];
      if (s) { n.x = s[0] * 1000; n.y = s[1] * 1000; }
    }
    this.markDirty();
  }

  saveLayout() {
    clearTimeout(this._saveTimer);
    this._saveTimer = setTimeout(() => {
      const out = {};
      for (const n of this.nodes) {
        if (Number.isFinite(n.x)) out[n.id] = [Math.round(n.x) / 1000, Math.round(n.y) / 1000];
      }
      try { localStorage.setItem(this.opts.layoutKey, JSON.stringify(out)); } catch { /* ignore */ }
    }, 500);
  }

  // ---- interaction ----

  _bindPointer() {
    const c = this.canvas;
    c.addEventListener('pointerdown', e => {
      c.setPointerCapture(e.pointerId);
      this.pointers.set(e.pointerId, { x: e.offsetX, y: e.offsetY });
      if (this.pointers.size === 2) {
        const [a, b] = [...this.pointers.values()];
        this.pinchDist = Math.hypot(a.x - b.x, a.y - b.y);
      }
      this._dragNode = this.hitTest(e.offsetX, e.offsetY);
      this._dragStart = { x: e.offsetX, y: e.offsetY, moved: false };
    });
    c.addEventListener('pointermove', e => {
      const p = this.pointers.get(e.pointerId);
      if (!p) { this._hover(e.offsetX, e.offsetY); return; }
      const dx = e.offsetX - p.x, dy = e.offsetY - p.y;
      p.x = e.offsetX; p.y = e.offsetY;
      if (this._dragStart && Math.hypot(e.offsetX - this._dragStart.x, e.offsetY - this._dragStart.y) > 4) {
        this._dragStart.moved = true;
      }
      if (this.pointers.size === 2) {
        const [a, b] = [...this.pointers.values()];
        const dist = Math.hypot(a.x - b.x, a.y - b.y);
        if (this.pinchDist > 0) this.zoomAt((a.x + b.x) / 2, (a.y + b.y) / 2, dist / this.pinchDist);
        this.pinchDist = dist;
      } else if (this._dragNode) {
        this._dragNode.x += dx / this.cam.scale;
        this._dragNode.y += dy / this.cam.scale;
        this.saveLayout();
        this.markDirty();
      } else {
        this.cam.x -= dx / this.cam.scale;
        this.cam.y -= dy / this.cam.scale;
        this.saveLayout();
        this.markDirty();
      }
    });
    const up = e => {
      this.pointers.delete(e.pointerId);
      this.pinchDist = 0;
      if (this._dragStart && !this._dragStart.moved) {
        const hit = this.hitTest(e.offsetX, e.offsetY);
        if (hit) this.opts.onNodeClick(hit.id);
      }
      this._dragNode = null;
      this._dragStart = null;
    };
    c.addEventListener('pointerup', up);
    c.addEventListener('pointercancel', up);
    c.addEventListener('wheel', e => {
      e.preventDefault();
      this.zoomAt(e.offsetX, e.offsetY, e.deltaY < 0 ? 1.15 : 1 / 1.15);
    }, { passive: false });
  }

  _hover(x, y) {
    const hit = this.hitTest(x, y);
    this.canvas.style.cursor = hit ? 'pointer' : 'default';
  }

  zoomAt(px, py, factor) {
    const w = this.canvas.width / this.dpr, h = this.canvas.height / this.dpr;
    const wx = (px - w / 2) / this.cam.scale + this.cam.x;
    const wy = (py - h / 2) / this.cam.scale + this.cam.y;
    this.cam.scale = Math.min(4, Math.max(0.2, this.cam.scale * factor));
    this.cam.x = wx - (px - w / 2) / this.cam.scale;
    this.cam.y = wy - (py - h / 2) / this.cam.scale;
    this.markDirty();
  }

  hitTest(px, py) {
    const w = this.canvas.width / this.dpr, h = this.canvas.height / this.dpr;
    const wx = (px - w / 2) / this.cam.scale + this.cam.x;
    const wy = (py - h / 2) / this.cam.scale + this.cam.y;
    for (let i = this.nodes.length - 1; i >= 0; i--) {
      const n = this.nodes[i];
      const card = this.cardFor(n);
      if (Math.abs(wx - n.x) <= card.w / 2 && Math.abs(wy - n.y) <= card.h / 2) return n;
    }
    return null;
  }

  // ---- rendering ----

  markDirty() {
    this.dirty = true;
    if (!this.raf && !document.hidden) this.startRAF();
  }

  startRAF() {
    const step = () => {
      this.raf = 0;
      if (this.dirty && !document.hidden) {
        this.dirty = false;
        this.draw();
      }
      if (this.dirty) this.startRAF();
    };
    this.raf = requestAnimationFrame(step);
  }

  stopRAF() {
    if (this.raf) cancelAnimationFrame(this.raf);
    this.raf = 0;
  }

  /** Card content lines: name, domain, IP (IP only when present/admin). */
  cardLines(n) {
    const lines = [{ text: n.name || n.id, style: 'name' }];
    if (n.external_url) {
      let host = n.external_url.replace(/^https?:\/\//, '').replace(/\/.*$/, '');
      lines.push({ text: host, style: 'dim' });
    }
    if (n.internal_address) {
      lines.push({ text: n.internal_address, style: 'dim' });
    }
    return lines;
  }

  /** Offscreen card image (text only; lamp drawn live). Cached per node. */
  cardFor(n) {
    const key = n.id + '|' + (n.external_url || '') + '|' + (n.internal_address || '');
    let cached = this.cardCache.get(key);
    if (cached) return cached;
    const dpr = this.dpr || 1;
    const lines = this.cardLines(n);
    const meas = document.createElement('canvas').getContext('2d');
    let textW = 0;
    for (const ln of lines) {
      meas.font = ln.style === 'name'
        ? '600 13px system-ui, sans-serif'
        : '11px ui-monospace, monospace';
      textW = Math.max(textW, Math.ceil(meas.measureText(ln.text).width));
    }
    const lampW = CARD.lampR * 2 + CARD.lampGap;
    const w = CARD.padX * 2 + textW + lampW;
    const h = CARD.padY * 2 + lines.length * CARD.lineH;

    const img = document.createElement('canvas');
    img.width = Math.ceil(w * dpr);
    img.height = Math.ceil(h * dpr);
    const g = img.getContext('2d');
    g.scale(dpr, dpr);
    g.textBaseline = 'middle';
    lines.forEach((ln, i) => {
      const y = CARD.padY + i * CARD.lineH + CARD.lineH / 2;
      g.font = ln.style === 'name'
        ? '600 13px system-ui, sans-serif'
        : '11px ui-monospace, monospace';
      g.fillStyle = ln.style === 'name' ? '#e6edf3' : '#8b949e';
      g.fillText(ln.text, CARD.padX, y);
    });
    cached = { img, w, h };
    this.cardCache.set(key, cached);
    return cached;
  }

  /** Rounded rectangle path (CSS-pixel space). */
  roundRectPath(ctx, x, y, w, h, r) {
    ctx.beginPath();
    ctx.moveTo(x + r, y);
    ctx.arcTo(x + w, y, x + w, y + h, r);
    ctx.arcTo(x + w, y + h, x, y + h, r);
    ctx.arcTo(x, y + h, x, y, r);
    ctx.arcTo(x, y, x + w, y, r);
    ctx.closePath();
  }

  /** Smooth curve between two points: bend - line - bend. A minimum
   *  sideways bulge is added so even axis-aligned connections bend. */
  edgeCurve(ctx, x1, y1, x2, y2) {
    const dx = x2 - x1, dy = y2 - y1;
    const dist = Math.hypot(dx, dy) || 1;
    // Perpendicular unit vector; bulge grows with distance, never < 16 px.
    const bulge = Math.min(50, Math.max(16, dist * 0.15));
    const nx = -dy / dist, ny = dx / dist;
    let c1x, c1y, c2x, c2y;
    if (Math.abs(dy) >= Math.abs(dx)) {
      // Vertical-dominant: pull 45% along Y, bulge sideways.
      c1x = x1 + nx * bulge; c1y = y1 + dy * 0.45;
      c2x = x2 + nx * bulge; c2y = y2 - dy * 0.45;
    } else {
      // Horizontal-dominant: pull 45% along X, bulge sideways.
      c1x = x1 + dx * 0.45; c1y = y1 + ny * bulge;
      c2x = x2 - dx * 0.45; c2y = y2 + ny * bulge;
    }
    ctx.bezierCurveTo(c1x, c1y, c2x, c2y, x2, y2);
  }

  draw() {
    const ctx = this.ctx;
    const w = this.canvas.width / this.dpr, h = this.canvas.height / this.dpr;
    ctx.setTransform(this.dpr, 0, 0, this.dpr, 0, 0);
    ctx.clearRect(0, 0, w, h);
    ctx.save();
    ctx.translate(w / 2, h / 2);
    ctx.scale(this.cam.scale, this.cam.scale);
    ctx.translate(-this.cam.x, -this.cam.y);

    const rootId = this.nodes.length ? this.nodes[0].id : null;

    // Edges: smooth curves under the (opaque) cards.
    ctx.lineWidth = 1.5 / this.cam.scale;
    for (const n of this.nodes) {
      if (n.isRoot || n.id === rootId) continue;
      const p = this.byId.get(n.parent || rootId);
      if (!p) continue;
      ctx.strokeStyle = '#30363d';
      ctx.setLineDash(n.link_style === 'dashed' ? [6, 4] : []);
      ctx.beginPath();
      ctx.moveTo(p.x, p.y);
      this.edgeCurve(ctx, p.x, p.y, n.x, n.y);
      ctx.stroke();
      if (n.link_label) {
        ctx.setLineDash([]);
        ctx.fillStyle = '#8b949e';
        ctx.font = '10px system-ui, sans-serif';
        ctx.textAlign = 'center';
        // Bezier midpoint: (P + 3*C1 + 3*C2 + C) / 8 — approximate with the
        // average of endpoints offset perpendicularly.
        const mx = (p.x + n.x) / 2, my = (p.y + n.y) / 2;
        ctx.fillText(n.link_label, mx, my - 6);
      }
    }
    ctx.setLineDash([]);

    // Cards.
    ctx.textAlign = 'left';
    for (const n of this.nodes) {
      const st = this.statuses.get(n.id);
      const code = st ? st.status : 0;
      const color = STATUS_COLORS[code] || STATUS_COLORS[0];
      const card = this.cardFor(n);
      const x = n.x - card.w / 2, y = n.y - card.h / 2;

      // Selection halo.
      if (n.id === this.selected) {
        this.roundRectPath(ctx, x - 3, y - 3, card.w + 6, card.h + 6, CARD.radius + 2);
        ctx.fillStyle = 'rgba(88, 166, 255, 0.35)';
        ctx.fill();
      }

      // Body.
      this.roundRectPath(ctx, x, y, card.w, card.h, CARD.radius);
      ctx.fillStyle = '#161b22';
      ctx.fill();
      ctx.strokeStyle = n.id === this.selected ? '#58a6ff' : '#484f58';
      ctx.setLineDash(n.id === this.selected ? [] : [5, 3]);
      ctx.lineWidth = 1.2 / this.cam.scale;
      ctx.stroke();
      ctx.setLineDash([]);

      // Text.
      ctx.drawImage(card.img, x, y, card.w, card.h);

      // Status lamp (top-right).
      const lx = x + card.w - CARD.padX - CARD.lampR;
      const ly = y + CARD.padY + CARD.lampR;
      ctx.beginPath();
      ctx.arc(lx, ly, CARD.lampR, 0, 2 * Math.PI);
      ctx.fillStyle = color;
      ctx.fill();
      // Subtle ring for readability on the dark card.
      ctx.beginPath();
      ctx.arc(lx, ly, CARD.lampR + 1.5, 0, 2 * Math.PI);
      ctx.strokeStyle = 'rgba(255,255,255,0.15)';
      ctx.lineWidth = 1 / this.cam.scale;
      ctx.stroke();
    }
    ctx.restore();
  }

  destroy() {
    this.stopRAF();
    removeEventListener('resize', this._onResize);
  }
}