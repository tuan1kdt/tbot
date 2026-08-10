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
	// Fanout marks the fork leg of a fan-out edge: source -> one branch
	// agent. Join marks its join leg: that branch agent -> the join agent.
	// A fan-out edge (config.Edge.Fanout non-empty) never appears in Edges
	// as a single From->To edge; buildGraph expands it into a fork/join
	// pair per branch member instead, so the client's existing longest-path
	// column layout places source / branches / join in consecutive columns
	// with no layout algorithm change.
	Fanout bool `json:"fanout,omitempty"`
	Join   bool `json:"join,omitempty"`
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
// runtime (a status with no matching edge). A fan-out edge is expanded into
// one fork/join leg pair per branch member (see graphEdge.Fanout/Join) rather
// than emitted as a single edge, so N outgoing targets from one status render
// as N edges.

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
		if len(e.Fanout) > 0 {
			// A fan-out edge never has a single From->To leg to draw: for
			// each branch member, in declared order, emit its fork leg
			// (source -> branch, carrying On and Wait — the fan-out sleeps
			// once before the fork) immediately followed by its join leg
			// (branch -> join agent, no On of its own). Loop and Signal are
			// never set on a fan-out edge (layer-2 forbids both).
			for _, m := range e.Fanout {
				g.Edges = append(g.Edges,
					graphEdge{From: e.From, On: e.On, To: m, Wait: e.Wait, Fanout: true},
					graphEdge{From: m, To: e.To, Join: true},
				)
			}
			continue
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
