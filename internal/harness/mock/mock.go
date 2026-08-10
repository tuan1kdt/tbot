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

// SessionID is the fixed session ID the mock reports for agent, mirroring
// how real CLIs mint one per conversation. It is exported so tests in
// other packages can predict what a correctly threaded resume must carry.
func SessionID(agent string) string { return "mock-session-" + agent }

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
// returns its Envelope marshaled to JSON inside a `{"result": ..., "session_id": "mock-session-<agent>"}`
// wrapper, mirroring the real CLIs' output shape.
//
// Invocations past the end of the agent's step list clamp to the last
// step and replay it forever. req.Timeout is meaningful only to real CLI
// adapters; the mock honours only ctx cancellation/deadline for its
// scripted delay.
func (h *Harness) Run(ctx context.Context, req harness.RunRequest) (string, error) {
	steps, ok := h.script[req.AgentName]
	if !ok || len(steps) == 0 {
		return "", fmt.Errorf("mock: no script for agent %q", req.AgentName)
	}

	if req.Invocation < 0 {
		return "", fmt.Errorf("mock: invocation %d is negative", req.Invocation)
	}

	if req.SessionID != "" && req.SessionID != SessionID(req.AgentName) {
		return "", fmt.Errorf("mock: agent %q resumed session %q, want %q — the workflow mis-threaded a session ID",
			req.AgentName, req.SessionID, SessionID(req.AgentName))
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
	wrapped, err := json.Marshal(struct {
		Result    string `json:"result"`
		SessionID string `json:"session_id"`
	}{Result: string(out), SessionID: SessionID(req.AgentName)})
	if err != nil {
		return "", fmt.Errorf("mock: marshal wrapper for agent %q: %w", req.AgentName, err)
	}
	return string(wrapped), nil
}
