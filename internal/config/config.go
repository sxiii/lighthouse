// Package config loads, validates and hot-reloads services.yaml.
package config

import (
	"fmt"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration is a time.Duration that unmarshals from YAML strings
// like "60s" or "5m" (and raw nanosecond ints).
type Duration struct {
	time.Duration
}

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err == nil {
		parsed, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("invalid duration %q (line %d)", s, value.Line)
		}
		d.Duration = parsed
		return nil
	}
	var n int64
	if err := value.Decode(&n); err != nil {
		return fmt.Errorf("invalid duration at line %d", value.Line)
	}
	d.Duration = time.Duration(n)
	return nil
}

// MarshalYAML implements yaml.Marshaler.
func (d Duration) MarshalYAML() (any, error) { return d.Duration.String(), nil }

// Config is the parsed services.yaml.
type Config struct {
	Root     Root     `yaml:"root"`
	Settings Settings `yaml:"settings"`
	Nodes    []Node   `yaml:"nodes"`
}

// Root describes the tree root node.
type Root struct {
	ID   string `yaml:"id"`
	Name string `yaml:"name"`
}

// Settings holds global defaults.
type Settings struct {
	DefaultInterval Duration `yaml:"default_interval"`
	Timeout         Duration `yaml:"timeout"`
	DegradedMS      int      `yaml:"degraded_ms"`
	FailThreshold   int      `yaml:"fail_threshold"`
	HistoryPoints   int      `yaml:"history_points"`

	// DNSServer, when set, is used to resolve hostnames for probes (e.g. an
	// internal resolver that knows split-horizon records).
	DNSServer string `yaml:"dns_server"`
	// DNSOverrides maps a hostname directly to an IP, bypassing all DNS.
	// Used for domains missing from public DNS (resolved only locally).
	DNSOverrides map[string]string `yaml:"dns_overrides"`
}

// Node is a monitored service.
type Node struct {
	ID        string    `yaml:"id"`
	Name      string    `yaml:"name"`
	Parent    string    `yaml:"parent"`
	Group     string    `yaml:"group"`
	Public    bool      `yaml:"public"`
	LinkStyle string    `yaml:"link_style"` // solid | dashed | ""
	LinkLabel string    `yaml:"link_label"`
	External  *Endpoint `yaml:"external"`
	Internal  *Endpoint `yaml:"internal"`
	Interval  Duration  `yaml:"interval"`
	Tags      []string  `yaml:"tags"`

	// Ephemeral fields set by the discovery bridge (never from YAML):
	AnyOK     bool     `yaml:"-"` // Up when ANY endpoint is reachable
	ExtraAddr []string `yaml:"-"` // extra internal addresses (e.g. IPv6)
}

// Endpoint is one side of a node (external or internal).
type Endpoint struct {
	URL     string `yaml:"url"`
	Address string `yaml:"address"`
	Check   Check  `yaml:"check"`
}

// Check configures a single probe.
type Check struct {
	Type         string `yaml:"type"` // http | tcp | icmp
	ExpectStatus []int  `yaml:"expect_status"`
}

// EffectiveInterval returns the node-specific interval or the global default.
func (n *Node) EffectiveInterval(s Settings) time.Duration {
	if n.Interval.Duration > 0 {
		return n.Interval.Duration
	}
	return s.DefaultInterval.Duration
}
