package mock

import (
	"context"
	"encoding/json"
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
