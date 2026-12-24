package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func validConfig() *Config {
	return &Config{
		Root:     Root{ID: "root", Name: "SXIII's Services"},
		Settings: Settings{DefaultInterval: Duration{60 * time.Second}, Timeout: Duration{5 * time.Second}, DegradedMS: 500, FailThreshold: 3, HistoryPoints: 60},
		Nodes: []Node{
			{
				ID: "gitea", Name: "Gitea", Parent: "root", Public: true,
				External: &Endpoint{URL: "https://git.example.com", Check: Check{Type: "http", ExpectStatus: []int{200, 301}}},
				Internal: &Endpoint{Address: "10.0.10.15:3000", Check: Check{Type: "tcp"}},
			},
			{
				ID: "sub", Name: "Sub", Parent: "gitea",
				External: &Endpoint{URL: "https://sub.example.com", Check: Check{Type: "http"}},
			},
		},
	}
}

func TestValidateValid(t *testing.T) {
	if err := Validate(validConfig()); err != nil {
		t.Fatalf("expected valid config, got: %v", err)
	}
}

func TestValidateDuplicateIDs(t *testing.T) {
	c := validConfig()
	c.Nodes = append(c.Nodes, Node{ID: "gitea", Name: "Dup", Parent: "root"})
	err := Validate(c)
	if err == nil || !strings.Contains(err.Error(), "duplicate id") {
		t.Fatalf("expected duplicate id error, got: %v", err)
	}
}

func TestValidateDanglingParent(t *testing.T) {
	c := validConfig()
	c.Nodes[1].Parent = "ghost"
	err := Validate(c)
	if err == nil || !strings.Contains(err.Error(), `dangling parent "ghost"`) {
		t.Fatalf("expected dangling parent error, got: %v", err)
	}
}

func TestValidateCycle(t *testing.T) {
	c := validConfig()
	c.Nodes[0].Parent = "sub" // gitea -> sub -> gitea
	err := Validate(c)
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected cycle error, got: %v", err)
	}
}

func TestValidatePublicAncestorNotPublic(t *testing.T) {
	c := validConfig()
	// sub is public but its parent gitea stays public; make gitea private instead.
	c.Nodes[0].Public = false
	c.Nodes[1].Public = true
	err := Validate(c)
	if err == nil || !strings.Contains(err.Error(), "ancestor") {
		t.Fatalf("expected public-ancestor error, got: %v", err)
	}
}

func TestValidatePublicDeepChainOK(t *testing.T) {
	c := validConfig()
	c.Nodes[0].Public = true
	c.Nodes[1].Public = true
	if err := Validate(c); err != nil {
		t.Fatalf("expected valid, got: %v", err)
	}
}

func TestValidateMissingFields(t *testing.T) {
	c := validConfig()
	c.Root.Name = ""
	c.Nodes[0].Name = ""
	c.Nodes[0].LinkStyle = "dotted"
	c.Nodes[1].External = nil
	err := Validate(c)
	for _, want := range []string{"root.name", "name is required", "link_style"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("expected error containing %q, got: %v", want, err)
		}
	}
}

func TestValidateCheckTypes(t *testing.T) {
	c := validConfig()
	c.Nodes[0].External = &Endpoint{URL: "https://x.example.com", Check: Check{Type: "udp"}}
	c.Nodes[1].External = &Endpoint{URL: "ftp://x", Check: Check{Type: "http"}}
	err := Validate(c)
	if err == nil || !strings.Contains(err.Error(), "udp") {
		t.Fatalf("expected check.type error, got: %v", err)
	}
	if !strings.Contains(err.Error(), "http://") {
		t.Fatalf("expected url scheme error, got: %v", err)
	}
}

func TestValidateBadStatusCodes(t *testing.T) {
	c := validConfig()
	c.Nodes[0].External.Check.ExpectStatus = []int{99, 999}
	err := Validate(c)
	if err == nil || !strings.Contains(err.Error(), "invalid HTTP status") {
		t.Fatalf("expected status error, got: %v", err)
	}
}

func TestValidateSettingsBounds(t *testing.T) {
	c := validConfig()
	c.Settings.FailThreshold = 0
	c.Settings.HistoryPoints = -1
	err := Validate(c)
	if err == nil || !strings.Contains(err.Error(), "fail_threshold") {
		t.Fatalf("expected fail_threshold error, got: %v", err)
	}
}

const goodYAML = `
root:
  id: root
  name: "SXIII's Services"
settings:
  default_interval: 60s
  timeout: 5s
  degraded_ms: 500
  fail_threshold: 3
  history_points: 60
nodes:
  - id: gitea
    name: Gitea
    parent: root
    public: true
    external:
      url: https://git.example.com
      check: { type: http, expect_status: [200, 301, 302] }
    internal:
      address: 10.0.10.15:3000
      check: { type: tcp }
    interval: 60s
    tags: [git]
`

func TestLoadFileGood(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "services.yaml")
	if err := os.WriteFile(path, []byte(goodYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if c.Nodes[0].EffectiveInterval(c.Settings) != 60*time.Second {
		t.Fatalf("unexpected interval: %v", c.Nodes[0].Interval)
	}
	if c.Root.ID != "root" || len(c.Nodes) != 1 {
		t.Fatalf("unexpected config: %+v", c)
	}
}

func TestLoadFileRejectsUnknownField(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "services.yaml")
	if err := os.WriteFile(path, []byte(goodYAML+"\nunknown_key: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFile(path); err == nil {
		t.Fatal("expected error for unknown field")
	}
}

func TestLoadFileInvalidDuration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "services.yaml")
	bad := strings.Replace(goodYAML, "timeout: 5s", "timeout: fast", 1)
	if err := os.WriteFile(path, []byte(bad), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFile(path); err == nil {
		t.Fatal("expected duration parse error")
	}
}

func TestStoreReloadSwapsAtomically(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "services.yaml")
	if err := os.WriteFile(path, []byte(goodYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	first := store.Get()

	// No-op reload must be skipped.
	swapped, err := store.Reload()
	if err != nil || swapped {
		t.Fatalf("expected skipped reload, swapped=%v err=%v", swapped, err)
	}

	// Changed content swaps the pointer.
	updated := strings.Replace(goodYAML, "name: Gitea", "name: Gitea2", 1)
	if err := os.WriteFile(path, []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	swapped, err = store.Reload()
	if err != nil || !swapped {
		t.Fatalf("expected swap, swapped=%v err=%v", swapped, err)
	}
	if store.Get() == first {
		t.Fatal("config pointer was not swapped")
	}
	if store.Get().Nodes[0].Name != "Gitea2" {
		t.Fatalf("unexpected name: %s", store.Get().Nodes[0].Name)
	}

	// Invalid content keeps the old config.
	if err := os.WriteFile(path, []byte("root:\n  id: root\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reload(); err == nil {
		t.Fatal("expected validation error")
	}
	if store.Get().Nodes[0].Name != "Gitea2" {
		t.Fatal("old config was not kept after failed reload")
	}
}

func TestNewStoreMissingFile(t *testing.T) {
	if _, err := NewStore(filepath.Join(t.TempDir(), "nope.yaml")); err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestValidateThreeNodeCycle(t *testing.T) {
	c := validConfig()
	c.Nodes = append(c.Nodes, Node{ID: "third", Name: "Third", Parent: "gitea"})
	c.Nodes[0].Parent = "third" // gitea -> third -> sub -> gitea
	c.Nodes[1].Parent = "gitea"
	err := Validate(c)
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected cycle, got: %v", err)
	}
}

func TestValidateEndpointTargets(t *testing.T) {
	c := validConfig()
	c.Nodes[0].Internal = &Endpoint{Check: Check{Type: "tcp"}}  // no address
	c.Nodes[1].External = &Endpoint{Check: Check{Type: "icmp"}} // no target
	err := Validate(c)
	if err == nil {
		t.Fatal("expected endpoint target errors")
	}
	if !strings.Contains(err.Error(), "address") && !strings.Contains(err.Error(), "url") {
		t.Fatalf("unexpected errors: %v", err)
	}
}

func TestValidateMissingNames(t *testing.T) {
	c := validConfig()
	c.Nodes[0].Name = ""
	c.Nodes[1].Name = ""
	err := Validate(c)
	if err == nil || !strings.Contains(err.Error(), "name is required") {
		t.Fatalf("expected name errors: %v", err)
	}
}

func TestDurationRoundTrip(t *testing.T) {
	d := Duration{Duration: 90 * time.Second}
	if d.String() != "1m30s" {
		t.Fatalf("string = %s", d.String())
	}
	n := Node{Interval: d}
	if n.EffectiveInterval(Settings{DefaultInterval: Duration{time.Minute}}) != 90*time.Second {
		t.Fatal("effective interval mismatch")
	}
}
