package api

import (
	"svcmap/internal/config"
	"svcmap/internal/store"
)

// Public DTOs: private fields simply do not exist in these structs, so they
// can never leak (no on-the-fly filtering).

type publicRoot struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type publicNode struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Parent      string `json:"parent"`
	Group       string `json:"group,omitempty"`
	LinkStyle   string `json:"link_style,omitempty"`
	LinkLabel   string `json:"link_label,omitempty"`
	ExternalURL string `json:"external_url,omitempty"`
	Status      int    `json:"status"`
	Ms          int64  `json:"ms"`
}

type publicTopology struct {
	Root  publicRoot   `json:"root"`
	Nodes []publicNode `json:"nodes"`
}

// Admin DTOs: everything, including internal addresses and tags.

type adminRoot struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type adminNode struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Parent          string   `json:"parent"`
	Group           string   `json:"group,omitempty"`
	Public          bool     `json:"public"`
	LinkStyle       string   `json:"link_style,omitempty"`
	LinkLabel       string   `json:"link_label,omitempty"`
	ExternalURL     string   `json:"external_url,omitempty"`
	InternalAddress string   `json:"internal_address,omitempty"`
	PlatformURL     string   `json:"platform_url,omitempty"` // instance domain / polling address (group nodes)
	Tags            []string `json:"tags,omitempty"`
	Interval        string   `json:"interval,omitempty"`
	Paused          bool     `json:"paused"`
	Hidden          bool     `json:"hidden,omitempty"`
	Status          int      `json:"status"`
	Ms              int64    `json:"ms"`
	LastCheck       int64    `json:"last_check,omitempty"`
}

type adminTopology struct {
	Root  adminRoot   `json:"root"`
	Nodes []adminNode `json:"nodes"`
}

func parentOrRoot(n *config.Node, rootID string) string {
	if n.Parent == "" {
		return rootID
	}
	return n.Parent
}

// buildPublicTopology returns only public:true nodes, no private fields.
func buildPublicTopology(cfg *config.Config, states map[string]store.Snap) publicTopology {
	out := publicTopology{Root: publicRoot{ID: cfg.Root.ID, Name: cfg.Root.Name}}
	for i := range cfg.Nodes {
		n := &cfg.Nodes[i]
		if !n.Public {
			continue
		}
		pn := publicNode{
			ID:        n.ID,
			Name:      n.Name,
			Parent:    parentOrRoot(n, cfg.Root.ID),
			Group:     n.Group,
			LinkStyle: n.LinkStyle,
			LinkLabel: n.LinkLabel,
		}
		if n.External != nil {
			pn.ExternalURL = n.External.URL
		}
		if snap, ok := states[n.ID]; ok {
			pn.Status = int(snap.Status)
			pn.Ms = snap.LatencyMS
		}
		out.Nodes = append(out.Nodes, pn)
	}
	return out
}

func buildAdminTopology(cfg *config.Config, states map[string]store.Snap, paused map[string]bool, hidden map[string]bool) adminTopology {
	out := adminTopology{Root: adminRoot{ID: cfg.Root.ID, Name: cfg.Root.Name}}
	for i := range cfg.Nodes {
		n := &cfg.Nodes[i]
		an := adminNode{
			ID:        n.ID,
			Name:      n.Name,
			Parent:    parentOrRoot(n, cfg.Root.ID),
			Group:     n.Group,
			Public:    n.Public,
			LinkStyle: n.LinkStyle,
			LinkLabel: n.LinkLabel,
			Tags:      n.Tags,
			Interval:  n.EffectiveInterval(cfg.Settings).String(),
			Paused:    paused[n.ID],
			Hidden:    hidden[n.ID],
		}
		if n.External != nil {
			an.ExternalURL = n.External.URL
		}
		if n.Internal != nil {
			an.InternalAddress = n.Internal.Address
		}
		if snap, ok := states[n.ID]; ok {
			an.Status = int(snap.Status)
			an.Ms = snap.LatencyMS
			if !snap.LastCheck.IsZero() {
				an.LastCheck = snap.LastCheck.Unix()
			}
		}
		out.Nodes = append(out.Nodes, an)
	}
	return out
}

// deltaEvent is the SSE delta payload: {"t":<unix>,"n":{"id":[code,ms]}}.
type deltaEvent struct {
	T int64               `json:"t"`
	N map[string][2]int64 `json:"n"`
}
