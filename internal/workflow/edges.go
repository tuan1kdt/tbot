package workflow

import "github.com/tuanla/tbot/internal/config"

// resolveEdge returns the edge governing status s emitted by agent a.
// Exact (a, s) wins over wildcard ("*", s); config validation guarantees no
// duplicates within a tier (no two edges share both From and On), so
// iteration order over cfg.Edges cannot change the answer.
func resolveEdge(cfg config.Config, a, s string) (config.Edge, bool) {
	var wildcard config.Edge
	haveWildcard := false

	for _, edge := range cfg.Edges {
		if edge.On != s {
			continue
		}
		if edge.From == a {
			return edge, true
		}
		if edge.From == "*" {
			wildcard = edge
			haveWildcard = true
		}
	}

	return wildcard, haveWildcard
}
