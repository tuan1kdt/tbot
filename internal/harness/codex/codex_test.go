package codex_test

import (
	"context"
	"strings"
	"testing"

	"github.com/tuanla/tbot/internal/harness"
	"github.com/tuanla/tbot/internal/harness/codex"
)

func TestHarness_Name(t *testing.T) {
	h := codex.New()
	if got := h.Name(); got != "codex" {
		t.Fatalf("Name() = %q, want %q", got, "codex")
	}
}

func TestHarness_RunReturnsUnimplementedError(t *testing.T) {
	h := codex.New()

	_, err := h.Run(context.Background(), harness.RunRequest{AgentName: "coder"})
	if err == nil {
		t.Fatal("Run() succeeded, want an error: the codex harness has no real implementation")
	}
	if !strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("error = %q, want it to say the harness is unimplemented", err.Error())
	}
	if !strings.Contains(err.Error(), "coder") {
		t.Fatalf("error = %q, want it to name the agent config that selected codex", err.Error())
	}
}
