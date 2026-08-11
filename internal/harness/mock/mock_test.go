package mock

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tuanla/tbot/internal/config"
	"github.com/tuanla/tbot/internal/extract"
	"github.com/tuanla/tbot/internal/harness"
)

func decodeEnvelope(t *testing.T, raw string) config.Envelope {
	t.Helper()
	obj, err := extract.Object(raw)
	if err != nil {
		t.Fatalf("extract.Object(%q): %v", raw, err)
	}
	var env config.Envelope
	if err := json.Unmarshal(obj, &env); err != nil {
		t.Fatalf("unmarshal envelope from %q: %v", raw, err)
	}
	return env
}

func TestName(t *testing.T) {
	h := New(Script{})
	if got := h.Name(); got != "mock" {
		t.Errorf("Name() = %q, want %q", got, "mock")
	}
}

func TestRun_Sequence(t *testing.T) {
	h := New(Script{
		"coder": {
			{Envelope: config.Envelope{Status: config.StatusCompleted, Message: "first"}},
			{Envelope: config.Envelope{Status: config.StatusFailed, Message: "second"}},
		},
	})

	first, err := h.Run(context.Background(), harness.RunRequest{AgentName: "coder", Invocation: 0})
	if err != nil {
		t.Fatalf("Run invocation 0: %v", err)
	}
	env := decodeEnvelope(t, first)
	if env.Status != config.StatusCompleted || env.Message != "first" {
		t.Errorf("invocation 0 = %+v, want status=%s message=first", env, config.StatusCompleted)
	}

	second, err := h.Run(context.Background(), harness.RunRequest{AgentName: "coder", Invocation: 1})
	if err != nil {
		t.Fatalf("Run invocation 1: %v", err)
	}
	env = decodeEnvelope(t, second)
	if env.Status != config.StatusFailed || env.Message != "second" {
		t.Errorf("invocation 1 = %+v, want status=%s message=second", env, config.StatusFailed)
	}
}

func TestRun_ClampsToLastStep(t *testing.T) {
	h := New(Script{
		"coder": {
			{Envelope: config.Envelope{Status: config.StatusCompleted, Message: "first"}},
			{Envelope: config.Envelope{Status: config.StatusTested, Message: "last"}},
		},
	})

	out, err := h.Run(context.Background(), harness.RunRequest{AgentName: "coder", Invocation: 5})
	if err != nil {
		t.Fatalf("Run invocation 5: %v", err)
	}
	env := decodeEnvelope(t, out)
	if env.Status != config.StatusTested || env.Message != "last" {
		t.Errorf("clamped invocation = %+v, want the last scripted step", env)
	}
}

func TestRun_PerAgentIsolation(t *testing.T) {
	h := New(Script{
		"coder": {
			{Envelope: config.Envelope{Status: config.StatusCompleted, Message: "coder-0"}},
			{Envelope: config.Envelope{Status: config.StatusCompleted, Message: "coder-1"}},
		},
		"tester": {
			{Envelope: config.Envelope{Status: config.StatusTested, Message: "tester-0"}},
		},
	})

	// Advance coder to invocation 1.
	if _, err := h.Run(context.Background(), harness.RunRequest{AgentName: "coder", Invocation: 1}); err != nil {
		t.Fatalf("Run coder invocation 1: %v", err)
	}

	// tester's invocation 0 result must be unaffected by coder's advancement.
	out, err := h.Run(context.Background(), harness.RunRequest{AgentName: "tester", Invocation: 0})
	if err != nil {
		t.Fatalf("Run tester invocation 0: %v", err)
	}
	env := decodeEnvelope(t, out)
	if env.Message != "tester-0" {
		t.Errorf("tester invocation 0 = %+v, want message=tester-0", env)
	}
}

func TestRun_MissingAgentErrors(t *testing.T) {
	h := New(Script{
		"coder": {{Envelope: config.Envelope{Status: config.StatusCompleted}}},
	})

	_, err := h.Run(context.Background(), harness.RunRequest{AgentName: "tester", Invocation: 0})
	if err == nil {
		t.Fatal("Run: want error for missing agent, got nil")
	}
}

func TestRun_EmptyStepListErrors(t *testing.T) {
	h := New(Script{
		"coder": {},
	})

	_, err := h.Run(context.Background(), harness.RunRequest{AgentName: "coder", Invocation: 0})
	if err == nil {
		t.Fatal("Run: want error for empty step list, got nil")
	}
}

func TestRun_NegativeInvocationErrors(t *testing.T) {
	h := New(Script{
		"coder": {{Envelope: config.Envelope{Status: config.StatusCompleted}}},
	})

	_, err := h.Run(context.Background(), harness.RunRequest{AgentName: "coder", Invocation: -1})
	if err == nil {
		t.Fatal("Run: want error for negative invocation, got nil")
	}
}

// TestRun_MissingAgentCheckedBeforeNegativeInvocation asserts the brief's
// exact check order: the agent/step-list lookup (step 1) happens before the
// negative-invocation check (step 2). A request that is both for an
// unregistered agent and carries a negative invocation must report the
// missing agent, not the negative invocation.
func TestRun_MissingAgentCheckedBeforeNegativeInvocation(t *testing.T) {
	h := New(Script{
		"coder": {{Envelope: config.Envelope{Status: config.StatusCompleted}}},
	})

	_, err := h.Run(context.Background(), harness.RunRequest{AgentName: "tester", Invocation: -1})
	if err == nil {
		t.Fatal("Run: want error, got nil")
	}
	if !strings.Contains(err.Error(), "tester") {
		t.Errorf("error %q does not name the missing agent %q; want agent lookup to be checked before the invocation", err.Error(), "tester")
	}
}

func TestRun_DelayHonoured(t *testing.T) {
	h := New(Script{
		"coder": {
			{Envelope: config.Envelope{Status: config.StatusCompleted}, DelayMS: 50},
		},
	})

	start := time.Now()
	_, err := h.Run(context.Background(), harness.RunRequest{AgentName: "coder", Invocation: 0})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if elapsed < 50*time.Millisecond {
		t.Errorf("Run returned after %v, want at least 50ms", elapsed)
	}
}

func TestRun_DelayAbortsOnCancelledContext(t *testing.T) {
	h := New(Script{
		"coder": {
			{Envelope: config.Envelope{Status: config.StatusCompleted}, DelayMS: 50},
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_, err := h.Run(ctx, harness.RunRequest{AgentName: "coder", Invocation: 0})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Run: want context error, got nil")
	}
	if elapsed >= 50*time.Millisecond {
		t.Errorf("Run took %v, want it to return promptly on cancelled context", elapsed)
	}
}

func TestRun_DelayAbortsOnShortDeadline(t *testing.T) {
	h := New(Script{
		"coder": {
			{Envelope: config.Envelope{Status: config.StatusCompleted}, DelayMS: 500},
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := h.Run(ctx, harness.RunRequest{AgentName: "coder", Invocation: 0})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Run: want context deadline error, got nil")
	}
	if elapsed >= 500*time.Millisecond {
		t.Errorf("Run took %v, want it to return promptly on deadline, well before the scripted delay", elapsed)
	}
}

func TestLoadScript_RoundTrips(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "script.json")

	const content = `{
		"coder": [
			{"envelope": {"status": "COMPLETED", "message": "wrote fizzbuzz"}}
		],
		"tester": [
			{"envelope": {"status": "BUG_DETECTED", "message": "fizz at 15 is wrong"}},
			{"envelope": {"status": "TESTED", "message": "all green"}, "delay_ms": 15000}
		]
	}`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	script, err := LoadScript(path)
	if err != nil {
		t.Fatalf("LoadScript: %v", err)
	}

	coder, ok := script["coder"]
	if !ok || len(coder) != 1 {
		t.Fatalf("script[coder] = %+v, want 1 step", coder)
	}
	if coder[0].Envelope.Status != config.StatusCompleted {
		t.Errorf("coder[0].Envelope.Status = %q, want %q", coder[0].Envelope.Status, config.StatusCompleted)
	}

	tester, ok := script["tester"]
	if !ok || len(tester) != 2 {
		t.Fatalf("script[tester] = %+v, want 2 steps", tester)
	}
	if tester[1].DelayMS != 15000 {
		t.Errorf("tester[1].DelayMS = %d, want 15000", tester[1].DelayMS)
	}
	if tester[1].Envelope.Message != "all green" {
		t.Errorf("tester[1].Envelope.Message = %q, want %q", tester[1].Envelope.Message, "all green")
	}
}

func TestLoadScript_MalformedFileErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(path, []byte("{not valid json"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	_, err := LoadScript(path)
	if err == nil {
		t.Fatal("LoadScript: want error for malformed file, got nil")
	}
}

func TestLoadScript_MissingFileErrors(t *testing.T) {
	_, err := LoadScript(filepath.Join(t.TempDir(), "missing.json"))
	if err == nil {
		t.Fatal("LoadScript: want error for missing file, got nil")
	}
}

// TestRun_WrapsEnvelopeWithSessionID asserts the mock now speaks the real
// CLIs' wrapper dialect: stdout is a JSON object whose "result" string
// holds the envelope and whose "session_id" is stable per agent.
func TestRun_WrapsEnvelopeWithSessionID(t *testing.T) {
	h := New(Script{
		"coder": {{Envelope: config.Envelope{Status: config.StatusCompleted, Message: "first"}}},
	})

	out, err := h.Run(context.Background(), harness.RunRequest{AgentName: "coder", Invocation: 0})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got := extract.SessionID(out); got != SessionID("coder") {
		t.Errorf("extract.SessionID(out) = %q, want %q", got, SessionID("coder"))
	}
	env := decodeEnvelope(t, out)
	if env.Status != config.StatusCompleted || env.Message != "first" {
		t.Errorf("envelope = %+v, want status=%s message=first", env, config.StatusCompleted)
	}
}

// TestRun_ResumeWithMatchingSessionSucceeds asserts a correctly threaded
// resume is accepted.
func TestRun_ResumeWithMatchingSessionSucceeds(t *testing.T) {
	h := New(Script{
		"coder": {
			{Envelope: config.Envelope{Status: config.StatusCompleted, Message: "first"}},
			{Envelope: config.Envelope{Status: config.StatusCompleted, Message: "second"}},
		},
	})

	out, err := h.Run(context.Background(), harness.RunRequest{
		AgentName:  "coder",
		Invocation: 1,
		SessionID:  SessionID("coder"),
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if env := decodeEnvelope(t, out); env.Message != "second" {
		t.Errorf("envelope = %+v, want message=second", env)
	}
}

// TestRun_EmitsChunks asserts the scripted chunks reach req.Stream in
// order, each newline-terminated, with the wrapper as the FINAL line.
//
// Wrapper-last mirrors real claude NDJSON (whose last line is the result
// object), so the mock exercises the same last-result-line extract path as
// the real CLI instead of a shape nothing else produces.
func TestRun_EmitsChunks(t *testing.T) {
	tests := []struct {
		name   string
		chunks []string
	}{
		{
			name:   "no chunks still ends on the wrapper line",
			chunks: nil,
		},
		{
			name:   "single chunk",
			chunks: []string{`{"type":"system","subtype":"init"}`},
		},
		{
			name: "realistic tool-use sequence",
			chunks: []string{
				`{"type":"system","subtype":"init","tools":["Read","Edit"]}`,
				`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"main.go"}}]}}`,
				`{"type":"assistant","message":{"content":[{"type":"text","text":"done"}]}}`,
			},
		},
		{
			name:   "chunks are written verbatim, even malformed ones",
			chunks: []string{`{"type":"system"`, `not json at all`},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := New(Script{
				"coder": {{
					Envelope: config.Envelope{Status: config.StatusCompleted, Message: "first"},
					Chunks:   tt.chunks,
				}},
			})

			var sink bytes.Buffer
			out, err := h.Run(context.Background(), harness.RunRequest{
				AgentName: "coder", Invocation: 0, Stream: &sink,
			})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}

			want := ""
			for _, c := range tt.chunks {
				want += c + "\n"
			}
			want += out + "\n"
			if sink.String() != want {
				t.Errorf("sink = %q, want %q", sink.String(), want)
			}

			lines := strings.Split(strings.TrimSuffix(sink.String(), "\n"), "\n")
			if got := lines[len(lines)-1]; got != out {
				t.Errorf("last stream line = %q, want the wrapper %q", got, out)
			}
		})
	}
}

// TestRun_NilStreamUnchanged pins that chunks are observational only: with
// no sink, Run's return value is byte-identical whether or not the step
// declares chunks. Nothing downstream may be able to tell that someone was
// watching.
func TestRun_NilStreamUnchanged(t *testing.T) {
	env := config.Envelope{Status: config.StatusCompleted, Message: "first"}

	plain := New(Script{"coder": {{Envelope: env}}})
	chunked := New(Script{"coder": {{
		Envelope: env,
		Chunks:   []string{`{"type":"system","subtype":"init"}`, `{"type":"assistant"}`},
	}}})

	req := harness.RunRequest{AgentName: "coder", Invocation: 0}
	plainOut, err := plain.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("Run without chunks: %v", err)
	}
	chunkedOut, err := chunked.Run(context.Background(), req)
	if err != nil {
		t.Fatalf("Run with chunks: %v", err)
	}
	if plainOut != chunkedOut {
		t.Errorf("Run with chunks = %q, want byte-identical to without (%q)", chunkedOut, plainOut)
	}
}

// TestRun_ChunkDelayHonoursCancellation asserts the inter-chunk pause uses
// the same ctx-aware wait as DelayMS: a cancelled context aborts mid-stream
// with ctx.Err() instead of sleeping out the whole script.
func TestRun_ChunkDelayHonoursCancellation(t *testing.T) {
	h := New(Script{
		"coder": {{
			Envelope:     config.Envelope{Status: config.StatusCompleted},
			Chunks:       []string{"a", "b", "c", "d"},
			ChunkDelayMS: 500,
		}},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	var sink bytes.Buffer
	start := time.Now()
	_, err := h.Run(ctx, harness.RunRequest{AgentName: "coder", Invocation: 0, Stream: &sink})
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed >= 4*500*time.Millisecond {
		t.Errorf("Run took %v, want a prompt return well before the full scripted chunk delay", elapsed)
	}
	// The chunks written before cancellation stay written: a partial
	// stream is exactly what a human debugging an aborted run needs.
	if got := sink.String(); got != "a\n" {
		t.Errorf("sink = %q, want the one chunk written before the deadline (%q)", got, "a\n")
	}
}

// TestRun_ChunkDelayHonoured asserts the pause actually happens, so a demo
// script really produces output over time rather than one instant burst.
func TestRun_ChunkDelayHonoured(t *testing.T) {
	h := New(Script{
		"coder": {{
			Envelope:     config.Envelope{Status: config.StatusCompleted},
			Chunks:       []string{"a", "b"},
			ChunkDelayMS: 30,
		}},
	})

	var sink bytes.Buffer
	start := time.Now()
	if _, err := h.Run(context.Background(), harness.RunRequest{
		AgentName: "coder", Invocation: 0, Stream: &sink,
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// Two chunks: one gap between them, one before the wrapper line.
	if elapsed := time.Since(start); elapsed < 60*time.Millisecond {
		t.Errorf("Run returned after %v, want at least 60ms of scripted chunk delay", elapsed)
	}
}

// TestLoadScript_ParsesChunks asserts the new fields round-trip through a
// script file, which is how examples/critic-loop.mock.json drives the
// `make worker-mock` demo.
func TestLoadScript_ParsesChunks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "script.json")
	const content = `{
		"coder": [
			{
				"envelope": {"status": "COMPLETED", "message": "ok"},
				"chunk_delay_ms": 300,
				"chunks": ["{\"type\":\"system\",\"subtype\":\"init\"}", "{\"type\":\"assistant\"}"]
			}
		]
	}`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	script, err := LoadScript(path)
	if err != nil {
		t.Fatalf("LoadScript: %v", err)
	}
	step := script["coder"][0]
	if step.ChunkDelayMS != 300 {
		t.Errorf("ChunkDelayMS = %d, want 300", step.ChunkDelayMS)
	}
	if len(step.Chunks) != 2 || step.Chunks[0] != `{"type":"system","subtype":"init"}` {
		t.Errorf("Chunks = %q, want the two scripted stream lines", step.Chunks)
	}
}

// TestRun_ResumeWithWrongSessionErrors asserts a mis-threaded session ID —
// the workflow handing agent A's session to agent B — fails loudly.
func TestRun_ResumeWithWrongSessionErrors(t *testing.T) {
	h := New(Script{
		"coder": {{Envelope: config.Envelope{Status: config.StatusCompleted}}},
	})

	_, err := h.Run(context.Background(), harness.RunRequest{
		AgentName:  "coder",
		Invocation: 0,
		SessionID:  "mock-session-tester",
	})
	if err == nil {
		t.Fatal("Run: want error for mismatched session ID, got nil")
	}
	if !strings.Contains(err.Error(), "mock-session-tester") || !strings.Contains(err.Error(), SessionID("coder")) {
		t.Errorf("error %q should name both the got and want session IDs", err.Error())
	}
}
