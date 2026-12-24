package api

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"svcmap/internal/config"
	"svcmap/internal/discovery"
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

// handleRepoll forces an immediate full re-poll of every monitored node;
// results stream to clients over SSE within a couple of seconds.
func (a *App) handleRepoll(w http.ResponseWriter, _ *http.Request) {
	if a.sched != nil {
		a.sched.ForceRepoll()
	}
	w.WriteHeader(http.StatusNoContent)
}

// discItem is one deduplicated discovered node with its source platform.
type discItem struct {
	src  string
	node discovery.Node
}

// discoveredDeduped returns cached discovered nodes, skipping any that
// collide with a manual node (id, URL or address). Manual data always wins.
func (a *App) discoveredDeduped(cfg *config.Config) []discItem {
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
	var out []discItem
	for _, src := range []string{"coolify", "xo"} {
		nodes, _, err := a.disc.Cached(src)
		if err != nil {
			continue
		}
		for _, dn := range nodes {
			if manualIDs[dn.ID] ||
				(dn.URL != "" && manualURLs[dn.URL]) ||
				(dn.Address != "" && manualAddrs[dn.Address]) {
				continue
			}
			out = append(out, discItem{src: src, node: dn})
		}
	}
	return out
}

// discoveredAdminNodes appends cached discovered nodes to the admin topology.
func (a *App) discoveredAdminNodes(cfg *config.Config) []adminNode {
	items := a.discoveredDeduped(cfg)
	if len(items) == 0 {
		return nil
	}
	groupNames := map[string]string{"coolify": "Coolify", "xo": "Xen Orchestra"}
	states := a.st.Snapshot()
	bySrc := make(map[string][]adminNode, 2)
	for _, it := range items {
		// Real checker status when known; "discovered" until first check.
		status := int(store.Discovered)
		var lastCheck int64
		if snap, ok := states[it.node.ID]; ok {
			status = int(snap.Status)
			if !snap.LastCheck.IsZero() {
				lastCheck = snap.LastCheck.Unix()
			}
		}
		an := adminNode{
			ID:        it.node.ID,
			Name:      it.node.Name,
			Parent:    "group:" + it.src,
			Status:    status,
			LastCheck: lastCheck,
		}
		if it.node.URL != "" {
			an.ExternalURL = it.node.URL
		}
		if it.node.Address != "" {
			an.InternalAddress = it.node.Address
		}
		bySrc[it.src] = append(bySrc[it.src], an)
	}
	var out []adminNode
	for _, src := range []string{"coolify", "xo"} {
		children := bySrc[src]
		if len(children) == 0 {
			continue
		}
		out = append(out, adminNode{
			ID:          "group:" + src,
			Name:        groupNames[src],
			Parent:      cfg.Root.ID,
			Status:      int(store.Discovered),
			PlatformURL: a.disc.BaseURL(src),
		})
		out = append(out, children...)
	}
	return out
}

// DiscoveredProbeNodes turns discovered services into ephemeral probe nodes
// for the checker: HTTP for services with an external URL, TCP (default port
// 22) for VMs that only have an IP address. The scheduler merges these with
// the configured nodes and reports their status over SSE like any other.
func (a *App) DiscoveredProbeNodes() []config.Node {
	if a.disc == nil || !a.disc.Enabled() {
		return nil
	}
	var out []config.Node
	for _, it := range a.discoveredDeduped(a.cfgFn()) {
		n := config.Node{ID: it.node.ID, Name: it.node.Name}
		switch {
		case it.node.URL != "":
			n.External = &config.Endpoint{
				// Services are served on 80/443 (proxy), internal ports are
				// not published — probe the clean domain, not host:PORT.
				URL:   stripURLPort(it.node.URL),
				Check: config.Check{Type: "http"},
			}
		case it.node.Address != "":
			n.Internal = &config.Endpoint{
				Address: tcpAddress(it.node.Address),
				Check:   config.Check{Type: "tcp"},
			}
			// Probe every address (IPv4 AND IPv6); the host is green when
			// at least one of them answers. Display stays IPv4-preferred.
			n.AnyOK = true
			for _, a := range it.node.AllAddresses {
				if a != it.node.Address {
					n.ExtraAddr = append(n.ExtraAddr, tcpAddress(a))
				}
			}
		default:
			continue // nothing to probe
		}
		out = append(out, n)
	}
	return out
}

// stripURLPort drops the internal port from a discovered URL:
// 'https://ha.0x.no:8123' -> 'https://ha.0x.no' (services live on 80/443).
func stripURLPort(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return raw
	}
	if u.Port() == "" {
		return raw
	}
	host := u.Hostname()
	if strings.Contains(host, ":") { // bracketed IPv6 without port is fine
		host = "[" + host + "]"
	}
	u.Host = host
	return u.String()
}

// tcpAddress ensures a dialable host:port; bare IPs default to SSH port 22.
func tcpAddress(addr string) string {
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	return addr + ":22"
}
