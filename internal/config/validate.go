package config

import (
	"errors"
	"fmt"
	"strings"
)

// Validate checks structural integrity of the config and returns a joined
// error describing every problem found. It rejects duplicate ids, dangling
// parents, cycles, and public nodes whose ancestors are not public.
func Validate(c *Config) error {
	var errs []error
	add := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}

	if c.Root.ID == "" {
		add("root.id is required")
	}
	if c.Root.Name == "" {
		add("root.name is required")
	}

	// Settings bounds.
	if c.Settings.DefaultInterval.Duration <= 0 {
		add("settings.default_interval must be > 0")
	}
	if c.Settings.Timeout.Duration <= 0 {
		add("settings.timeout must be > 0")
	}
	if c.Settings.DegradedMS < 0 {
		add("settings.degraded_ms must be >= 0")
	}
	if c.Settings.FailThreshold < 1 {
		add("settings.fail_threshold must be >= 1")
	}
	if c.Settings.HistoryPoints < 1 {
		add("settings.history_points must be >= 1")
	}

	// Per-node checks.
	byID := make(map[string]*Node, len(c.Nodes))
	for i := range c.Nodes {
		n := &c.Nodes[i]
		if n.ID == "" {
			add("nodes[%d]: id is required", i)
			continue
		}
		if n.ID == c.Root.ID {
			add("node %q: id collides with root.id", n.ID)
		}
		if _, dup := byID[n.ID]; dup {
			add("node %q: duplicate id", n.ID)
		}
		byID[n.ID] = n
		if n.Name == "" {
			add("node %q: name is required", n.ID)
		}
		switch n.LinkStyle {
		case "", "solid", "dashed":
		default:
			add("node %q: link_style must be solid or dashed, got %q", n.ID, n.LinkStyle)
		}
		if n.Interval.Duration < 0 {
			add("node %q: interval must be >= 0", n.ID)
		}
		validateEndpoint(add, n.ID, "external", n.External)
		validateEndpoint(add, n.ID, "internal", n.Internal)
	}

	// Parent references: empty parent means the root.
	for _, n := range c.Nodes {
		if n.ID == "" {
			continue
		}
		parent := n.Parent
		if parent == "" {
			parent = c.Root.ID
		}
		if parent != c.Root.ID {
			if _, ok := byID[parent]; !ok {
				add("node %q: dangling parent %q", n.ID, parent)
			}
		}
	}

	// Cycles: walk parent chains with a visited set.
	for _, n := range c.Nodes {
		if n.ID == "" {
			continue
		}
		seen := map[string]bool{n.ID: true}
		cur := parentOf(&n, c.Root.ID)
		for depth := 0; ; depth++ {
			if cur == c.Root.ID {
				break
			}
			if depth > len(c.Nodes) {
				add("node %q: parent chain too long (cycle?)", n.ID)
				break
			}
			p, ok := byID[cur]
			if !ok {
				break // dangling parent, already reported
			}
			if seen[p.ID] {
				add("node %q: cycle detected at %q", n.ID, p.ID)
				break
			}
			seen[p.ID] = true
			cur = parentOf(p, c.Root.ID)
		}
	}

	// Public nodes must have only public ancestors (root is implicitly public).
	for _, n := range c.Nodes {
		if n.ID == "" || !n.Public {
			continue
		}
		cur := parentOf(&n, c.Root.ID)
		guard := 0
		for cur != c.Root.ID && guard <= len(c.Nodes) {
			p, ok := byID[cur]
			if !ok {
				break // dangling parent, already reported
			}
			if !p.Public {
				add("node %q: is public but ancestor %q is not public", n.ID, p.ID)
				break
			}
			cur = parentOf(p, c.Root.ID)
			guard++
		}
	}

	return errors.Join(errs...)
}

func parentOf(n *Node, rootID string) string {
	if n.Parent == "" {
		return rootID
	}
	return n.Parent
}

func validateEndpoint(add func(string, ...any), nodeID, side string, ep *Endpoint) {
	if ep == nil {
		return
	}
	switch ep.Check.Type {
	case "http", "tcp", "icmp":
	default:
		add("node %q: %s.check.type must be http, tcp or icmp, got %q", nodeID, side, ep.Check.Type)
	}
	for _, code := range ep.Check.ExpectStatus {
		if code < 100 || code > 599 {
			add("node %q: %s.check.expect_status contains invalid HTTP status %d", nodeID, side, code)
		}
	}
	target := ep.Address
	if target == "" {
		target = ep.URL
	}
	switch ep.Check.Type {
	case "http":
		if ep.URL == "" {
			add("node %q: %s.check.type is http but %s.url is empty", nodeID, side, side)
		} else if !strings.HasPrefix(ep.URL, "http://") && !strings.HasPrefix(ep.URL, "https://") {
			add("node %q: %s.url must start with http:// or https://", nodeID, side)
		}
	case "tcp", "icmp":
		if target == "" {
			add("node %q: %s.check.type is %s but %s.address/url is empty", nodeID, side, ep.Check.Type, side)
		}
	}
	if ep.Check.Type != "icmp" && ep.Address == "" && ep.URL == "" {
		add("node %q: %s.address or %s.url is required", nodeID, side, side)
	}
}
