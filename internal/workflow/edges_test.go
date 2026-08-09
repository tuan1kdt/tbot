package workflow

import (
	"testing"

	"github.com/tuanla/tbot/internal/config"
)

func TestResolveEdge_ExactHit(t *testing.T) {
	cfg := config.Config{
		Edges: []config.Edge{
			{From: "*", On: "NEED_INFO", To: "human"},
			{From: "tester", On: "NEED_INFO", To: "coder"},
		},
	}

	edge, ok := resolveEdge(cfg, "tester", "NEED_INFO")
	if !ok {
		t.Fatal("resolveEdge() ok = false, want true")
	}
	if edge.From != "tester" || edge.To != "coder" {
		t.Fatalf("resolveEdge() = %+v, want the exact edge (tester -> coder)", edge)
	}
}

func TestResolveEdge_WildcardFallback(t *testing.T) {
	cfg := config.Config{
		Edges: []config.Edge{
			{From: "coder", On: "NEED_INFO", To: "human"},
			{From: "*", On: "NEED_INFO", To: "coder"},
		},
	}

	edge, ok := resolveEdge(cfg, "tester", "NEED_INFO")
	if !ok {
		t.Fatal("resolveEdge() ok = false, want true")
	}
	if edge.From != "*" || edge.To != "coder" {
		t.Fatalf("resolveEdge() = %+v, want the wildcard edge (* -> coder)", edge)
	}
}

func TestResolveEdge_NoMatch(t *testing.T) {
	cfg := config.Config{
		Edges: []config.Edge{
			{From: "coder", On: "COMPLETED", To: "tester"},
			{From: "*", On: "NEED_INFO", To: "human"},
		},
	}

	_, ok := resolveEdge(cfg, "tester", "BUG_DETECTED")
	if ok {
		t.Fatal("resolveEdge() ok = true, want false for an unhandled status")
	}
}
