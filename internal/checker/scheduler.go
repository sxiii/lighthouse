package checker

import (
	"context"
	"log/slog"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"svcmap/internal/config"
	"svcmap/internal/store"
)

// DefaultWorkers is the worker pool size. Big enough that a full sweep of
// ~100 nodes runs in parallel (each check also spawns per-endpoint goroutines
// with a short timeout), so the whole map refreshes in a few seconds.
const DefaultWorkers = 96

// Scheduler runs periodic checks for all config nodes with a bounded
// worker pool and per-node start jitter.
type Scheduler struct {
	cfgFn   func() *config.Config
	st      *store.Store
	workers int
	tick    time.Duration // scheduling tick; shortened in tests

	jobs chan func()

	mu      sync.Mutex
	next    map[string]time.Time
	fails   map[string]int
	paused  map[string]bool
	extraFn func() []config.Node // ephemeral nodes (discovered services)

	checksDone atomic.Int64
	dropped    atomic.Int64
}

// New creates a scheduler. cfgFn must return the current config snapshot.
func New(cfgFn func() *config.Config, st *store.Store, workers int) *Scheduler {
	if workers <= 0 {
		workers = DefaultWorkers
	}
	return &Scheduler{
		cfgFn:   cfgFn,
		st:      st,
		workers: workers,
		tick:    time.Second,
		jobs:    make(chan func(), workers*4),
		next:    make(map[string]time.Time),
		fails:   make(map[string]int),
		paused:  make(map[string]bool),
	}
}

// SetExtraProvider registers a source of ephemeral probe nodes — typically
// services found by auto-discovery. They are checked alongside configured
// nodes; manual config always wins on ID collisions.
func (c *Scheduler) SetExtraProvider(fn func() []config.Node) {
	c.mu.Lock()
	c.extraFn = fn
	c.mu.Unlock()
}

// probeNodes returns configured nodes plus any extra provider nodes.
func (c *Scheduler) probeNodes(cfg *config.Config) []config.Node {
	nodes := cfg.Nodes
	c.mu.Lock()
	extraFn := c.extraFn
	c.mu.Unlock()
	if extraFn == nil {
		return nodes
	}
	// Copy first: never append into the config snapshot's own array.
	out := append([]config.Node(nil), nodes...)
	seen := make(map[string]bool, len(out))
	for i := range out {
		seen[out[i].ID] = true
	}
	for _, n := range extraFn() {
		if n.ID != "" && !seen[n.ID] {
			seen[n.ID] = true
			out = append(out, n)
		}
	}
	return out
}

// Run blocks, driving the worker pool and the scheduling loop.
func (c *Scheduler) Run(ctx context.Context) {
	for i := 0; i < c.workers; i++ {
		go c.worker(ctx)
	}
	ticker := time.NewTicker(c.tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			c.schedule(ctx, now)
		}
	}
}

func (c *Scheduler) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-c.jobs:
			job()
		}
	}
}

func (c *Scheduler) schedule(ctx context.Context, now time.Time) {
	cfg := c.cfgFn()
	// Keep probe DNS settings in sync with the current config.
	SetDNS(cfg.Settings.DNSServer, cfg.Settings.DNSOverrides)
	nodes := c.probeNodes(cfg)
	live := make(map[string]bool, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		live[n.ID] = true

		if c.IsPaused(n.ID) {
			c.st.Update(n.ID, store.Paused, -1, now)
			continue
		}

		interval := n.EffectiveInterval(cfg.Settings)
		c.mu.Lock()
		nxt, ok := c.next[n.ID]
		if !ok {
			// Start stagger: all nodes get their FIRST check almost
			// immediately (spread over ≤3s) so the whole map turns green or
			// red within seconds of startup — not spread over one interval.
			stagger := interval
			if max := 3 * time.Second; stagger > max {
				stagger = max
			}
			c.next[n.ID] = now.Add(time.Duration(rand.Int63n(int64(stagger)) + 1))
			c.mu.Unlock()
			continue
		}
		if now.Before(nxt) {
			c.mu.Unlock()
			continue
		}
		c.next[n.ID] = now.Add(interval)
		c.mu.Unlock()

		job := func() { c.checkNode(ctx, cfg, n, now) }
		select {
		case c.jobs <- job:
		default:
			// Pool saturated: retry on the next tick.
			c.dropped.Add(1)
			c.mu.Lock()
			c.next[n.ID] = now.Add(time.Second)
			c.mu.Unlock()
		}
	}
	c.st.SyncIDs(live)
	c.mu.Lock()
	for id := range c.next {
		if !live[id] {
			delete(c.next, id)
			delete(c.fails, id)
			delete(c.paused, id)
		}
	}
	c.mu.Unlock()
}

// endpointOutcome pairs a probe result with which endpoint produced it.
type endpointOutcome struct {
	side string // "external" | "internal" | ""
	res  ProbeResult
}

// checkNode probes a node and records the outcome into the store.
func (c *Scheduler) checkNode(ctx context.Context, cfg *config.Config, n *config.Node, now time.Time) {
	if c.IsPaused(n.ID) {
		return
	}
	outcomes := c.probeNode(ctx, n, cfg.Settings.Timeout.Duration)
	c.mu.Lock()
	prevFails := c.fails[n.ID]
	c.mu.Unlock()
	st, fails := c.decide(n, outcomes, cfg.Settings, prevFails)
	lat := int64(-1)
	if st == store.Up || st == store.Degraded {
		lat = bestLatencyMS(outcomes)
	}
	c.st.Update(n.ID, st, lat, now)
	c.mu.Lock()
	c.fails[n.ID] = fails
	c.mu.Unlock()
	c.checksDone.Add(1)
	slog.Debug("check done", "node", n.ID, "status", st.String(), "latency_ms", lat, "fails", fails)
}

// probeNode runs the endpoint checks; both endpoints run in parallel.
func (c *Scheduler) probeNode(ctx context.Context, n *config.Node, timeout time.Duration) []endpointOutcome {
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out []endpointOutcome
		one = func(side string, ep *config.Endpoint) {
			defer wg.Done()
			res := ProbeEndpoint(ctx, ep, timeout)
			mu.Lock()
			out = append(out, endpointOutcome{side: side, res: res})
			mu.Unlock()
		}
	)
	if n.External != nil && n.Internal != nil {
		wg.Add(2)
		go one("external", n.External)
		go one("internal", n.Internal)
	} else if n.External != nil {
		wg.Add(1)
		go one("external", n.External)
	} else if n.Internal != nil {
		wg.Add(1)
		go one("internal", n.Internal)
	}
	// Extra addresses (e.g. a host's IPv6 alongside IPv4) are probed with
	// the internal endpoint's check type.
	if n.Internal != nil {
		for _, ea := range n.ExtraAddr {
			ep := *n.Internal
			ep.Address = ea
			wg.Add(1)
			go one("internal", &ep)
		}
	}
	wg.Wait()
	return out
}

// decide applies the status rules:
//   - down only after fail_threshold consecutive failures (dual nodes: only
//     when BOTH endpoints failed in the same round);
//   - degraded when slower than degraded_ms, one of two endpoints failed, or
//     a TLS certificate expires within certWarn;
//   - no-capability results (ICMP without CAP_NET_RAW) map to unknown and
//     never count as failures.
func (c *Scheduler) decide(n *config.Node, outcomes []endpointOutcome, s config.Settings, fails int) (store.Status, int) {
	dual := len(outcomes) == 2
	okCount, noCapOnly := 0, true
	latOK := int64(-1)
	certSoon := false
	for _, o := range outcomes {
		if o.res.OK {
			okCount++
			noCapOnly = false
			ms := o.res.Latency.Milliseconds()
			if latOK < 0 || ms < latOK {
				latOK = ms
			}
			if !o.res.CertExpiry.IsZero() && time.Until(o.res.CertExpiry) < certWarn {
				certSoon = true
			}
		} else if !o.res.NoCap {
			noCapOnly = false
		}
	}

	prev := store.Unknown
	if snap, found := c.st.Get(n.ID); found {
		prev = snap.Status
	}

	switch {
	case noCapOnly:
		return store.Unknown, 0
	case okCount == 0:
		fails++
		if fails >= s.FailThreshold {
			return store.Down, fails
		}
		if prev == store.Unknown {
			// Never seen alive: mark red right away so the first sweep
			// turns every host green or red within seconds.
			return store.Down, fails
		}
		if prev == store.Down {
			return prev, fails
		}
		return prev, fails
	case n.AnyOK && okCount > 0:
		// Multi-address host (IPv4+IPv6): any reachable address is green.
		return store.Up, 0
	case dual && okCount == 1:
		// One of two endpoints failed.
		return store.Degraded, 0
	default:
		slow := s.DegradedMS > 0 && latOK > int64(s.DegradedMS)
		if slow || certSoon {
			return store.Degraded, 0
		}
		return store.Up, 0
	}
}

func bestLatencyMS(outcomes []endpointOutcome) int64 {
	best := int64(-1)
	for _, o := range outcomes {
		if !o.res.OK {
			continue
		}
		ms := o.res.Latency.Milliseconds()
		if best < 0 || ms < best {
			best = ms
		}
	}
	return best
}

// ProbeEndpoint runs a single endpoint check (used by the scheduler and by
// admin manual probes).
func ProbeEndpoint(ctx context.Context, ep *config.Endpoint, timeout time.Duration) ProbeResult {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var (
		res ProbeResult
		err error
	)
	switch ep.Check.Type {
	case "http":
		url := ep.URL
		if url == "" {
			url = "http://" + ep.Address
		}
		res, err = ProbeHTTP(cctx, url, timeout, ep.Check.ExpectStatus)
	case "tcp":
		addr := ep.Address
		if addr == "" && ep.URL != "" {
			addr = ep.URL
		}
		res, err = ProbeTCP(cctx, addr, timeout)
	case "icmp":
		target := ep.Address
		if target == "" {
			target = ep.URL
		}
		res, err = ProbeICMP(cctx, target, timeout)
	default:
		err = context.DeadlineExceeded
	}
	if err != nil && !res.OK {
		slog.Debug("probe failed", "type", ep.Check.Type, "err", err)
	}
	return res
}

// ForceRepoll resets every node's next-check time so the next tick (<=1s)
// re-polls ALL nodes immediately, in parallel.
func (c *Scheduler) ForceRepoll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.next {
		c.next[id] = time.Time{}
	}
}

// SetPaused pauses or resumes a node; paused nodes report status Paused and
// are not checked.
func (c *Scheduler) SetPaused(id string, paused bool) {
	c.mu.Lock()
	if paused {
		c.paused[id] = true
	} else {
		delete(c.paused, id)
		delete(c.fails, id)
	}
	c.mu.Unlock()
	if !paused {
		c.mu.Lock()
		delete(c.next, id) // force immediate recheck with fresh jitter
		c.mu.Unlock()
	}
}

// IsPaused reports whether a node is paused.
func (c *Scheduler) IsPaused(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paused[id]
}

// Stats returns counters for load tests and metrics.
func (c *Scheduler) Stats() (done, dropped int64) {
	return c.checksDone.Load(), c.dropped.Load()
}
