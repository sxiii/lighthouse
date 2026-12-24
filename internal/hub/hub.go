// Package hub implements bounded SSE broadcast hubs with replay.
// Two independent hubs exist: public and admin. Events are serialized once
// per publish; slow clients are disconnected instead of blocking.
package hub

import (
	"fmt"
	"sync"
)

const replayBuffer = 64

type frame struct {
	seq  uint64
	data []byte // fully formatted SSE frame
}

type client struct {
	id uint64
	ch chan []byte
}

// Hub fans out SSE frames to subscribed clients.
type Hub struct {
	mu         sync.Mutex
	clients    map[uint64]*client
	replay     []frame
	replayNext int
	seq        uint64
	seqCounter uint64
	maxClients int
}

// New creates a hub rejecting more than maxClients concurrent clients.
func New(maxClients int) *Hub {
	return &Hub{
		clients:    make(map[uint64]*client),
		replay:     make([]frame, replayBuffer),
		maxClients: maxClients,
	}
}

// Publish formats and broadcasts one event; returns its sequence id.
func (h *Hub) Publish(event string, data []byte) uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seq++
	f := frame{
		seq:  h.seq,
		data: []byte(fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", h.seq, event, data)),
	}
	h.replay[h.replayNext%replayBuffer] = f
	h.replayNext++

	for id, c := range h.clients {
		select {
		case c.ch <- f.data:
		default:
			// Slow client: disconnect rather than block the broadcast.
			delete(h.clients, id)
			close(c.ch)
		}
	}
	return h.seq
}

// Subscribe registers a client. If lastSeq is within the replay window the
// missed frames are queued; otherwise snapshot is true and the caller must
// send a fresh snapshot first.
func (h *Hub) Subscribe(lastSeq uint64) (id uint64, ch <-chan []byte, snapshot bool, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.clients) >= h.maxClients {
		return 0, nil, false, false
	}
	h.seqCounter++
	id = h.seqCounter
	c := &client{id: id, ch: make(chan []byte, 8)}
	h.clients[id] = c

	snapshot = true
	if lastSeq > 0 && lastSeq < h.seq {
		// Replay frames newer than lastSeq, if still buffered.
		oldest := uint64(0)
		if uint64(h.replayNext) > replayBuffer {
			oldest = uint64(h.replayNext - replayBuffer)
		}
		if lastSeq >= oldest {
			snapshot = false
			for _, f := range h.replay {
				if f.seq != 0 && f.seq > lastSeq {
					select {
					case c.ch <- f.data:
					default:
					}
				}
			}
		}
	}
	return id, c.ch, snapshot, true
}

// Unsubscribe removes a client.
func (h *Hub) Unsubscribe(id uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c, ok := h.clients[id]; ok {
		delete(h.clients, id)
		close(c.ch)
	}
}

// CloseAll disconnects every client (used on admin logout/expiry).
func (h *Hub) CloseAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, c := range h.clients {
		delete(h.clients, id)
		close(c.ch)
	}
}

// Clients returns the current client count.
func (h *Hub) Clients() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients)
}
