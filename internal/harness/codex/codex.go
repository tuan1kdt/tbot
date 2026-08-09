// Package codex is a placeholder harness.Harness for the "codex" config
// value. config.KnownHarnesses lists "codex" alongside "claude-code",
// "cursor", and "mock" as a name a worker's registry must provide, but no
// real Codex CLI adapter exists yet. Registering this stub lets a config
// naming harness: "codex" load and validate cleanly; only actually invoking
// it fails, with an error that says so plainly.
package codex

import (
	"context"
	"fmt"

	"github.com/tuanla/tbot/internal/harness"
)

// Harness is a stub: it registers under the "codex" name but cannot run an
// agent.
type Harness struct{}

// New returns a codex harness stub.
func New() *Harness {
	return &Harness{}
}

// Name returns "codex", the config `harness` value this stub serves.
func (h *Harness) Name() string { return "codex" }

// Run always fails: there is no real Codex CLI adapter yet. The error names
// the agent config that selected this harness, so a run failure points
// directly at the config entry to fix.
func (h *Harness) Run(ctx context.Context, req harness.RunRequest) (string, error) {
	return "", fmt.Errorf("codex: harness registered but not implemented (agent %q selected harness \"codex\")", req.AgentName)
}
