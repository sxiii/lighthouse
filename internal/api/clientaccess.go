package api

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"svcmap/internal/auth"
)

// handleIssueToken creates a scoped client access token (admin only).
// The raw token is returned exactly once; only its hash is stored.
func (a *App) handleIssueToken(w http.ResponseWriter, r *http.Request) {
	body, err := readJSON(r, 4096)
	if err != nil {
		http.Error(w, `{"error":"bad body"}`, http.StatusBadRequest)
		return
	}
	var req struct {
		Label   string   `json:"label"`
		NodeIDs []string `json:"node_ids"`
		TTLHrs  int      `json:"ttl_hours"`
	}
	if err := json.Unmarshal(body, &req); err != nil || len(req.NodeIDs) == 0 {
		http.Error(w, `{"error":"node_ids required"}`, http.StatusBadRequest)
		return
	}
	known := map[string]bool{}
	for i := range a.cfgFn().Nodes {
		known[a.cfgFn().Nodes[i].ID] = true
	}
	for _, id := range req.NodeIDs {
		if !known[id] {
			http.Error(w, `{"error":"unknown node `+id+`"}`, http.StatusBadRequest)
			return
		}
	}
	raw, hash, err := auth.NewToken()
	if err != nil {
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}
	var expires sql.NullInt64
	if req.TTLHrs > 0 {
		expires = sql.NullInt64{Int64: time.Now().Add(time.Duration(req.TTLHrs) * time.Hour).Unix(), Valid: true}
	}
	_, err = a.database.Exec(
		`INSERT INTO access_tokens (token_hash, label, scope_node_ids, expires_at) VALUES (?, ?, ?, ?)`,
		hash, req.Label, strings.Join(req.NodeIDs, ","), expires)
	if err != nil {
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"token": raw, "hash": hash, "scope": req.NodeIDs})
}

func (a *App) handleListTokens(w http.ResponseWriter, _ *http.Request) {
	rows, err := a.database.Query(`SELECT token_hash, label, scope_node_ids, expires_at FROM access_tokens`)
	if err != nil {
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type entry struct {
		Hash    string   `json:"hash"`
		Label   string   `json:"label"`
		Scope   []string `json:"scope"`
		Expires *int64   `json:"expires_at,omitempty"`
	}
	out := []entry{}
	for rows.Next() {
		var h, label, scope string
		var expires sql.NullInt64
		if err := rows.Scan(&h, &label, &scope, &expires); err != nil {
			continue
		}
		e := entry{Hash: h, Label: label, Scope: splitCSV(scope)}
		if expires.Valid {
			e.Expires = &expires.Int64
		}
		out = append(out, e)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (a *App) handleRevokeToken(w http.ResponseWriter, r *http.Request) {
	_, err := a.database.Exec(`DELETE FROM access_tokens WHERE token_hash = ?`, r.PathValue("hash"))
	if err != nil {
		http.Error(w, `{"error":"internal"}`, http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// clientScope resolves a raw client token to its allowed node ids.
func (a *App) clientScope(raw string) (map[string]bool, bool) {
	sum := sha256.Sum256([]byte(raw))
	hash := hex.EncodeToString(sum[:])
	var scope string
	var expires sql.NullInt64
	err := a.database.QueryRow(
		`SELECT scope_node_ids, expires_at FROM access_tokens WHERE token_hash = ?`, hash).
		Scan(&scope, &expires)
	if err != nil {
		return nil, false
	}
	if expires.Valid && expires.Int64 < time.Now().Unix() {
		return nil, false
	}
	ids := map[string]bool{}
	for _, id := range splitCSV(scope) {
		ids[id] = true
	}
	return ids, len(ids) > 0
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := parts[:0]
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// handleClientTopology serves /c/{token}: only the permitted nodes plus
// ancestor placeholders (no data for placeholders).
func (a *App) handleClientTopology(w http.ResponseWriter, r *http.Request) {
	scope, ok := a.clientScope(r.PathValue("token"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	cfg := a.cfgFn()
	states := a.st.Snapshot()

	// Ancestors of scoped nodes.
	parentOf := map[string]string{}
	for i := range cfg.Nodes {
		parentOf[cfg.Nodes[i].ID] = parentOrRoot(&cfg.Nodes[i], cfg.Root.ID)
	}
	ancestors := map[string]bool{}
	for id := range scope {
		p, ok := parentOf[id]
		for ok && p != cfg.Root.ID && !ancestors[p] {
			ancestors[p] = true
			p = parentOf[p]
			if _, more := parentOf[p]; !more {
				ok = false
			}
		}
	}

	topo := publicTopology{Root: publicRoot{ID: cfg.Root.ID, Name: cfg.Root.Name}}
	for i := range cfg.Nodes {
		n := &cfg.Nodes[i]
		if scope[n.ID] {
			pn := publicNode{
				ID:        n.ID,
				Name:      n.Name,
				Parent:    parentOf[n.ID],
				Group:     n.Group,
				LinkStyle: n.LinkStyle,
				LinkLabel: n.LinkLabel,
			}
			if n.External != nil {
				pn.ExternalURL = n.External.URL
			}
			if snap, found := states[n.ID]; found {
				pn.Status = int(snap.Status)
				pn.Ms = snap.LatencyMS
			}
			topo.Nodes = append(topo.Nodes, pn)
			continue
		}
		if ancestors[n.ID] {
			// Placeholder: identity only, no data.
			topo.Nodes = append(topo.Nodes, publicNode{
				ID:     n.ID,
				Name:   n.Name,
				Parent: parentOf[n.ID],
			})
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(topo)
}

// handleClientStream serves /c/{token}/stream: SSE filtered to the scope.
func (a *App) handleClientStream(w http.ResponseWriter, r *http.Request) {
	scope, ok := a.clientScope(r.PathValue("token"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, `{"error":"streaming unsupported"}`, http.StatusInternalServerError)
		return
	}
	if a.clientHub.Clients() >= sseMaxClients {
		http.Error(w, `{"error":"too many SSE connections"}`, http.StatusServiceUnavailable)
		return
	}
	id, ch, _, ok := a.clientHub.Subscribe(0)
	if !ok {
		http.Error(w, `{"error":"too many SSE connections"}`, http.StatusServiceUnavailable)
		return
	}
	defer a.clientHub.Unsubscribe(id)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	// Initial filtered snapshot.
	a.writeClientSnapshot(w, scope)
	flusher.Flush()

	hb := time.NewTicker(25 * time.Second)
	defer hb.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case frame, open := <-ch:
			if !open {
				return
			}
			if out, keep := filterDeltaFrame(frame, scope); keep {
				_, _ = w.Write(out)
				flusher.Flush()
			}
		case <-hb.C:
			_, _ = io.WriteString(w, ": hb\n\n")
			flusher.Flush()
		}
	}
}

// filterDeltaFrame keeps only in-scope nodes of a delta frame; returns false
// when nothing remains.
func filterDeltaFrame(frame []byte, scope map[string]bool) ([]byte, bool) {
	// Frame layout: "id: N\nevent: delta\ndata: {...}\n\n"
	data := frame
	if i := strings.Index(string(data), "\ndata: "); i >= 0 {
		data = data[i+len("\ndata: "):]
	}
	var d deltaEvent
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, false
	}
	filtered := make(map[string][2]int64, len(d.N))
	for id, v := range d.N {
		if scope[id] {
			filtered[id] = v
		}
	}
	if len(filtered) == 0 {
		return nil, false
	}
	d.N = filtered
	out, err := json.Marshal(d)
	if err != nil {
		return nil, false
	}
	return []byte("event: delta\ndata: " + string(out) + "\n\n"), true
}

func (a *App) writeClientSnapshot(w http.ResponseWriter, scope map[string]bool) {
	// Reuse handleClientTopology logic by calling it with a recorder-free path:
	// simplest is to build the topology inline here.
	cfg := a.cfgFn()
	states := a.st.Snapshot()
	topo := publicTopology{Root: publicRoot{ID: cfg.Root.ID, Name: cfg.Root.Name}}
	for i := range cfg.Nodes {
		n := &cfg.Nodes[i]
		if !scope[n.ID] {
			continue
		}
		pn := publicNode{ID: n.ID, Name: n.Name, Parent: parentOrRoot(n, cfg.Root.ID), Group: n.Group}
		if n.External != nil {
			pn.ExternalURL = n.External.URL
		}
		if snap, found := states[n.ID]; found {
			pn.Status = int(snap.Status)
			pn.Ms = snap.LatencyMS
		}
		topo.Nodes = append(topo.Nodes, pn)
	}
	writeSSE(w, "snapshot", mustJSON(topo))
}

// clientHub is the third hub (stage 7) fed by the publisher.

func readJSON(r *http.Request, limit int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r.Body, limit))
}
