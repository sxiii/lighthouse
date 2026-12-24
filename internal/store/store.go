// Package store holds live monitoring state in memory: latest status per
// node plus a ring buffer of latency points. SQLite persistence and sessions
// are added on top in stage 3.
package store

import (
	"math"
	"sync"
	"time"
)

// Status is the node status code used in the SSE protocol
// (delta events carry [code, latencyMs]).
type Status int

const (
	Unknown Status = iota
	Up
	Degraded
	Down
	Paused
	Discovered
)

func (s Status) String() string {
	switch s {
	case Up:
		return "up"
	case Degraded:
		return "degraded"
	case Down:
		return "down"
	case Paused:
		return "paused"
	case Discovered:
		return "discovered"
	default:
		return "unknown"
	}
}

// Ring is a fixed-size ring buffer of latency samples in milliseconds.
// NaN marks "no successful sample". Reads produce a fresh slice; writes
// never allocate.
type Ring struct {
	buf    []float32
	next   int
	filled int
}

// NewRing creates a ring with n slots.
func NewRing(n int) *Ring {
	if n < 1 {
		n = 1
	}
	buf := make([]float32, n)
	for i := range buf {
		buf[i] = float32(math.NaN())
	}
	return &Ring{buf: buf}
}

// Push appends one sample (ms; negative means "no sample" -> NaN).
func (r *Ring) Push(ms float32) {
	if ms < 0 {
		ms = float32(math.NaN())
	}
	r.buf[r.next] = ms
	r.next = (r.next + 1) % len(r.buf)
	if r.filled < len(r.buf) {
		r.filled++
	}
}

// Snapshot copies the buffer oldest -> newest, padding the front with NaN
// when fewer samples than capacity were pushed.
func (r *Ring) Snapshot() []float32 {
	out := make([]float32, len(r.buf))
	n := r.filled
	for i := 0; i < len(out)-n; i++ {
		out[i] = float32(math.NaN())
	}
	start := (r.next - n + len(r.buf)) % len(r.buf)
	for i := 0; i < n; i++ {
		out[len(out)-n+i] = r.buf[(start+i)%len(r.buf)]
	}
	return out
}

// Len returns how many real samples were pushed.
func (r *Ring) Len() int { return r.filled }

// Snap is an immutable view of a node's live state.
type Snap struct {
	Status    Status
	LatencyMS int64
	LastCheck time.Time
	History   []float32
}

// Store is the in-memory monitoring state, safe for concurrent use.
type Store struct {
	mu      sync.RWMutex
	states  map[string]*nodeState
	history int
}

type nodeState struct {
	status    Status
	latencyMS int64
	lastCheck time.Time
	ring      *Ring
}

// New creates a store with ring buffers of historyPoints samples.
func New(historyPoints int) *Store {
	return &Store{
		states:  make(map[string]*nodeState),
		history: historyPoints,
	}
}

// Ensure creates state for id if missing and returns the ring.
func (s *Store) Ensure(id string) *Ring {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensureLocked(id)
}

func (s *Store) ensureLocked(id string) *Ring {
	if ns, ok := s.states[id]; ok {
		return ns.ring
	}
	ns := &nodeState{status: Unknown, ring: NewRing(s.history)}
	s.states[id] = ns
	return ns.ring
}

// Update records a check outcome. latencyMS < 0 means "no sample".
func (s *Store) Update(id string, st Status, latencyMS int64, t time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ns := s.states[id]
	if ns == nil {
		ns = &nodeState{status: Unknown, ring: NewRing(s.history)}
		s.states[id] = ns
	}
	ns.status = st
	ns.latencyMS = latencyMS
	ns.lastCheck = t
	lat := float32(latencyMS)
	if latencyMS < 0 {
		lat = float32(math.NaN())
	}
	ns.ring.Push(lat)
}

// Snapshot returns immutable states for all known nodes.
func (s *Store) Snapshot() map[string]Snap {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]Snap, len(s.states))
	for id, ns := range s.states {
		out[id] = Snap{
			Status:    ns.status,
			LatencyMS: ns.latencyMS,
			LastCheck: ns.lastCheck,
			History:   ns.ring.Snapshot(),
		}
	}
	return out
}

// Get returns the current state of one node.
func (s *Store) Get(id string) (Snap, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ns, ok := s.states[id]
	if !ok {
		return Snap{}, false
	}
	return Snap{Status: ns.status, LatencyMS: ns.latencyMS, LastCheck: ns.lastCheck, History: ns.ring.Snapshot()}, true
}

// SyncIDs prunes state for nodes no longer present in the config.
func (s *Store) SyncIDs(live map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.states {
		if !live[id] {
			delete(s.states, id)
		}
	}
}
