package discovery

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"svcmap/internal/db"
)

func TestCoolifyFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/applications":
			_, _ = w.Write([]byte(`[
				{"uuid":"u1","name":"Gitea","fqdn":"git.example.com"},
				{"uuid":"u2","name":"Docs","fqdn":"docs.lan"}
			]`))
		case "/api/v1/services":
			_, _ = w.Write([]byte(`[{"uuid":"s1","name":"Redis"}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := &Coolify{BaseURL: srv.URL, Token: "tok123", Client: srv.Client()}
	nodes, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 3 {
		t.Fatalf("expected 3 nodes, got %d: %+v", len(nodes), nodes)
	}
	if nodes[0].URL != "https://git.example.com" {
		t.Errorf("unexpected url: %s", nodes[0].URL)
	}
	if nodes[1].URL != "http://docs.lan" {
		t.Errorf("internal-looking fqdn should use http: %s", nodes[1].URL)
	}
}

func TestCoolifyDomains(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/applications":
			// fqdn as a comma-separated list and as a full URL.
			_, _ = w.Write([]byte(`[
				{"uuid":"u1","name":"Multi","fqdn":"a.example.com, b.example.com"},
				{"uuid":"u2","name":"WithScheme","fqdn":"https://s.example.com/path"}
			]`))
		case "/api/v1/services":
			_, _ = w.Write([]byte(`[
				{"uuid":"s1","name":"InList","fqdn":"list.example.com"},
				{"uuid":"s2","name":"InDetail"},
				{"uuid":"s3","name":"ViaApps"}
			]`))
		case "/api/v1/services/s2":
			_, _ = w.Write([]byte(`{"uuid":"s2","fqdn":null,"containers":[{"fqdn":"detail.example.com"}]}`))
		case "/api/v1/services/s3":
			// Real-world shape: domain only under embedded applications.
			_, _ = w.Write([]byte(`{"uuid":"s3","fqdn":null,"applications":[{"name":"ViaApps","fqdn":"https://park.0x.no:8288"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := &Coolify{BaseURL: srv.URL, Token: "tok", Client: srv.Client()}
	nodes, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]string{}
	for _, n := range nodes {
		byID[n.ID] = n.URL
	}
	if byID["coolify:u1"] != "https://a.example.com" {
		t.Errorf("comma-separated fqdn: got %q", byID["coolify:u1"])
	}
	if byID["coolify:u2"] != "https://s.example.com/path" {
		t.Errorf("prefixed fqdn: got %q", byID["coolify:u2"])
	}
	if byID["coolify:s1"] != "https://list.example.com" {
		t.Errorf("service fqdn from list: got %q", byID["coolify:s1"])
	}
	if byID["coolify:s2"] != "https://detail.example.com" {
		t.Errorf("service fqdn from detail: got %q", byID["coolify:s2"])
	}
	if byID["coolify:s3"] != "https://park.0x.no:8288" {
		t.Errorf("service fqdn from embedded applications: got %q", byID["coolify:s3"])
	}
}

func TestCoolifyAuthFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	c := &Coolify{BaseURL: srv.URL, Token: "bad", Client: srv.Client()}
	if _, err := c.Fetch(context.Background()); err == nil {
		t.Fatal("expected error on 401")
	}
}

func TestXOFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rest/v0/vms" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Cookie") != "token=xo-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`[
			{"id":"vm1","name_label":"web-01","power_state":"Running",
			 "addresses":{"0":{"ip":"10.0.20.5"}}},
			{"name_label":"db-01","power_state":"Halted",
			 "addresses":{"0":"10.0.20.6"}},
			{"id":"vm-dual","name_label":"dual-01","power_state":"Running",
			 "addresses":{"0":{"ip":"fe80::dead:beef"},"1":{"ip":"10.0.20.7"}}},
			{"id":"vm-v6","name_label":"v6-only","power_state":"Running",
			 "addresses":{"0":{"ip":"fd00::42"}}},
			{"id":42,"name_label":"numeric-id","power_state":"Running"}
		]`))
	}))
	defer srv.Close()

	c := &XenOrchestra{BaseURL: srv.URL, Token: "xo-tok", Client: srv.Client()}
	nodes, err := c.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 5 {
		t.Fatalf("expected 5 VMs, got %d", len(nodes))
	}
	if nodes[0].Address != "10.0.20.5" || nodes[0].PowerState != "Running" {
		t.Errorf("unexpected vm1: %+v", nodes[0])
	}
	if nodes[1].Address != "10.0.20.6" {
		t.Errorf("unexpected vm2 address: %+v", nodes[1])
	}
	if nodes[1].ID != "xo:db-01" {
		t.Errorf("vm without id should fall back to name_label, got %q", nodes[1].ID)
	}
	dual := nodes[2]
	if dual.Address != "10.0.20.7" {
		t.Errorf("dual-stack VM should display IPv4, got %q", dual.Address)
	}
	if len(dual.AllAddresses) != 2 || dual.AllAddresses[0] != "10.0.20.7" || dual.AllAddresses[1] != "fe80::dead:beef" {
		t.Errorf("unexpected AllAddresses: %+v", dual.AllAddresses)
	}
	v6 := nodes[3]
	if v6.Address != "fd00::42" || len(v6.AllAddresses) != 1 {
		t.Errorf("IPv6-only VM should fall back to IPv6 for display, got %+v", v6)
	}
	if nodes[4].ID != "xo:42" {
		t.Errorf("numeric id not handled: %q", nodes[4].ID)
	}
}

func TestOutageKeepsLastSnapshot(t *testing.T) {
	d, err := db.Open(t.TempDir() + "/disc.db")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	m := NewManager(d, srv.URL, "tok", "", "")
	// First sync fails but must not crash; then a "good" snapshot is stored
	// manually, and another outage must keep those nodes.
	m.SyncAll(context.Background())
	good := Snapshot{Source: "coolify", SyncedAt: time.Now(), Nodes: []Node{{ID: "coolify:u1", Name: "Gitea", Source: "coolify"}}}
	m.store(good)

	// Break the server by closing it; sync must keep the cached nodes.
	srv.Close()
	m.SyncAll(context.Background())

	nodes, at, err := m.Cached("coolify")
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].Name != "Gitea" {
		t.Fatalf("last snapshot was not kept: %+v", nodes)
	}
	if at.IsZero() {
		t.Fatal("synced_at missing")
	}
	st := m.Status()
	if st["enabled"] != true {
		t.Fatalf("status: %+v", st)
	}
}

func TestManagerBaseURL(t *testing.T) {
	m := NewManager(nil, "https://cool.0x.no/", "tok", "https://xen.0x.no", "tok2")
	if got := m.BaseURL("coolify"); got != "https://cool.0x.no" {
		t.Errorf("coolify base = %q", got)
	}
	if got := m.BaseURL("xo"); got != "https://xen.0x.no" {
		t.Errorf("xo base = %q", got)
	}
	m2 := NewManager(nil, "", "", "https://xen.0x.no", "tok2")
	if got := m2.BaseURL("coolify"); got != "" {
		t.Errorf("unconfigured source should be empty, got %q", got)
	}
	if got := m2.BaseURL("nope"); got != "" {
		t.Errorf("unknown source should be empty, got %q", got)
	}
}
