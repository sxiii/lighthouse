package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"svcmap/internal/config"
	"svcmap/internal/store"
)

func (a *App) handleDiscoveryStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if a.disc == nil {
		_ = json.NewEncoder(w).Encode(map[string]any{"enabled": false})
		return
	}
	_ = json.NewEncoder(w).Encode(a.disc.Status())
}

func (a *App) handleDiscoverySync(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if a.disc == nil {
		_ = json.NewEncoder(w).Encode(map[string]any{"enabled": false})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	a.disc.SyncAll(ctx)
	_ = json.NewEncoder(w).Encode(a.disc.Status())
}

// discoveredAdminNodes appends cached discovered nodes to the admin topology.
// Manual data always wins: a discovered node is skipped when its id, URL or
// address matches a manual node.
func (a *App) discoveredAdminNodes(cfg *config.Config) []adminNode {
	if a.disc == nil || !a.disc.Enabled() {
		return nil
	}
	manualIDs := make(map[string]bool, len(cfg.Nodes))
	manualURLs := make(map[string]bool)
	manualAddrs := make(map[string]bool)
	for i := range cfg.Nodes {
		n := &cfg.Nodes[i]
		manualIDs[n.ID] = true
		if n.External != nil && n.External.URL != "" {
			manualURLs[n.External.URL] = true
		}
		if n.Internal != nil && n.Internal.Address != "" {
			manualAddrs[n.Internal.Address] = true
		}
	}
	var out []adminNode
	// Discovered nodes live inside a platform group node (e.g. "Coolify"),
	// which is itself a child of the root — the map shows one cloud per
	// platform with its services nested inside.
	groupNames := map[string]string{"coolify": "Coolify", "xo": "Xen Orchestra"}
	for _, src := range []string{"coolify", "xo"} {
		nodes, at, err := a.disc.Cached(src)
		if err != nil {
			continue
		}
		groupID := "group:" + src
		var children []adminNode
		for _, dn := range nodes {
			if manualIDs[dn.ID] ||
				(dn.URL != "" && manualURLs[dn.URL]) ||
				(dn.Address != "" && manualAddrs[dn.Address]) {
				continue
			}
			an := adminNode{
				ID:        dn.ID,
				Name:      dn.Name,
				Parent:    groupID,
				Status:    int(store.Discovered),
				LastCheck: at.Unix(),
			}
			if dn.URL != "" {
				an.ExternalURL = dn.URL
			}
			if dn.Address != "" {
				an.InternalAddress = dn.Address
			}
			children = append(children, an)
		}
		if len(children) == 0 {
			continue
		}
		out = append(out, adminNode{
			ID:     groupID,
			Name:   groupNames[src],
			Parent: cfg.Root.ID,
			Status: int(store.Discovered),
		})
		out = append(out, children...)
	}
	return out
}
