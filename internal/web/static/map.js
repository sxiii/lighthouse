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
  padX: 20,
  padY: 16,
  lineH: 38,
  lampR: 9,
  lampGap: 18,
  radius: 16,
};
// Readability first: the on-screen name must render >= 32px (~24pt);
// fitView enforces the floor via 32/FONT_NAME_PX.
const FONT_NAME_PX = 34; // 25.5pt in world units
const FONT_DIM_PX = 28;  // 21pt
const FONT_NAME = `600 ${FONT_NAME_PX}px system-ui, sans-serif`;
const FONT_DIM = `${FONT_DIM_PX}px ui-monospace, monospace`;
// Yin-Yang uses a smaller name font: cards shrink proportionally, so the
// rings (and all distances) contract too. At typical fit scales this still
// renders ~20pt+ on screen.
const YIN_FONT_NAME_PX = 32; // uniform for every rim card; no truncation
const YIN_FONT_NAME = `600 ${YIN_FONT_NAME_PX}px system-ui, sans-serif`;

/** 'https://host:port/path' -> 'host' (ports stripped: services live on
 *  80/443, so a displayed domain never carries an internal port). */
function hostOf(url) {
  return String(url).replace(/^https?:\/\//, '').replace(/\/.*$/, '').replace(/:\d+$/, '');
}

/** Bare ip[:port] -> clickable http URL; existing schemes pass through. */
function httpLink(addr) {
  return /^https?:\/\//.test(addr) ? addr : 'http://' + addr;
}

/** 'https://host:port/...' -> 'https://host/...' (drop non-default port). */
function stripPort(url) {
  return String(url).replace(/^(https?:\/\/[^/:]+):\d+(\/|$)/i, '$1$2');
}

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
    this.mode = 'tree'; // 'tree' | 'circles' (orbs) | 'yinyang' (one big orb)
    this.clusterCircles = new Map(); // groupId -> {x, y, R} (circles mode)
    this.yinyang = null; // {R} of the single big circle (yinyang mode)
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
    this._manualPos = new Set(); // only USER-dragged positions get persisted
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
    // Re-key children by id so autoLayout mutates the live node objects
    // (this.nodes holds copies, not the originals passed in).
    const live = new Map();
    for (const [pid, list] of children) {
      live.set(pid, list.map(n => this.byId.get(n.id) || n));
    }
    this.autoLayout(live);
    this.markDirty();
  }

  /** Layout dispatch; nodes with saved/dragged positions are never moved. */
  autoLayout(children) {
    const root = this.nodes.find(n => n.isRoot) || this.nodes[0];
    if (!root) return;
    if (this.mode === 'circles') this.circleLayout(root, children);
    else if (this.mode === 'yinyang') this.yinyangLayout(root, children);
    else this.treeLayout(root, children);
  }

  /**
   * Tree layout: root on top, children in a row; each child with children
   * becomes a cluster — cards packed in a near-square grid under it. Packing
   * uses REAL card sizes with a ~2mm (6px) gap, so blocks sit close together.
   */
  treeLayout(root, children) {
    const GAP = 8;           // ~2mm between cards
    const CLUSTER_GAP = 36;  // vertical gap between stacked blocks
    const CARD_GRID_GAP = 40; // gap between the group card and its grid

    // Blocks stack VERTICALLY (Coolify on top, Xen below, ...); each group
    // card sits on the left and its services run in a grid to its RIGHT.
    const kids = children.get(root.id) || [];
    const blocks = kids.map(k => {
      const ch = children.get(k.id) || [];
      const kc = this.cardFor(k);
      if (!ch.length) return { node: k, ch: null, cardW: kc.w, cardH: kc.h };
      // Near-square clusters fit wide screens best.
      const cols = Math.max(2, Math.round(Math.sqrt(ch.length / 2)));
      // Sort by width, DESCENDING: widest cards at the top rows, narrowest
      // at the bottom — like a tidy triangle of blocks.
      const sizes = ch.map(c => this.cardFor(c));
      const order = sizes.map((_, i) => i).sort((a, b) => sizes[b].w - sizes[a].w);
      const ordCh = order.map(i => ch[i]);
      const ordSizes = order.map(i => sizes[i]);
      const colW = [], rowH = [];
      ordCh.forEach((c, i) => {
        const col = i % cols, row = Math.floor(i / cols);
        colW[col] = Math.max(colW[col] || 0, ordSizes[i].w);
        rowH[row] = Math.max(rowH[row] || 0, ordSizes[i].h);
      });
      const colX = []; let accC = 0;
      for (let i = 0; i < cols; i++) { colX[i] = accC + (colW[i] || 0) / 2; accC += (colW[i] || 0) + GAP; }
      const rowY = []; let accR = 0;
      for (let r = 0; r < rowH.length; r++) { rowY[r] = accR; accR += (rowH[r] || 0) + GAP; }
      return { node: k, ch: ordCh, sizes: ordSizes, cols, colX, rowY, rowH, cardW: kc.w, cardH: kc.h, gridW: accC - GAP, gridH: accR - GAP };
    });

    let y = 0;
    let placed = false;
    for (const b of blocks) {
      const rowH = Math.max(b.cardH, b.gridH || 0);
      const cy = y + rowH / 2;
      if (Number.isNaN(b.node.x)) { b.node.x = b.cardW / 2; b.node.y = cy; placed = true; }
      if (b.ch) {
        const gx = b.cardW + CARD_GRID_GAP; // grid starts to the RIGHT of the card
        b.ch.forEach((c, i) => {
          const col = i % b.cols, row = Math.floor(i / b.cols);
          if (Number.isNaN(c.x)) {
            c.x = gx + b.colX[col];
            c.y = y + b.rowY[row] + (b.rowH[row] || 0) / 2;
            placed = true;
          }
        });
      }
      y += rowH + CLUSTER_GAP;
    }
    if (Number.isNaN(root.x)) { root.x = 0; root.y = -100; placed = true; }
    if (placed) { this.fitView(); }
  }

  /**
   * Circles layout ("yin-yang"): each platform group becomes a hub — the
   * group card sits at the centre of a big dashed orb and its service cards
   * orbit around it. Cards are placed on expanding rings; each candidate
   * (angle, radius) slot is AABB-checked against every placed card, so the
   * orbits never overlap. Leaves in a row below; root on top.
   */
  circleLayout(root, children) {
    const GAP = 8; // ~2mm between cards
    const CIRCLE_GAP = 100;
    this.clusterCircles = new Map(); // groupId -> {x, y, R}

    const kids = children.get(root.id) || [];
    const clusters = [];
    const leaves = [];
    for (const k of kids) {
      const ch = children.get(k.id) || [];
      if (ch.length) clusters.push({ node: k, ch });
      else leaves.push(k);
    }

    // Orbital placement per cluster: greedy first-free slot on growing rings.
    for (const cl of clusters) {
      const sizes = cl.ch.map(c => this.cardFor(c));
      const fw = Math.max(...sizes.map(s => s.w)); // widest card (conservative for all)
      const fh = Math.max(...sizes.map(s => s.h));
      const gc = this.cardFor(cl.node);
      const taken = [{ dx: 0, dy: 0, w: gc.w, h: gc.h }]; // the hub card
      const rMin = Math.hypot(gc.w, gc.h) / 2 + Math.hypot(fw, fh) / 2 + GAP;
      cl.orbit = [];
      for (const c of cl.ch) {
        let done = false;
        for (let r = rMin; !done; r += 8) {
          const nAng = Math.max(6, Math.floor((2 * Math.PI * r) / (fw * 0.5 + GAP)));
          const twist = (r % 24) * 0.04; // slight deterministic twist per ring
          for (let k = 0; k < nAng; k++) {
            const a = (2 * Math.PI * k) / nAng + twist;
            const dx = Math.cos(a) * r, dy = Math.sin(a) * r;
            const hit = taken.some(p =>
              Math.abs(dx - p.dx) < (fw + p.w) / 2 + GAP &&
              Math.abs(dy - p.dy) < (fh + p.h) / 2 + GAP);
            if (!hit) {
              taken.push({ dx, dy, w: fw, h: fh });
              cl.orbit.push({ node: c, dx, dy });
              done = true;
              break;
            }
          }
        }
      }
      let maxExt = 0;
      for (const p of taken) {
        maxExt = Math.max(maxExt, Math.hypot(Math.abs(p.dx) + p.w / 2, Math.abs(p.dy) + p.h / 2));
      }
      cl.R = maxExt + 18;
    }

    // Clusters side by side; hub card at each circle's centre.
    const totalW = clusters.reduce((s, c) => s + 2 * c.R, 0) + CIRCLE_GAP * Math.max(0, clusters.length - 1);
    let x = -totalW / 2;
    let maxR = 0;
    let placed = false;
    for (const cl of clusters) {
      const cx = x + cl.R;
      this.clusterCircles.set(cl.node.id, { x: cx, y: 0, R: cl.R });
      if (Number.isNaN(cl.node.x)) { cl.node.x = cx; cl.node.y = 0; placed = true; }
      for (const o of cl.orbit) {
        if (Number.isNaN(o.node.x)) {
          o.node.x = cx + o.dx;
          o.node.y = o.dy;
          placed = true;
        }
      }
      x += 2 * cl.R + CIRCLE_GAP;
      maxR = Math.max(maxR, cl.R);
    }

    // Leaf cards in a row below the orbs.
    if (leaves.length) {
      let lw = leaves.reduce((s, k) => s + this.cardFor(k).w + GAP, 0);
      let lx = -lw / 2;
      for (const k of leaves) {
        const cw = this.cardFor(k).w;
        if (Number.isNaN(k.x)) { k.x = lx + cw / 2; k.y = maxR + 70; placed = true; }
        lx += cw + GAP;
      }
    }
    if (Number.isNaN(root.x)) { root.x = 0; root.y = -maxR - 60; placed = true; }
    if (placed) { this.fitView(); }
  }

  /**
   * Yin & Yang layout: the root ("SXIII's Services") sits in the middle; the
   * two platform hubs sit HORIZONTALLY (Coolify left, Xen right), each ring
   * sized for its own cards so both fans have equal density. Both fans face
   * the CENTER: the arc gap points inward, toward the root. Standalone services (leaves)
   * sit right beside the root. No decorative circles are drawn.
   */
  yinyangLayout(root, children) {
    const GAP = 2; // rim cards nearly touch
    this.yinyang = null;

    const kids = children.get(root.id) || [];
    const clusters = [];
    const leaves = [];
    for (const k of kids) {
      const ch = children.get(k.id) || [];
      if (ch.length) clusters.push({ node: k, ch });
      else leaves.push(k);
    }
    // The taiji needs exactly two hubs; anything else falls back to orbs.
    if (clusters.length !== 2) { this.circleLayout(root, children); return; }

    // Cards ride ALONG THE BORDER of each hub's small circle: one ring per
    // platform, evenly spaced on the circumference. The arc leaves a gap
    // facing the root (so nothing collides with the middle card). The big
    // circle is then sized to contain both small circles.
    // Big gap toward the root, like in the user's sketch: the fan covers a
    // bit over half the circle, the empty half faces the middle.
    // Fan faces the center: ~291° of ring, the ~69° gap points OUTWARD.
    const ARC = 2 * Math.PI - 1.2;
    // Compact "peacock fan" radius: each card needs room along the tangent,
    // which is its WIDTH at the top/bottom of the ring and its HEIGHT along
    // the sides. The ring is sized from the TOTAL footprint so the whole
    // picture stays small (one screen, big text); a collision pass is the
    // safety net for the odd wide pair.
    let fhMax = 0;
    for (const cl of clusters) {
      const sizes = cl.ch.map(c => this.cardFor(c));
      const n = sizes.length;
      // Slot angles: uniform steps over the fan arc (even visual spacing).
      const gapDir = cl === clusters[0] ? 0 : Math.PI; // gap faces the root
      const a0 = gapDir + (2 * Math.PI - ARC) / 2;
      const slotA = [];
      for (let j = 0; j < n; j++) slotA.push(a0 + ARC * (j + 0.5) / n);
      // Width-optimal assignment: along the ring a card's footprint is its
      // WIDTH where the tangent is horizontal (top/bottom) and its HEIGHT
      // where the tangent is vertical (sides). Put the WIDEST cards on the
      // most vertical-tangent slots — this is what makes long names compact
      // (the user's hand-placed Xen ring) instead of inflating the radius.
      const byWidth = sizes.map((s, i) => i).sort((x, y) => sizes[y].w - sizes[x].w);
      const byVert = slotA.map((a, j) => j)
        .sort((x, y) => Math.abs(Math.sin(slotA[x])) - Math.abs(Math.sin(slotA[y])));
      cl.slotA = slotA;
      cl.assign = new Map();
      byWidth.forEach((ci, k) => cl.assign.set(ci, byVert[k]));
      let sum = 0;
      sizes.forEach((s, i) => {
        const a = slotA[cl.assign.get(i)];
        sum += GAP + s.w * Math.abs(Math.sin(a)) + s.h * Math.abs(Math.cos(a));
      });
      // 2% breathing room over the theoretical min (sum/ARC).
      cl.rC = sum / ARC * 1.02 + 18;
      fhMax = Math.max(fhMax, ...sizes.map(s => s.h));
    }
    // Hub distance per cluster: the innermost ring cards sit ~1 card-height
    // from the central node. Big enclosing circle (containment reference).
    let R = 0;
    for (const cl of clusters) {
      const H = cl.rC + fhMax / 2 + 35;
      R = Math.max(R, H + cl.rC + fhMax / 2 + 50);
    }
    R = Math.min(3400, R);
    const rC = Math.max(...clusters.map(c => c.rC));
    this.yinyang = { R, rC };

    // Horizontal taiji: Coolify hub LEFT, Xen hub RIGHT. Both fans face the
    // CENTER: the angular gap points inward, toward the root.
    const dots = [
      { cl: clusters[0], x: -(clusters[0].rC + fhMax / 2 + 35), y: 0, gap: 0 },          // gap faces right (toward center)
      { cl: clusters[1], x: +(clusters[1].rC + fhMax / 2 + 35), y: 0, gap: Math.PI },    // gap faces left (toward center)
    ];
    this.yinyang.dots = dots.map(d => ({ x: d.x, y: d.y, r: d.cl.rC }));

    const taken = [];
    let placed = false;
    if (root) {
      const rc = this.cardFor(root);
      root.x = 0; root.y = 0; placed = true;
      taken.push({ x: 0, y: 0, w: rc.w, h: rc.h });
      // Standalone services (leaves) sit right beside the root, like in the
      // user's sketch — not in a row under the whole circle. They are added
      // to `taken` first so rim cards dodge them.
      let lx = rc.w / 2 + 30;
      for (const k of leaves) {
        const kc = this.cardFor(k);
        if (Number.isNaN(k.x)) { k.x = lx + kc.w / 2; k.y = 0; placed = true; }
        taken.push({ x: k.x, y: k.y, w: kc.w, h: kc.h });
        lx += kc.w + GAP;
      }
    }
    for (const d of dots) {
      if (Number.isNaN(d.cl.node.x)) { d.cl.node.x = d.x; d.cl.node.y = d.y; placed = true; }
      const hc = this.cardFor(d.cl.node);
      taken.push({ x: d.x, y: d.y, w: hc.w, h: hc.h });
      d.cl.ch.forEach((c, j) => {
        if (!Number.isNaN(c.x)) return;
        const cs = this.cardFor(c);
        // Uniform slot angle from the width-optimal assignment.
        let a = d.cl.slotA[d.cl.assign.get(j)];
        let r = d.cl.rC;
        let x = d.x + Math.cos(a) * r, y = d.y + Math.sin(a) * r;
        // Never let a card crowd the root: keep this far from the origin.
        const minOrigin = (root ? this.cardFor(root).h / 2 : 0) + cs.h / 2 + 8;
        const hits = (xx, yy) => taken.some(p =>
          Math.abs(xx - p.x) < (cs.w + p.w) / 2 + GAP &&
          Math.abs(yy - p.y) < (cs.h + p.h) / 2 + GAP);
        for (let attempt = 0; attempt < 30; attempt++) {
          // 1) radial: outward first, then inward (away from the root side)
          let done = false;
          for (const rr of [r + 10, r - 10]) {
            if (rr < d.cl.rC - 260) continue;
            const xx = d.x + Math.cos(a) * rr, yy = d.y + Math.sin(a) * rr;
            if (Math.hypot(xx, yy) < minOrigin) continue;
            if (!hits(xx, yy)) { x = xx; y = yy; r = rr; done = true; break; }
          }
          if (done) break;
          // 2) fallback: slide along the ring
          const dir = attempt % 2 === 0 ? 1 : -1;
          a += dir * 0.05 * (Math.floor(attempt / 2) + 1);
          x = d.x + Math.cos(a) * r; y = d.y + Math.sin(a) * r;
        }
        c.x = x; c.y = y;
        taken.push({ x, y, w: cs.w, h: cs.h });
        placed = true;
      });
    }

    if (placed) { this.fitView(); }
  }

  /** Switch layout mode; each mode keeps its own saved positions. */
  setMode(mode) {
    if (mode === this.mode) return;
    this.mode = mode;
    this._savedLayout = this.readSavedLayout();
    for (const n of this.nodes) {
      const s = this._savedLayout[n.id];
      if (s) { n.x = s[0] * 1000; n.y = s[1] * 1000; } else { n.x = NaN; n.y = NaN; }
    }
    this.cardCache.clear();
    this.autoLayout(this.buildChildren());
    this.markDirty();
  }

  /** children map keyed by parent id, pointing at live node objects. */
  buildChildren() {
    const root = this.nodes.find(n => n.isRoot) || this.nodes[0];
    const rootId = root ? root.id : null;
    const children = new Map();
    for (const n of this.nodes) {
      if (!root || n.id === rootId) continue;
      const p = n.parent || rootId;
      if (!children.has(p)) children.set(p, []);
      children.get(p).push(n);
    }
    return children;
  }

  /** Zoom/pan so that every card is visible (used after auto layout). */
  fitView() {
    if (!this.nodes.length) return;
    const w = this.canvas.width / (this.dpr || 1);
    const h = this.canvas.height / (this.dpr || 1);
    let minX = Infinity, minY = Infinity, maxX = -Infinity, maxY = -Infinity;
    for (const n of this.nodes) {
      const card = this.cardFor(n);
      minX = Math.min(minX, n.x - card.w / 2);
      maxX = Math.max(maxX, n.x + card.w / 2);
      minY = Math.min(minY, n.y - card.h / 2);
      maxY = Math.max(maxY, n.y + card.h / 2);
    }
    const pad = 60;
    // Readability floor: the on-screen name must stay >= ~24pt (32px),
    // i.e. scale >= 32/FONT_NAME_PX. If the map doesn't fit at that scale
    // (e.g. 47 cards on the yin-yang rim), show it as large as readable
    // and let the user pan/zoom for the rest.
    // Readability floor applies ONLY to yin-yang (its rim is huge); tree and
    // circles must show everything at once, however small that gets.
    const readable = this.mode === 'yinyang' ? 0.9 : 0;
    const scale = Math.min(1.25, Math.max(readable,
      Math.min(w / (maxX - minX + pad * 2), h / (maxY - minY + pad * 2))));
    this.cam = {
      scale,
      x: (minX + maxX) / 2,
      y: (minY + maxY) / 2,
    };
    this.markDirty();
  }

  resetLayout() {
    this._manualPos = new Set();
    try { localStorage.removeItem(this.layoutStoreKey()); } catch { /* ignore */ }
    for (const n of this.nodes) { n.x = NaN; n.y = NaN; }
    this.cam = { x: 0, y: 0, scale: 1 };
    this.autoLayout(this.buildChildren());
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

  /** Layout storage key is per layout mode (tree and circles keep their own). */
  layoutStoreKey() { return this.opts.layoutKey + ':' + this.mode; }

  readSavedLayout() {
    try {
      return JSON.parse(localStorage.getItem(this.layoutStoreKey()) || '{}');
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
      // Persist ONLY manually dragged cards. Auto-computed positions must
      // never be stored, or stale geometry would block future layout updates.
      const out = {};
      for (const n of this.nodes) {
        if (this._manualPos.has(n.id) && Number.isFinite(n.x)) {
          out[n.id] = [Math.round(n.x) / 1000, Math.round(n.y) / 1000];
        }
      }
      try { localStorage.setItem(this.layoutStoreKey(), JSON.stringify(out)); } catch { /* ignore */ }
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
        this._manualPos.add(this._dragNode.id);
        this.saveLayout();
        this.markDirty();
      } else {
        this.cam.x -= dx / this.cam.scale;
        this.cam.y -= dy / this.cam.scale;
        this.markDirty();
      }
    });
    const up = e => {
      this.pointers.delete(e.pointerId);
      this.pinchDist = 0;
      if (this._dragStart && !this._dragStart.moved) {
        const hit = this.hitTest(e.offsetX, e.offsetY);
        if (hit) {
          const href = this.linkAt(hit, e.offsetX, e.offsetY);
          if (href) {
            window.open(href, '_blank', 'noopener');
          } else {
            this.opts.onNodeClick(hit.id);
          }
        }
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

  /** href of the link under screen point (px, py), or null. */
  linkAt(node, px, py) {
    const card = this.cardFor(node);
    if (!card.links || !card.links.length) return null;
    const w = this.canvas.width / this.dpr, h = this.canvas.height / this.dpr;
    const wx = (px - w / 2) / this.cam.scale + this.cam.x;
    const wy = (py - h / 2) / this.cam.scale + this.cam.y;
    const lx = wx - (node.x - card.w / 2), ly = wy - (node.y - card.h / 2);
    for (const L of card.links) {
      if (lx >= L.x && lx <= L.x + L.w && ly >= L.y && ly <= L.y + L.h) return L.href;
    }
    return null;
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
  /** Mode-aware fonts: yin-yang uses the compact name font. */
  fontFor(style) {
    if (this.mode === 'yinyang') {
      return style === 'name' ? YIN_FONT_NAME : FONT_DIM;
    }
    return style === 'name' ? FONT_NAME : FONT_DIM;
  }

  cardLines(n, compact = false) {
    const lines = [{ text: n.name || n.id, style: 'name' }];
    if (compact) return lines; // yin-yang rim: name only, to keep R small
    // Platform instance (Coolify/Xen group cards): domain as a link plus
    // the polling address underneath.
    if (n.platform_url) {
      lines.push({ text: hostOf(n.platform_url), style: 'link', href: stripPort(n.platform_url) });
      lines.push({ text: n.platform_url, style: 'dim' });
    }
    if (n.external_url) {
      // Domain only, no internal port (services are behind 80/443).
      lines.push({ text: hostOf(n.external_url), style: 'link', href: stripPort(n.external_url) });
    }
    if (n.internal_address) {
      // IPv4 blocks are clickable too: open http://<ip[:port]> in a new tab.
      lines.push({ text: n.internal_address, style: 'link', href: httpLink(n.internal_address) });
    }
    return lines;
  }

  /** Offscreen card image (text only; lamp drawn live). Cached per node. */
  /** Card metrics; yin-yang uses tighter padding so the rings stay compact. */
  cardMetrics() {
    if (this.mode === 'yinyang') {
      return { padX: 13, padY: 10, lineH: 30, lampR: 8, lampGap: 10, radius: CARD.radius };
    }
    return CARD;
  }

  cardFor(n) {
    // The yin-yang rim shows name-only cards so the circle stays compact.
    const compact = this.mode === 'yinyang';
    const key = n.id + '|' + (compact ? 'c' : (n.external_url || '') + '|' + (n.internal_address || '') + '|' + (n.platform_url || ''));
    let cached = this.cardCache.get(key);
    if (cached) return cached;
    const dpr = this.dpr || 1;
    const lines = this.cardLines(n, compact);
    const meas = document.createElement('canvas').getContext('2d');
    let textW = 0;
    for (const ln of lines) {
      meas.font = this.fontFor(ln.style);
      textW = Math.max(textW, Math.ceil(meas.measureText(ln.text).width));
    }
    const nameFont = this.fontFor('name');
    const M = this.cardMetrics();
    const lampW = M.lampR * 2 + M.lampGap;
    const w = M.padX * 2 + textW + lampW;
    const h = M.padY * 2 + lines.length * M.lineH;
    // Clickable link regions in card-local coordinates.
    const links = [];

    const img = document.createElement('canvas');
    img.width = Math.ceil(w * dpr);
    img.height = Math.ceil(h * dpr);
    const g = img.getContext('2d');
    g.scale(dpr, dpr);
    g.textBaseline = 'middle';
    lines.forEach((ln, i) => {
      const y = M.padY + i * M.lineH + M.lineH / 2;
      g.font = (compact && ln.style === 'name') ? nameFont : this.fontFor(ln.style);
      const isLink = ln.style === 'link' && ln.href;
      g.fillStyle = isLink ? '#58a6ff' : (ln.style === 'name' ? '#e6edf3' : '#8b949e');
      g.fillText(ln.text, M.padX, y);
      if (isLink) {
        // Underline + clickable region for the whole row band.
        const tw = Math.ceil(g.measureText(ln.text).width);
        g.fillRect(M.padX, y + 8, tw, 1.5);
        links.push({ x: M.padX - 4, y: M.padY + i * M.lineH, w: tw + 8, h: M.lineH, href: ln.href });
      }
    });
    cached = { img, w, h, links };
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

    // No decorative background circles — only cards + edges (user's choice).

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
      const M = this.cardMetrics();
      const lx = x + card.w - M.padX - M.lampR;
      const ly = y + M.padY + M.lampR;
      ctx.beginPath();
      ctx.arc(lx, ly, M.lampR, 0, 2 * Math.PI);
      ctx.fillStyle = color;
      ctx.fill();
      // Subtle ring for readability on the dark card.
      ctx.beginPath();
      ctx.arc(lx, ly, M.lampR + 1.5, 0, 2 * Math.PI);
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