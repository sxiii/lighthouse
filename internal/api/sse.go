package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"gopkg.in/yaml.v3"

	"svcmap/internal/config"
)

func yamlMarshal(c *config.Config) ([]byte, error) { return yaml.Marshal(c) }

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		slog.Error("json marshal", "err", err)
		return []byte("{}")
	}
	return b
}

func writeSSE(w io.Writer, event string, data []byte) {
	_, _ = io.WriteString(w, "event: "+event+"\ndata: ")
	_, _ = w.Write(data)
	_, _ = io.WriteString(w, "\n\n")
}

// handleStream serves the SSE stream; the role is determined once at
// connect time (public slice vs full slice).
func (a *App) handleStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, `{"error":"streaming unsupported"}`, http.StatusInternalServerError)
		return
	}
	admin := a.roleOf(r) == RoleAdmin
	h := a.pubHub
	if admin {
		h = a.adminHub
	}
	if h.Clients() >= sseMaxClients {
		http.Error(w, `{"error":"too many SSE connections"}`, http.StatusServiceUnavailable)
		return
	}

	lastSeq := uint64(0)
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		lastSeq, _ = strconv.ParseUint(v, 10, 64)
	}
	id, ch, snapshot, ok := h.Subscribe(lastSeq)
	if !ok {
		http.Error(w, `{"error":"too many SSE connections"}`, http.StatusServiceUnavailable)
		return
	}
	defer h.Unsubscribe(id)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	if snapshot {
		writeSSE(w, "snapshot", a.snapshotPayload(admin))
		flusher.Flush()
	}

	hb := time.NewTicker(25 * time.Second)
	defer hb.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case f, open := <-ch:
			if !open {
				return // hub disconnected us (slow client or logout)
			}
			_, _ = w.Write(f)
			flusher.Flush()
		case <-hb.C:
			_, _ = io.WriteString(w, ": hb\n\n")
			flusher.Flush()
		}
	}
}

// snapshotPayload returns the full status snapshot for the SSE 'snapshot'
// event. Public snapshots are served from the pre-serialized cache.
func (a *App) snapshotPayload(admin bool) []byte {
	if admin {
		cfg := a.cfgFn()
		topo := buildAdminTopology(cfg, a.st.Snapshot(), a.pausedSet(), a.hiddenSet())
		topo.Nodes = append(topo.Nodes, a.discoveredAdminNodes(cfg)...)
		return mustJSON(topo)
	}
	if p := a.PublicSnapshot(); len(p) > 0 {
		return p
	}
	return mustJSON(buildPublicTopology(a.cfgFn(), a.st.Snapshot()))
}

// RunPublisher diffs store state once per second, broadcasts delta events to
// both hubs (serialized once per hub) and refreshes the cached public
// snapshot. Blocks until ctx is cancelled.
func (a *App) RunPublisher(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	type last struct {
		status int
		ms     int64
	}
	prev := make(map[string]last)

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			states := a.st.Snapshot()
			cfg := a.cfgFn()

			publicIDs := make(map[string]bool, len(cfg.Nodes))
			for i := range cfg.Nodes {
				if cfg.Nodes[i].Public {
					publicIDs[cfg.Nodes[i].ID] = true
				}
			}

			// Keep the public snapshot pre-serialized for SSE connects.
			a.SetPublicSnapshot(mustJSON(buildPublicTopology(cfg, states)))

			var adminN, pubN map[string][2]int64
			for id, snap := range states {
				l := last{status: int(snap.Status), ms: snap.LatencyMS}
				if p, ok := prev[id]; ok && p == l {
					continue
				}
				prev[id] = l
				if adminN == nil {
					adminN = make(map[string][2]int64)
				}
				adminN[id] = [2]int64{int64(snap.Status), snap.LatencyMS}
				if publicIDs[id] {
					if pubN == nil {
						pubN = make(map[string][2]int64)
					}
					pubN[id] = adminN[id]
				}
			}
			for id := range prev {
				if _, ok := states[id]; !ok {
					delete(prev, id)
				}
			}

			if len(adminN) > 0 {
				payload := mustJSON(deltaEvent{T: now.Unix(), N: adminN})
				a.adminHub.Publish("delta", payload)
				a.clientHub.Publish("delta", payload)
			}
			if len(pubN) > 0 {
				a.pubHub.Publish("delta", mustJSON(deltaEvent{T: now.Unix(), N: pubN}))
			}
		}
	}
}
