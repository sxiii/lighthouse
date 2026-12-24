package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"svcmap/internal/discovery"
)

// TestDiscoveredGrouping verifies that discovered nodes are nested under a
// per-platform group node ("Coolify") which is itself a child of the root.
func TestDiscoveredGrouping(t *testing.T) {
	ext := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/applications":
			_, _ = w.Write([]byte(`[{"uuid":"u1","name":"CoolApp","fqdn":"cool.example.com"}]`))
		case "/api/v1/services":
			_, _ = w.Write([]byte(`[]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ext.Close()

	e := newTestEnv(t)
	mgr := discovery.NewManager(e.app.database, ext.URL, "tok", "", "")
	mgr.SyncAll(context.Background())
	e.app.disc = mgr

	cookie := e.login(t)
	req, _ := http.NewRequest("GET", e.srv.URL+"/api/v1/topology", nil)
	req.AddCookie(cookie)
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	var topo struct {
		Nodes []adminNode `json:"nodes"`
	}
	if err := json.Unmarshal(body, &topo); err != nil {
		t.Fatal(err)
	}
	var group, child *adminNode
	for i := range topo.Nodes {
		switch topo.Nodes[i].ID {
		case "group:coolify":
			group = &topo.Nodes[i]
		case "coolify:u1":
			child = &topo.Nodes[i]
		}
	}
	if group == nil {
		t.Fatalf("group:coolify node missing: %s", string(body))
	}
	if group.Name != "Coolify" || group.Parent != "root" {
		t.Errorf("group node wrong: %+v", group)
	}
	if group.PlatformURL != ext.URL {
		t.Errorf("group platform_url = %q, want %q", group.PlatformURL, ext.URL)
	}
	if child == nil {
		t.Fatalf("coolify:u1 node missing: %s", string(body))
	}
	if child.Parent != "group:coolify" {
		t.Errorf("discovered node should nest under group, parent=%q", child.Parent)
	}
	if child.ExternalURL != "https://cool.example.com" {
		t.Errorf("url = %q", child.ExternalURL)
	}
}
func TestTCPAddress(t *testing.T) {
	if got := tcpAddress("10.0.1.5"); got != "10.0.1.5:22" {
		t.Fatalf("bare IP should default to :22, got %q", got)
	}
	if got := tcpAddress("10.0.1.5:9100"); got != "10.0.1.5:9100" {
		t.Fatalf("host:port must pass through, got %q", got)
	}
}
