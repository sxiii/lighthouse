// Map tab: Canvas 2D renderer with drag/pan/zoom, radial layout,
// offscreen text cache, dirty-flag RAF (no idle frames), localStorage layout.

const STATUS_COLORS = {
  0: '#6e7681', // unknown
  1: '#3fb950', // up
  2: '#d29922', // degraded
  3: '#f85149', // down
  4: '#6e7681', // paused
  5: '#58a6ff', // discovered
};

const NODE_R = 9;

export class MapView {
  /**
   * @param {HTMLCanvasElement} canvas
   * @param {{layoutKey:string, onNodeClick:(id:string)=>void}} opts
   */
  constructor(canvas, opts) {
    this.canvas = canvas;
    this.ctx = canvas.getContext('2d');
    this.opts = opts;
    this.nodes = [];          // [{id,name,parent,status,depth,...pos}]
    this.byId = new Map();
    this.statuses = new Map();
    this.textCache = new Map(); // id -> offscreen canvas
    this.cam = { x: 0, y: 0, scale: 1 };
    this.dirty = true;
    this.raf = 0;
    this.selected = null;
    this.pointers = new Map();
    this.pinchDist = 0;
    this.reducedMotion = matchMedia('(prefers-reduced-motion: reduce)').matches;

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

  readSavedLayout() {
    try {
      return JSON.parse(localStorage.getItem(this.opts.layoutKey) || '{}');
    } catch { return {}; }
  }

  resize() {
    const dpr = devicePixelRatio || 1;
    const rect = this.canvas.getBoundingClientRect();
    this.canvas.width = Math.max(1, Math.round(rect.width * dpr));
    this.canvas.height = Math.max(1, Math.round(rect.height * dpr));
    this.dpr = dpr;
  }

  /** Replace topology; keeps existing positions, places new nodes radially. */
  setTopology(root, nodes) {
    const prev = new Map(this.nodes.map(n => [n.id, n]));
    const children = new Map();
    const all = [{ id: root.id, name: root.name, parent: null }];
    for (const n of nodes) {
      all.push(n);
      const p = n.parent || root.id;
      if (!children.has(p)) children.set(p, []);
      children.get(p).push(n);
    }
    // Depth via BFS.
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
    this.radialLayout(children, depth);
    this.textCache.clear();
    this.markDirty();
  }

  /** Radial layout by depth for nodes lacking positions. */
  radialLayout(children, depth) {
    const root = this.byId.values().next().value;
    if (!root || Number.isNaN(root.x)) { root.x = 0; root.y = 0; }
    const rings = new Map();
    for (const n of this.nodes) {
      if (!Number.isNaN(n.x)) continue;
      const d = depth.get(n.id) || 1;
      if (!rings.has(d)) rings.set(d, []);
      rings.get(d).push(n);
    }
    for (const [d, group] of rings) {
      const radius = d * 140;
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
    // Recompute depths.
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
    const r = NODE_R * 2 + 4; // cloud silhouette is wider than a circle
    for (let i = this.nodes.length - 1; i >= 0; i--) {
      const n = this.nodes[i];
      const dx = n.x - wx, dy = n.y - wy;
      if (dx * dx + dy * dy <= r * r) return n;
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

  textFor(node) {
    let cached = this.textCache.get(node.id);
    if (!cached) {
      const pad = 4;
      const font = '12px system-ui, sans-serif';
      const meas = document.createElement('canvas').getContext('2d');
      meas.font = font;
      const tw = Math.ceil(meas.measureText(node.name).width);
      cached = document.createElement('canvas');
      cached.width = (tw + pad * 2) * (this.dpr || 1);
      cached.height = 16 * (this.dpr || 1);
      const g = cached.getContext('2d');
      g.scale(this.dpr || 1, this.dpr || 1);
      g.font = font;
      g.fillStyle = '#e6edf3';
      g.textBaseline = 'middle';
      g.fillText(node.name, pad, 8);
      this.textCache.set(node.id, cached);
    }
    return cached;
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

    // Edges.
    ctx.lineWidth = 1.5 / this.cam.scale;
    for (const n of this.nodes) {
      if (!n.parent && n.id === rootId) continue;
      const p = this.byId.get(n.parent || rootId);
      if (!p) continue;
      ctx.strokeStyle = '#30363d';
      ctx.setLineDash(n.link_style === 'dashed' ? [6, 4] : []);
      ctx.beginPath();
      ctx.moveTo(p.x, p.y);
      ctx.lineTo(n.x, n.y);
      ctx.stroke();
      if (n.link_label) {
        ctx.setLineDash([]);
        ctx.fillStyle = '#8b949e';
        ctx.font = '10px system-ui, sans-serif';
        ctx.textAlign = 'center';
        ctx.fillText(n.link_label, (p.x + n.x) / 2, (p.y + n.y) / 2 - 4);
      }
    }
    ctx.setLineDash([]);

    // Nodes: clouds.
    ctx.textAlign = 'left';
    for (const n of this.nodes) {
      const st = this.statuses.get(n.id);
      const code = st ? st.status : 0;
      const color = STATUS_COLORS[code] || STATUS_COLORS[0];
      const r = n.id === rootId ? NODE_R + 3 : NODE_R;
      if (n.id === this.selected) {
        // Accent halo: enlarged cloud behind the status-colored one.
        this.cloudPath(ctx, n.x, n.y + r * 0.15, r * 1.28);
        ctx.fillStyle = '#58a6ff';
        ctx.fill();
      }
      this.cloudPath(ctx, n.x, n.y + r * 0.15, r);
      ctx.fillStyle = color;
      ctx.fill();
      const img = this.textFor(n);
      ctx.drawImage(img, n.x + r * 2.1, n.y - 8, img.width / (this.dpr || 1), img.height / (this.dpr || 1));
    }
    ctx.restore();
  }

  /**
   * Cloud silhouette: several overlapping circles in one path. With the
   * default nonzero winding they fill as a union — no interior edges.
   * Bumps on top, flatter bottom, centered slightly below (x, y).
   */
  cloudPath(ctx, x, y, r) {
    ctx.beginPath();
    ctx.arc(x, y, r, 0, 2 * Math.PI);                              // body
    ctx.arc(x - r * 0.95, y + r * 0.28, r * 0.68, 0, 2 * Math.PI); // left lobe
    ctx.arc(x + r * 0.95, y + r * 0.28, r * 0.68, 0, 2 * Math.PI); // right lobe
    ctx.arc(x - r * 0.38, y - r * 0.55, r * 0.62, 0, 2 * Math.PI); // top-left bump
    ctx.arc(x + r * 0.42, y - r * 0.5, r * 0.58, 0, 2 * Math.PI);  // top-right bump
    ctx.closePath();
  }

  destroy() {
    this.stopRAF();
    removeEventListener('resize', this._onResize);
  }
}