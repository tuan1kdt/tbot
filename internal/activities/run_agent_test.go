package activities_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.temporal.io/sdk/testsuite"

	"github.com/tuanla/tbot/internal/activities"
	"github.com/tuanla/tbot/internal/config"
	"github.com/tuanla/tbot/internal/harness"
	"github.com/tuanla/tbot/internal/harness/mock"
)

// capturingHarness records the RunRequest.Prompt it receives, so tests can
// assert on exactly what RunAgent rendered without depending on the
// scripted mock (which ignores the prompt it's given).
type capturingHarness struct {
	name       string
	gotPrompt  string
	gotRequest harness.RunRequest
}

func (h *capturingHarness) Name() string { return h.name }

func (h *capturingHarness) Run(_ context.Context, req harness.RunRequest) (string, error) {
	h.gotPrompt = req.Prompt
	h.gotRequest = req
	return `{"status":"COMPLETED","message":"ok"}`, nil
}

// noopLogger discards all output: the tests below intentionally exercise
// error paths, and the SDK's default logger would otherwise print an ERROR
// line for each one, which is just noise for an expected result.
type noopLogger struct{}

func (noopLogger) Debug(string, ...interface{}) {}
func (noopLogger) Info(string, ...interface{})  {}
func (noopLogger) Warn(string, ...interface{})  {}
func (noopLogger) Error(string, ...interface{}) {}

func newTestEnv(t *testing.T) *testsuite.TestActivityEnvironment {
	t.Helper()
	suite := &testsuite.WorkflowTestSuite{}
	suite.SetLogger(noopLogger{})
	return suite.NewTestActivityEnvironment()
}

func writeTemplate(t *testing.T, dir, name, contents string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatalf("write template: %v", err)
	}
	return path
}

func TestRunAgent_RendersTemplate(t *testing.T) {
	dir := t.TempDir()
	tmplPath := writeTemplate(t, dir, "prompt.md",
		"Task: {{.Task}}\nFeedback: {{.Feedback}}\nValidationError: {{.ValidationError}}\nHumanAnswer: {{.HumanAnswer}}\nSignalPayload: {{.SignalPayload}}")

	h := &capturingHarness{name: "capture"}
	reg := harness.NewRegistry()
	if err := reg.Register(h); err != nil {
		t.Fatalf("register harness: %v", err)
	}

	a := activities.New(reg, t.TempDir())
	env := newTestEnv(t)
	env.RegisterActivity(a.RunAgent)

	in := activities.RunAgentInput{
		RunID:          "run-1",
		AgentName:      "coder",
		Invocation:     0,
		Harness:        "capture",
		PromptTemplate: tmplPath,
		Params: activities.PromptParams{
			Task:            "write the thing",
			Feedback:        "make it faster",
			ValidationError: "missing status",
			HumanAnswer:     "yes, proceed",
			SignalPayload:   "approved by CI",
		},
	}

	val, err := env.ExecuteActivity(a.RunAgent, in)
	if err != nil {
		t.Fatalf("ExecuteActivity: %v", err)
	}
	var out activities.RunAgentOutput
	if err := val.Get(&out); err != nil {
		t.Fatalf("decode result: %v", err)
	}

	want := "Task: write the thing\nFeedback: make it faster\nValidationError: missing status\nHumanAnswer: yes, proceed\nSignalPayload: approved by CI"
	if h.gotPrompt != want {
		t.Fatalf("rendered prompt = %q, want %q", h.gotPrompt, want)
	}
	if h.gotRequest.AgentName != "coder" || h.gotRequest.Invocation != 0 {
		t.Fatalf("request AgentName/Invocation = %q/%d, want coder/0", h.gotRequest.AgentName, h.gotRequest.Invocation)
	}
}

func TestRunAgent_WritesRawFileAndReturnsPath(t *testing.T) {
	dir := t.TempDir()
	tmplPath := writeTemplate(t, dir, "prompt.md", "Task: {{.Task}}")

	scripted := config.Envelope{Status: config.StatusCompleted, Message: "done"}
	reg := harness.NewRegistry()
	if err := reg.Register(mock.New(mock.Script{
		"coder": {{Envelope: scripted}},
	})); err != nil {
		t.Fatalf("register mock: %v", err)
	}

	artifactsDir := t.TempDir()
	a := activities.New(reg, artifactsDir)
	env := newTestEnv(t)
	env.RegisterActivity(a.RunAgent)

	in := activities.RunAgentInput{
		RunID:          "run-42",
		AgentName:      "coder",
		Invocation:     0,
		Harness:        "mock",
		PromptTemplate: tmplPath,
		Params:         activities.PromptParams{Task: "do it"},
	}

	val, err := env.ExecuteActivity(a.RunAgent, in)
	if err != nil {
		t.Fatalf("ExecuteActivity: %v", err)
	}
	var out activities.RunAgentOutput
	if err := val.Get(&out); err != nil {
		t.Fatalf("decode result: %v", err)
	}

	wantPath, err := filepath.Abs(filepath.Join(artifactsDir, "run-42", "coder-0.raw.json"))
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}
	if out.RawPath != wantPath {
		t.Fatalf("RawPath = %q, want %q", out.RawPath, wantPath)
	}

	gotBytes, err := os.ReadFile(out.RawPath)
	if err != nil {
		t.Fatalf("read raw file: %v", err)
	}
	envBytes, err := json.Marshal(scripted)
	if err != nil {
		t.Fatalf("marshal expected envelope: %v", err)
	}
	wantBytes, err := json.Marshal(struct {
		Result    string `json:"result"`
		SessionID string `json:"session_id"`
	}{Result: string(envBytes), SessionID: mock.SessionID("coder")})
	if err != nil {
		t.Fatalf("marshal expected wrapper: %v", err)
	}
	if string(gotBytes) != string(wantBytes) {
		t.Fatalf("raw file contents = %q, want %q (byte-for-byte harness stdout)", gotBytes, wantBytes)
	}
}

func TestRunAgent_UnknownHarnessErrors(t *testing.T) {
	dir := t.TempDir()
	tmplPath := writeTemplate(t, dir, "prompt.md", "Task: {{.Task}}")

	reg := harness.NewRegistry() // empty: no harness named "bogus"
	a := activities.New(reg, t.TempDir())
	env := newTestEnv(t)
	env.RegisterActivity(a.RunAgent)

	in := activities.RunAgentInput{
		RunID:          "run-1",
		AgentName:      "coder",
		Harness:        "bogus",
		PromptTemplate: tmplPath,
	}

	_, err := env.ExecuteActivity(a.RunAgent, in)
	if err == nil {
		t.Fatal("ExecuteActivity() succeeded, want error for unknown harness")
	}
	if !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("error = %v, want it to mention the unknown harness name", err)
	}
}

func TestRunAgent_UnreadableTemplatePathErrors(t *testing.T) {
	reg := harness.NewRegistry()
	if err := reg.Register(mock.New(mock.Script{
		"coder": {{Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}}},
	})); err != nil {
		t.Fatalf("register mock: %v", err)
	}

	a := activities.New(reg, t.TempDir())
	env := newTestEnv(t)
	env.RegisterActivity(a.RunAgent)

	in := activities.RunAgentInput{
		RunID:          "run-1",
		AgentName:      "coder",
		Harness:        "mock",
		PromptTemplate: filepath.Join(t.TempDir(), "does-not-exist.md"),
	}

	_, err := env.ExecuteActivity(a.RunAgent, in)
	if err == nil {
		t.Fatal("ExecuteActivity() succeeded, want error for unreadable template path")
	}
}

// followupEnv registers RunAgent with a capturing harness and returns both.
func followupEnv(t *testing.T) (*capturingHarness, *testsuite.TestActivityEnvironment, *activities.Activities) {
	t.Helper()
	h := &capturingHarness{name: "capture"}
	reg := harness.NewRegistry()
	if err := reg.Register(h); err != nil {
		t.Fatalf("register harness: %v", err)
	}
	a := activities.New(reg, t.TempDir())
	env := newTestEnv(t)
	env.RegisterActivity(a.RunAgent)
	return h, env, a
}

func TestRunAgent_FollowupSkipsTemplateAndResumesSession(t *testing.T) {
	h, env, a := followupEnv(t)

	in := activities.RunAgentInput{
		RunID:      "run-1",
		AgentName:  "coder",
		Invocation: 1,
		Harness:    "capture",
		// Deliberately unreadable: a follow-up turn must never touch the template.
		PromptTemplate: filepath.Join(t.TempDir(), "does-not-exist.md"),
		SessionID:      "sess-1",
		Params: activities.PromptParams{
			Task:        "build the thing",
			HumanAnswer: "use postgres",
		},
	}

	if _, err := env.ExecuteActivity(a.RunAgent, in); err != nil {
		t.Fatalf("ExecuteActivity: %v", err)
	}

	if h.gotRequest.SessionID != "sess-1" {
		t.Errorf("RunRequest.SessionID = %q, want %q", h.gotRequest.SessionID, "sess-1")
	}
	if !strings.Contains(h.gotPrompt, "use postgres") {
		t.Errorf("follow-up prompt %q should contain the human answer", h.gotPrompt)
	}
	if strings.Contains(h.gotPrompt, "build the thing") {
		t.Errorf("follow-up prompt %q must not repeat the task — the session already has it", h.gotPrompt)
	}
}

// TestRunAgent_FollowupPriority asserts the follow-up builder's precedence:
// ValidationError wins over everything (a validation retry keeps the turn's
// original params and only adds the error), then HumanAnswer, then
// Feedback and/or SignalPayload combined.
func TestRunAgent_FollowupPriority(t *testing.T) {
	tests := []struct {
		name       string
		params     activities.PromptParams
		wantSubstr []string
		wantAbsent []string
	}{
		{
			name: "validation error wins over human answer",
			params: activities.PromptParams{
				Task:            "t",
				HumanAnswer:     "the answer",
				ValidationError: "missing status field",
			},
			wantSubstr: []string{"missing status field", "corrected JSON envelope"},
			wantAbsent: []string{"the answer"},
		},
		{
			name: "human answer wins over feedback",
			params: activities.PromptParams{
				Task:        "t",
				Feedback:    "old feedback",
				HumanAnswer: "the answer",
			},
			wantSubstr: []string{"NEED_INFO", "the answer"},
			wantAbsent: []string{"old feedback"},
		},
		{
			name: "feedback and signal payload combine",
			params: activities.PromptParams{
				Task:          "t",
				Feedback:      "null pointer in parser",
				SignalPayload: "approved by CI",
			},
			wantSubstr: []string{"null pointer in parser", "approved by CI", "JSON envelope"},
		},
		{
			name:       "all empty falls back to a self-contained continue",
			params:     activities.PromptParams{Task: "t"},
			wantSubstr: []string{"Continue the task and finish with the same JSON envelope format as before."},
			wantAbsent: []string{"Address it"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, env, a := followupEnv(t)
			in := activities.RunAgentInput{
				RunID:          "run-1",
				AgentName:      "coder",
				Harness:        "capture",
				PromptTemplate: filepath.Join(t.TempDir(), "does-not-exist.md"),
				SessionID:      "sess-1",
				Params:         tt.params,
			}
			if _, err := env.ExecuteActivity(a.RunAgent, in); err != nil {
				t.Fatalf("ExecuteActivity: %v", err)
			}
			for _, s := range tt.wantSubstr {
				if !strings.Contains(h.gotPrompt, s) {
					t.Errorf("follow-up %q should contain %q", h.gotPrompt, s)
				}
			}
			for _, s := range tt.wantAbsent {
				if strings.Contains(h.gotPrompt, s) {
					t.Errorf("follow-up %q must not contain %q", h.gotPrompt, s)
				}
			}
		})
	}
}

// TestRunAgent_ReturnsSessionID asserts RunAgent extracts the wrapper's
// session_id into its output, and returns "" when the output has none.
func TestRunAgent_ReturnsSessionID(t *testing.T) {
	dir := t.TempDir()
	tmplPath := writeTemplate(t, dir, "prompt.md", "Task: {{.Task}}")

	scripted := config.Envelope{Status: config.StatusCompleted, Message: "done"}
	reg := harness.NewRegistry()
	if err := reg.Register(mock.New(mock.Script{
		"coder": {{Envelope: scripted}},
	})); err != nil {
		t.Fatalf("register mock: %v", err)
	}
	a := activities.New(reg, t.TempDir())
	env := newTestEnv(t)
	env.RegisterActivity(a.RunAgent)

	val, err := env.ExecuteActivity(a.RunAgent, activities.RunAgentInput{
		RunID: "run-1", AgentName: "coder", Harness: "mock",
		PromptTemplate: tmplPath, Params: activities.PromptParams{Task: "do it"},
	})
	if err != nil {
		t.Fatalf("ExecuteActivity: %v", err)
	}
	var out activities.RunAgentOutput
	if err := val.Get(&out); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if out.SessionID != mock.SessionID("coder") {
		t.Errorf("out.SessionID = %q, want %q", out.SessionID, mock.SessionID("coder"))
	}
}

func TestRunAgent_NoSessionIDInOutputYieldsEmpty(t *testing.T) {
	dir := t.TempDir()
	tmplPath := writeTemplate(t, dir, "prompt.md", "Task: {{.Task}}")

	// capturingHarness returns a bare envelope with no wrapper — the
	// "harness without session support" case.
	h, env, a := followupEnv(t)
	_ = h

	val, err := env.ExecuteActivity(a.RunAgent, activities.RunAgentInput{
		RunID: "run-1", AgentName: "coder", Harness: "capture",
		PromptTemplate: tmplPath, Params: activities.PromptParams{Task: "do it"},
	})
	if err != nil {
		t.Fatalf("ExecuteActivity: %v", err)
	}
	var out activities.RunAgentOutput
	if err := val.Get(&out); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if out.SessionID != "" {
		t.Errorf("out.SessionID = %q, want empty for a session-less harness", out.SessionID)
	}
}

// rawHarness returns a fixed stdout string verbatim, so a test can hand
// RunAgent an exact real-world wrapper shape without a scripted mock (which
// builds its own {result, session_id} wrapper and cannot emit a cost).
type rawHarness struct {
	name string
	raw  string
}

func (h *rawHarness) Name() string { return h.name }

func (h *rawHarness) Run(_ context.Context, _ harness.RunRequest) (string, error) {
	return h.raw, nil
}

// runAgentWithRaw runs RunAgent against a harness whose stdout is exactly
// raw, and returns the decoded output.
func runAgentWithRaw(t *testing.T, raw string) activities.RunAgentOutput {
	t.Helper()

	tmplPath := writeTemplate(t, t.TempDir(), "prompt.md", "Task: {{.Task}}")
	reg := harness.NewRegistry()
	if err := reg.Register(&rawHarness{name: "raw", raw: raw}); err != nil {
		t.Fatalf("register harness: %v", err)
	}
	a := activities.New(reg, t.TempDir())
	env := newTestEnv(t)
	env.RegisterActivity(a.RunAgent)

	val, err := env.ExecuteActivity(a.RunAgent, activities.RunAgentInput{
		RunID: "run-1", AgentName: "coder", Harness: "raw",
		PromptTemplate: tmplPath, Params: activities.PromptParams{Task: "do it"},
	})
	if err != nil {
		t.Fatalf("ExecuteActivity: %v", err)
	}
	var out activities.RunAgentOutput
	if err := val.Get(&out); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	return out
}

// TestRunAgent_SurfacesCost checks the two things this activity is
// responsible for: it puts the cost the harness reported on its output, and it
// treats telemetry it cannot read as "nothing reported" instead of an error —
// an activity error here would trip the RetryPolicy and re-invoke the paid CLI.
// The parse itself (every wrapper shape, both real harnesses, malformed and
// mistyped costs) is covered where it lives, in internal/extract.
func TestRunAgent_SurfacesCost(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		want      float64
		wantKnown bool
	}{
		{
			name:      "wrapper reports a cost",
			raw:       `{"result":"{\"status\":\"COMPLETED\",\"message\":\"done\"}","session_id":"s1","total_cost_usd":1.92}`,
			want:      1.92,
			wantKnown: true,
		},
		{
			name: "unreadable output reports nothing and is not an error",
			raw:  "harness printed a warning and nothing else",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := runAgentWithRaw(t, tt.raw) // fails the test if the activity errored
			if out.CostUSD != tt.want || out.CostKnown != tt.wantKnown {
				t.Errorf("out cost = (%v, %v), want (%v, %v)", out.CostUSD, out.CostKnown, tt.want, tt.wantKnown)
			}
			if out.RawPath == "" {
				t.Error("out.RawPath is empty: the raw file must still be written")
			}
		})
	}
}
