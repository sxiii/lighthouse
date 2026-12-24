// Package discovery syncs nodes from external platforms (Coolify, Xen
// Orchestra). Results are cached in SQLite; the last snapshot is served when
// an API is down. Discovered nodes never overwrite manual config data.
package discovery

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Node is a discovered service.
type Node struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	URL          string   `json:"url,omitempty"`           // external URL, if known
	Address      string   `json:"address,omitempty"`       // primary internal address (IPv4 preferred) for display
	AllAddresses []string `json:"all_addresses,omitempty"` // every IP of the host (IPv4 and IPv6)
	PowerState   string   `json:"power_state,omitempty"`
	Source       string   `json:"source"`
}

// Snapshot is one cached sync result.
type Snapshot struct {
	Source    string    `json:"source"`
	Nodes     []Node    `json:"nodes"`
	SyncedAt  time.Time `json:"synced_at"`
	LastError string    `json:"last_error,omitempty"`
}

// Connector fetches nodes from one platform.
type Connector interface {
	Source() string
	Fetch(ctx context.Context) ([]Node, error)
}

// Manager runs background syncs and caches snapshots.
type Manager struct {
	db       *sql.DB
	client   *http.Client
	coolify  Connector
	xo       Connector
	interval time.Duration
	baseURLs map[string]string // source -> configured API base URL
}

// NewManager builds the manager from environment configuration. Connectors
// that are not configured (missing URL/token) are skipped, so external API
// outages and absent integrations never affect monitoring.
func NewManager(db *sql.DB, coolifyURL, coolifyToken, xoURL, xoToken string) *Manager {
	m := &Manager{
		db:       db,
		client:   &http.Client{Timeout: 15 * time.Second},
		interval: 8 * time.Minute,
	}
	m.baseURLs = map[string]string{}
	if coolifyURL != "" && coolifyToken != "" {
		m.coolify = &Coolify{BaseURL: strings.TrimRight(coolifyURL, "/"), Token: coolifyToken, Client: m.client}
		m.baseURLs["coolify"] = strings.TrimRight(coolifyURL, "/")
	}
	if xoURL != "" && xoToken != "" {
		m.xo = &XenOrchestra{BaseURL: strings.TrimRight(xoURL, "/"), Token: xoToken, Client: m.client}
		m.baseURLs["xo"] = strings.TrimRight(xoURL, "/")
	}
	return m
}

// Enabled reports whether at least one connector is configured.
func (m *Manager) Enabled() bool { return m.coolify != nil || m.xo != nil }

// BaseURL returns the configured API base URL of a platform instance
// ("coolify" or "xo"); empty when that source is not configured.
func (m *Manager) BaseURL(source string) string {
	return m.baseURLs[source]
}

// Run blocks, syncing every interval until ctx is cancelled.
func (m *Manager) Run(ctx context.Context) {
	if !m.Enabled() {
		return
	}
	t := time.NewTicker(m.interval)
	defer t.Stop()
	// Initial sync shortly after start.
	initial := time.NewTimer(10 * time.Second)
	defer initial.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-initial.C:
			m.SyncAll(ctx)
			initial.Stop()
		case <-t.C:
			m.SyncAll(ctx)
		}
	}
}

// SyncAll syncs every configured connector.
func (m *Manager) SyncAll(ctx context.Context) {
	if m.coolify != nil {
		m.syncOne(ctx, m.coolify)
	}
	if m.xo != nil {
		m.syncOne(ctx, m.xo)
	}
}

func (m *Manager) syncOne(ctx context.Context, c Connector) {
	snap := Snapshot{Source: c.Source(), SyncedAt: time.Now()}
	nodes, err := c.Fetch(ctx)
	if err != nil {
		snap.LastError = err.Error()
		slog.Warn("discovery sync failed, keeping last snapshot",
			"source", c.Source(), "err", err)
		// Keep the previous nodes in cache; only record the error.
		if prev, _, perr := m.Cached(snap.Source); perr == nil {
			snap.Nodes = prev
		}
	} else {
		snap.Nodes = nodes
		snap.LastError = ""
		slog.Info("discovery sync done", "source", c.Source(), "nodes", len(nodes))
	}
	m.store(snap)
}

func (m *Manager) store(s Snapshot) {
	b, err := json.Marshal(s)
	if err != nil {
		return
	}
	_, err = m.db.Exec(`INSERT INTO discovery_cache (source, payload, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(source) DO UPDATE SET payload = excluded.payload, updated_at = excluded.updated_at`,
		s.Source, string(b), time.Now().Unix())
	if err != nil {
		return
	}
}

// Cached returns the last snapshot for a source.
func (m *Manager) Cached(source string) ([]Node, time.Time, error) {
	var payload string
	var updatedAt int64
	err := m.db.QueryRow(`SELECT payload, updated_at FROM discovery_cache WHERE source = ?`, source).Scan(&payload, &updatedAt)
	if err != nil {
		return nil, time.Time{}, err
	}
	var snap Snapshot
	if err := json.Unmarshal([]byte(payload), &snap); err != nil {
		return nil, time.Time{}, err
	}
	return snap.Nodes, time.Unix(updatedAt, 0), nil
}

// Status summarizes connector state for the admin API.
func (m *Manager) Status() map[string]any {
	out := map[string]any{"enabled": m.Enabled()}
	for _, c := range []Connector{m.coolify, m.xo} {
		if c == nil {
			continue
		}
		src := c.Source()
		nodes, at, err := m.Cached(src)
		entry := map[string]any{"configured": true, "nodes": len(nodes)}
		if err == nil {
			entry["synced_at"] = at.Unix()
		}
		if prev, _, perr := m.Cached(src); perr == nil {
			_ = prev
			var payload string
			_ = m.db.QueryRow(`SELECT payload FROM discovery_cache WHERE source = ?`, src).Scan(&payload)
			var snap Snapshot
			if json.Unmarshal([]byte(payload), &snap) == nil && snap.LastError != "" {
				entry["last_error"] = snap.LastError
			}
		}
		out[src] = entry
	}
	return out
}

// ---------- Coolify ----------

// Coolify connector: Bearer token against the Coolify REST API.
type Coolify struct {
	BaseURL string
	Token   string
	Client  *http.Client
}

// Source identifies the connector.
func (c *Coolify) Source() string { return "coolify" }

// Fetch pulls applications and services.
func (c *Coolify) Fetch(ctx context.Context) ([]Node, error) {
	var nodes []Node
	seen := map[string]bool{}

	// Applications carry FQDNs — the best external URL source.
	var apps []map[string]any
	if err := c.get(ctx, "/api/v1/applications", &apps); err == nil {
		for _, a := range apps {
			uuid, _ := a["uuid"].(string)
			name, _ := a["name"].(string)
			if uuid == "" {
				continue
			}
			id := "coolify:" + uuid
			if seen[id] {
				continue
			}
			seen[id] = true
			n := Node{ID: id, Name: name, Source: "coolify"}
			n.URL = fqdnToURL(firstDomain(a["fqdn"]))
			nodes = append(nodes, n)
		}
	}

	// Services (docker compose stacks): the list may already carry fqdn;
	// otherwise fetch per-service details, which report a per-container fqdn.
	var services []map[string]any
	if err := c.get(ctx, "/api/v1/services", &services); err == nil {
		for _, s := range services {
			uuid, _ := s["uuid"].(string)
			name, _ := s["name"].(string)
			if uuid == "" || seen["coolify:"+uuid] {
				continue
			}
			seen["coolify:"+uuid] = true
			n := Node{ID: "coolify:" + uuid, Name: name, Source: "coolify"}
			n.URL = fqdnToURL(firstDomain(s["fqdn"]))
			if n.URL == "" {
				n.URL = c.fetchServiceDomain(ctx, uuid)
			}
			nodes = append(nodes, n)
		}
	}

	if apps == nil && services == nil {
		return nil, errors.New("coolify: neither /applications nor /services responded")
	}
	return nodes, nil
}

// firstDomain normalizes a Coolify fqdn field: it can be a plain string, a
// comma-separated list of URLs ("The application URLs in a comma-separated
// list") or null.
func firstDomain(v any) string {
	switch t := v.(type) {
	case string:
		if i := strings.IndexAny(t, ",\n"); i >= 0 {
			t = t[:i]
		}
		return strings.TrimSpace(t)
	case []any:
		if len(t) > 0 {
			s, _ := t[0].(string)
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// fqdnToURL turns a bare hostname (possibly with scheme or trailing path)
// into an absolute URL; returns "" when the value is not a usable domain.
func fqdnToURL(fqdn string) string {
	fqdn = strings.TrimSpace(fqdn)
	if fqdn == "" || fqdn == "." || strings.HasPrefix(fqdn, ".") {
		return ""
	}
	if strings.HasPrefix(fqdn, "https://") || strings.HasPrefix(fqdn, "http://") {
		return fqdn
	}
	scheme := "https"
	if isPrivateName(fqdn) {
		scheme = "http"
	}
	return scheme + "://" + fqdn
}

// fetchServiceDomain asks Coolify for one service's details and digs out the
// fqdn Coolify reports there (top-level or per-container). Errors are not
// fatal — the node simply stays without a domain.
func (c *Coolify) fetchServiceDomain(ctx context.Context, uuid string) string {
	var detail map[string]any
	if err := c.get(ctx, "/api/v1/services/"+uuid, &detail); err != nil {
		return ""
	}
	if u := fqdnToURL(firstDomain(detail["fqdn"])); u != "" {
		return u
	}
	containers, _ := detail["containers"].([]any)
	for _, item := range containers {
		cm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if u := fqdnToURL(firstDomain(cm["fqdn"])); u != "" {
			return u
		}
	}
	// Real-world Coolify nests the domain under the service's embedded
	// applications: detail.applications[].fqdn (the service list itself
	// carries no fqdn at all).
	apps, _ := detail["applications"].([]any)
	for _, item := range apps {
		am, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if u := fqdnToURL(firstDomain(am["fqdn"])); u != "" {
			return u
		}
	}
	return ""
}

func (c *Coolify) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", c.BaseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("coolify: %s returned %d", path, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// ---------- Xen Orchestra ----------

// XenOrchestra connector: REST /rest/v0 with a cookie token.
type XenOrchestra struct {
	BaseURL string
	Token   string
	Client  *http.Client
}

// Source identifies the connector.
func (c *XenOrchestra) Source() string { return "xo" }

// Fetch lists VMs with name, power state and addresses. Note: XO returns
// ONLY the fields listed in ?fields=, so id must be requested explicitly.
func (c *XenOrchestra) Fetch(ctx context.Context) ([]Node, error) {
	req, err := http.NewRequestWithContext(ctx, "GET",
		c.BaseURL+"/rest/v0/vms?fields=id,name_label,power_state,addresses", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Cookie", "token="+c.Token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("xo: /rest/v0/vms returned %d", resp.StatusCode)
	}
	var vms []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&vms); err != nil {
		return nil, err
	}
	slog.Info("xo: fetched VMs", "objects", len(vms))
	var nodes []Node
	for _, vm := range vms {
		var id string
		switch v := vm["id"].(type) {
		case string:
			id = v
		case float64:
			id = strconv.FormatFloat(v, 'f', -1, 64)
		}
		name, _ := vm["name_label"].(string)
		if id == "" {
			id = name // fall back to the VM name when id is absent
		}
		if id == "" {
			slog.Debug("xo: VM without id or name_label, skipped", "keys", len(vm))
			continue
		}
		power, _ := vm["power_state"].(string)
		n := Node{ID: "xo:" + id, Name: name, PowerState: power, Source: "xo"}
		if addrs, ok := vm["addresses"].(map[string]any); ok {
			all := collectIPs(addrs)
			n.AllAddresses = all
			n.Address = preferIPv4(all)
		}
		nodes = append(nodes, n)
	}
	return nodes, nil
}

// collectIPs gathers every valid IP (IPv4 and IPv6) from an XO addresses
// map, de-duplicated and in stable (sorted) order.
func collectIPs(addrs map[string]any) []string {
	seen := make(map[string]bool)
	var out []string
	for _, v := range addrs {
		switch a := v.(type) {
		case string:
			if isIPOrFails(a) && !seen[a] {
				seen[a] = true
				out = append(out, a)
			}
		case map[string]any:
			if ip, ok := a["ip"].(string); ok && ip != "" && !seen[ip] {
				seen[ip] = true
				out = append(out, ip)
			}
		}
	}
	sort.Strings(out)
	return out
}

// preferIPv4 picks the display address: the first IPv4 when present,
// otherwise the first address of any family (IPv6 fallback).
func preferIPv4(list []string) string {
	for _, ip := range list {
		if strings.Count(ip, ".") == 3 && !strings.Contains(ip, ":") {
			return ip
		}
	}
	if len(list) > 0 {
		return list[0]
	}
	return ""
}

func isIPOrFails(s string) bool {
	// Accept "ip" or "ip/mac"-ish strings; the XO driver returns "ip" alone
	// or objects — anything else is skipped.
	return strings.Count(s, ".") == 3 || strings.Count(s, ":") >= 2
}

func isPrivateName(host string) bool {
	// Heuristic for discovered FQDNs: internal-looking names get plain http.
	lower := strings.ToLower(host)
	return strings.HasSuffix(lower, ".local") || strings.HasSuffix(lower, ".lan") ||
		strings.HasSuffix(lower, ".internal")
}
