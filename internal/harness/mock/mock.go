// Package mock provides a scripted Harness implementation used to develop
// and test the tbot workflow without invoking a real, paid CLI.
package mock

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/tuanla/tbot/internal/config"
	"github.com/tuanla/tbot/internal/harness"
)

// Step is one scripted invocation result.
type Step struct {
	Envelope config.Envelope `json:"envelope"`
	DelayMS  int             `json:"delay_ms,omitempty"`
}

// Script maps an agent name to its ordered invocation results.
type Script map[string][]Step

// Harness replays a scripted sequence of envelopes per agent.
type Harness struct {
	script Script
}

// New returns an in-memory mock Harness for s. Intended for tests; use
// LoadScript to read a script from a file.
func New(s Script) *Harness {
	return &Harness{script: s}
}

// LoadScript reads and unmarshals a script file at path.
func LoadScript(path string) (Script, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("mock: read script %s: %w", path, err)
	}
	var s Script
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("mock: parse script %s: %w", path, err)
	}
	return s, nil
}

// Name returns "mock".
func (h *Harness) Name() string { return "mock" }

// Run selects the scripted step for req.AgentName and req.Invocation and
// returns its Envelope marshaled to JSON.
//
// Invocations past the end of the agent's step list clamp to the last
// step and replay it forever. req.Timeout is meaningful only to real CLI
// adapters; the mock honours only ctx cancellation/deadline for its
// scripted delay.
func (h *Harness) Run(ctx context.Context, req harness.RunRequest) (string, error) {
	if req.Invocation < 0 {
		return "", fmt.Errorf("mock: invocation %d is negative", req.Invocation)
	}

	steps, ok := h.script[req.AgentName]
	if !ok || len(steps) == 0 {
		return "", fmt.Errorf("mock: no script for agent %q", req.AgentName)
	}

	idx := req.Invocation
	if idx > len(steps)-1 {
		idx = len(steps) - 1
	}
	step := steps[idx]

	if step.DelayMS > 0 {
		timer := time.NewTimer(time.Duration(step.DelayMS) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-timer.C:
		}
	}

	out, err := json.Marshal(step.Envelope)
	if err != nil {
		return "", fmt.Errorf("mock: marshal envelope for agent %q: %w", req.AgentName, err)
	}
	return string(out), nil
}
