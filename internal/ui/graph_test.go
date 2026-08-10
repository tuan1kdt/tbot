package ui

import (
	"reflect"
	"testing"

	"github.com/tuanla/tbot/internal/config"
)

func TestBuildGraph(t *testing.T) {
	tests := []struct {
		name string
		cfg  config.Config
		want graph
	}{
		{
			name: "critic loop with wildcard human edge",
			cfg: config.Config{
				Start: "coder",
				Agents: map[string]config.Agent{
					"coder":  {Harness: "mock"},
					"tester": {Harness: "mock"},
				},
				Edges: []config.Edge{
					{From: "coder", On: "COMPLETED", To: "tester"},
					{From: "tester", On: "BUG_DETECTED", To: "coder", Loop: true},
					{From: "*", On: "NEED_INFO", To: "human"},
				},
			},
			want: graph{
				// Agent nodes sorted by name, then the human node last.
				Nodes: []graphNode{
					{ID: "coder", Kind: "agent", Harness: "mock", Start: true},
					{ID: "tester", Kind: "agent", Harness: "mock"},
					{ID: "human", Kind: "human"},
				},
				Edges: []graphEdge{
					{From: "coder", On: "COMPLETED", To: "tester"},
					{From: "tester", On: "BUG_DETECTED", To: "coder", Loop: true},
					{From: "*", On: "NEED_INFO", To: "human"},
				},
			},
		},
		{
			name: "no human edges means no human node",
			cfg: config.Config{
				Start:  "solo",
				Agents: map[string]config.Agent{"solo": {Harness: "claude-code"}},
				Edges:  []config.Edge{},
			},
			want: graph{
				Nodes: []graphNode{{ID: "solo", Kind: "agent", Harness: "claude-code", Start: true}},
				Edges: []graphEdge{},
			},
		},
		{
			name: "fanout edge expands into one fork/join leg pair per branch, in declared order",
			cfg: config.Config{
				Start: "coder",
				Agents: map[string]config.Agent{
					"coder":    {Harness: "mock"},
					"linter":   {Harness: "mock"},
					"tester":   {Harness: "mock"},
					"reviewer": {Harness: "mock"},
				},
				Edges: []config.Edge{
					{From: "coder", On: "COMPLETED", Fanout: []string{"linter", "tester"}, To: "reviewer", Wait: "1m"},
					{From: "reviewer", On: "BUG_DETECTED", To: "coder", Loop: true},
					{From: "*", On: "NEED_INFO", To: "human"},
				},
			},
			want: graph{
				Nodes: []graphNode{
					{ID: "coder", Kind: "agent", Harness: "mock", Start: true},
					{ID: "linter", Kind: "agent", Harness: "mock"},
					{ID: "reviewer", Kind: "agent", Harness: "mock"},
					{ID: "tester", Kind: "agent", Harness: "mock"},
					{ID: "human", Kind: "human"},
				},
				Edges: []graphEdge{
					// linter's fork leg (carrying On and Wait) then its join
					// leg, before tester's — declared order, not sorted.
					{From: "coder", On: "COMPLETED", To: "linter", Wait: "1m", Fanout: true},
					{From: "linter", To: "reviewer", Join: true},
					{From: "coder", On: "COMPLETED", To: "tester", Wait: "1m", Fanout: true},
					{From: "tester", To: "reviewer", Join: true},
					{From: "reviewer", On: "BUG_DETECTED", To: "coder", Loop: true},
					{From: "*", On: "NEED_INFO", To: "human"},
				},
			},
		},
		{
			name: "wait and signal attributes pass through",
			cfg: config.Config{
				Start: "pr",
				Agents: map[string]config.Agent{
					"merger": {Harness: "mock"},
					"pr":     {Harness: "mock"},
				},
				Edges: []config.Edge{
					{From: "pr", On: "COMPLETED", To: "merger", Signal: "pr-approved"},
					{From: "merger", On: "RETRY", To: "pr", Wait: "2m"},
				},
			},
			want: graph{
				Nodes: []graphNode{
					{ID: "merger", Kind: "agent", Harness: "mock"},
					{ID: "pr", Kind: "agent", Harness: "mock", Start: true},
				},
				Edges: []graphEdge{
					{From: "pr", On: "COMPLETED", To: "merger", Signal: "pr-approved"},
					{From: "merger", On: "RETRY", To: "pr", Wait: "2m"},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildGraph(tt.cfg)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("buildGraph() =\n%+v\nwant\n%+v", got, tt.want)
			}
		})
	}
}
