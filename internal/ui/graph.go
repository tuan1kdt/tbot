package ui

import (
	"sort"

	"github.com/tuanla/tbot/internal/config"
)

// graphNode, graphEdge, and graph are the pre-digested workflow topology the
// client renders. Digestion happens server-side so the browser never
// interprets a raw config.
type graphNode struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"` // "agent" | "human"
	Harness string `json:"harness,omitempty"`
	Start   bool   `json:"start,omitempty"`
}

type graphEdge struct {
	From   string `json:"from"`
	On     string `json:"on"`
	To     string `json:"to"`
	Loop   bool   `json:"loop,omitempty"`
	Wait   string `json:"wait,omitempty"`
	Signal string `json:"signal,omitempty"`
}

type graph struct {
	Nodes []graphNode `json:"nodes"`
	Edges []graphEdge `json:"edges"`
}

// buildGraph digests a config into drawable topology. Agent nodes are sorted
// by name for a deterministic JSON contract; a single "human" node is added
// iff any edge targets "human". Wildcard edges keep from "*" — the client
// renders a marker rather than fanning out to every agent. Terminal statuses
// are not materialized: which statuses are terminal is only knowable at
// runtime (a status with no matching edge).
func buildGraph(cfg config.Config) graph {
	names := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		names = append(names, name)
	}
	sort.Strings(names)

	g := graph{
		Nodes: make([]graphNode, 0, len(names)+1),
		Edges: make([]graphEdge, 0, len(cfg.Edges)),
	}
	for _, name := range names {
		g.Nodes = append(g.Nodes, graphNode{
			ID:      name,
			Kind:    "agent",
			Harness: cfg.Agents[name].Harness,
			Start:   name == cfg.Start,
		})
	}

	human := false
	for _, e := range cfg.Edges {
		if e.To == "human" {
			human = true
		}
		g.Edges = append(g.Edges, graphEdge{
			From: e.From, On: e.On, To: e.To,
			Loop: e.Loop, Wait: e.Wait, Signal: e.Signal,
		})
	}
	if human {
		g.Nodes = append(g.Nodes, graphNode{ID: "human", Kind: "human"})
	}
	return g
}
