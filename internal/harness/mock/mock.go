// Package mock provides a scripted Harness implementation used to develop
// and test the tbot workflow without invoking a real, paid CLI.
package mock

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/tuanla/tbot/internal/config"
	"github.com/tuanla/tbot/internal/harness"
)

// Step is one scripted invocation result.
type Step struct {
	Envelope config.Envelope `json:"envelope"`
	DelayMS  int             `json:"delay_ms,omitempty"`
	// Chunks are raw lines written to req.Stream, in order, before the
	// wrapper line, simulating the incremental NDJSON a real CLI emits.
	// They exist so the live-output UI can be developed, demoed and
	// tested via `make worker-mock` with no agent CLI and no API cost.
	// Each is written verbatim plus a newline; the mock never validates
	// them, so a script can also exercise the malformed-line paths.
	Chunks []string `json:"chunks,omitempty"`
	// ChunkDelayMS pauses between consecutive chunks, making the stream
	// arrive over time rather than all at once — the whole point of a
	// demo of incremental output. Zero means no pause.
	ChunkDelayMS int `json:"chunk_delay_ms,omitempty"`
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
// returns its Envelope marshaled to JSON inside a
// `{"type":"result","subtype":"success","result": ..., "session_id": "mock-session-<agent>"}`
// wrapper, mirroring the real CLIs' output shape.
//
// Invocations past the end of the agent's step list clamp to the last
// step and replay it forever. req.Timeout is meaningful only to real CLI
// adapters; the mock honours only ctx cancellation/deadline for its
// scripted delays.
//
// When req.Stream is non-nil it additionally replays the step's scripted
// Chunks to that sink, followed by the wrapper line — see stream.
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

	if err := sleep(ctx, step.DelayMS); err != nil {
		return "", err
	}

	out, err := json.Marshal(step.Envelope)
	if err != nil {
		return "", fmt.Errorf("mock: marshal envelope for agent %q: %w", req.AgentName, err)
	}
	// Type is "result" so the wrapper is a genuine NDJSON result event.
	// Without it the mock's final stream line has no "type" at all, which
	// means the scripted demo would NOT exercise the select-the-last-result-
	// line path that every real claude run takes, and the UI panel would end
	// on an empty unknown-type row instead of the result row a real run
	// shows. No cost field: the mock reports no cost, and inventing one would
	// make CostKnown lie.
	wrapped, err := json.Marshal(struct {
		Type      string `json:"type"`
		Subtype   string `json:"subtype"`
		Result    string `json:"result"`
		SessionID string `json:"session_id"`
	}{Type: "result", Subtype: "success", Result: string(out), SessionID: SessionID(req.AgentName)})
	if err != nil {
		return "", fmt.Errorf("mock: marshal wrapper for agent %q: %w", req.AgentName, err)
	}

	if err := stream(ctx, req.Stream, step, string(wrapped)); err != nil {
		return "", err
	}
	return string(wrapped), nil
}

// stream replays step.Chunks to sink, spaced by step.ChunkDelayMS, then
// writes wrapped as the FINAL line.
//
// Writing the wrapper last mirrors real claude NDJSON, whose last line is
// the result object: it means the mock exercises the same
// select-the-last-result-line extract path as the real CLI, and that a
// UI tail always ends on a result line even for scripts declaring no
// chunks at all. With a nil sink nothing is written and Run's return value
// is byte-identical to what it was before chunks existed — no caller can
// tell whether anyone was watching.
//
// Write errors are ignored on purpose: the sink is observability, and a
// broken one must not fail a scripted run (the same rule the real
// adapters get from harness.nonFatalWriter). Only ctx cancellation, which
// a caller genuinely needs to see, aborts.
func stream(ctx context.Context, sink io.Writer, step Step, wrapped string) error {
	if sink == nil {
		return nil
	}
	for _, chunk := range step.Chunks {
		_, _ = io.WriteString(sink, chunk+"\n")
		if err := sleep(ctx, step.ChunkDelayMS); err != nil {
			return err
		}
	}
	_, _ = io.WriteString(sink, wrapped+"\n")
	return nil
}

// sleep waits ms milliseconds, aborting early — and reporting why — if ctx
// is cancelled or its deadline passes. Zero or negative returns
// immediately.
func sleep(ctx context.Context, ms int) error {
	if ms <= 0 {
		return nil
	}
	timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
