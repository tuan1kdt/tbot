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
