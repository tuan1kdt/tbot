package activities_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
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
	// The mock's stdout is a single result line, so ResultLine reduces it to
	// itself and the raw file is byte-for-byte the harness's stdout. (For a
	// real NDJSON stream the raw file holds only the selected result line —
	// see TestRunAgent_RawFileHoldsOnlyTheResultLine.)
	if want := mockWrapper(t, scripted, "coder"); string(gotBytes) != want {
		t.Fatalf("raw file contents = %q, want %q", gotBytes, want)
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

// --- live output (stream sink + heartbeat digest) ---------------------------

// streamingHarness writes scripted NDJSON lines to req.Stream — the way a
// real CLI line-flushes them — and then returns raw (or err). It exists
// because neither capturingHarness nor rawHarness touches the sink, and the
// scripted mock cannot report a cost.
//
// wrote, when non-nil, is closed once every chunk is in the sink. release,
// when non-nil, blocks Run until the test closes it, which is how a test
// keeps an "agent" running long enough for a heartbeat to fire.
type streamingHarness struct {
	name    string
	chunks  []string
	raw     string
	err     error
	wrote   chan struct{}
	release chan struct{}
}

func (h *streamingHarness) Name() string { return h.name }

func (h *streamingHarness) Run(ctx context.Context, req harness.RunRequest) (string, error) {
	for _, c := range h.chunks {
		if req.Stream != nil {
			_, _ = io.WriteString(req.Stream, c+"\n")
		}
	}
	if h.wrote != nil {
		close(h.wrote)
	}
	if h.release != nil {
		select {
		case <-h.release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	return h.raw, h.err
}

// streamEnv registers h with a fresh RunAgent bound to artifactsDir.
func streamEnv(t *testing.T, artifactsDir string, h harness.Harness) (*testsuite.TestActivityEnvironment, *activities.Activities) {
	t.Helper()
	reg := harness.NewRegistry()
	if err := reg.Register(h); err != nil {
		t.Fatalf("register harness: %v", err)
	}
	a := activities.New(reg, artifactsDir)
	env := newTestEnv(t)
	env.RegisterActivity(a.RunAgent)
	return env, a
}

// streamPath is where RunAgent must put an invocation's live output.
func streamPath(artifactsDir, runID, agent string, invocation int) string {
	return filepath.Join(artifactsDir, runID, fmt.Sprintf("%s-%d.stream.jsonl", agent, invocation))
}

// TestRunAgent_WritesStreamFile pins the sink's exact path and contents.
// The path is a contract with the UI, which discovers live output by
// filename pattern alone; the contents are the mock's scripted chunks
// followed by its wrapper line, mirroring real NDJSON whose last line is
// the result object.
func TestRunAgent_WritesStreamFile(t *testing.T) {
	tmplPath := writeTemplate(t, t.TempDir(), "prompt.md", "Task: {{.Task}}")
	artifactsDir := t.TempDir()

	scripted := config.Envelope{Status: config.StatusCompleted, Message: "done"}
	chunks := []string{
		`{"type":"system","subtype":"init","tools":["Read","Edit"]}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"main.go"}}]}}`,
	}
	env, a := streamEnv(t, artifactsDir, mock.New(mock.Script{
		"coder": {{Envelope: scripted, Chunks: chunks}},
	}))

	val, err := env.ExecuteActivity(a.RunAgent, activities.RunAgentInput{
		RunID: "run-7", AgentName: "coder", Invocation: 2, Harness: "mock",
		PromptTemplate: tmplPath, Params: activities.PromptParams{Task: "do it"},
	})
	if err != nil {
		t.Fatalf("ExecuteActivity: %v", err)
	}
	var out activities.RunAgentOutput
	if err := val.Get(&out); err != nil {
		t.Fatalf("decode result: %v", err)
	}

	got, err := os.ReadFile(streamPath(artifactsDir, "run-7", "coder", 2))
	if err != nil {
		t.Fatalf("read stream file: %v", err)
	}
	want := chunks[0] + "\n" + chunks[1] + "\n" + wrapperLine(t, scripted, "coder")
	if string(got) != want {
		t.Errorf("stream file =\n%q\nwant\n%q", got, want)
	}
}

// TestRunAgent_RawFileHoldsOnlyTheResultLine pins where an NDJSON
// transcript is allowed to live: on the .stream.jsonl sink, once.
//
// `--output-format stream-json --verbose` makes stdout the whole event log,
// including every tool_use input and every tool_result body — an amount of
// data bounded only by what the agent chose to do. Writing that to
// .raw.json as well would put an agent-chosen number of megabytes on disk
// twice per invocation and make ValidateOutput read the larger copy back
// whole. The raw file therefore holds the selected result line, which is
// the only line any consumer of it ever looks at, and everything the
// activity returns (envelope, session id, cost) must still be extractable
// from it.
func TestRunAgent_RawFileHoldsOnlyTheResultLine(t *testing.T) {
	tmplPath := writeTemplate(t, t.TempDir(), "prompt.md", "Task: {{.Task}}")
	artifactsDir := t.TempDir()

	const resultLine = `{"type":"result","subtype":"success","result":"{\"status\":\"COMPLETED\",\"message\":\"ok\"}","session_id":"sess-1","total_cost_usd":0.25}`
	transcript := `{"type":"system","subtype":"init"}` + "\n" +
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"main.go"}}]}}` + "\n" +
		resultLine + "\n"

	env, a := streamEnv(t, artifactsDir, &streamingHarness{
		name: "streamer", chunks: []string{transcript}, raw: transcript,
	})

	val, err := env.ExecuteActivity(a.RunAgent, activities.RunAgentInput{
		RunID: "run-9", AgentName: "coder", Invocation: 0, Harness: "streamer",
		PromptTemplate: tmplPath, Params: activities.PromptParams{Task: "do it"},
	})
	if err != nil {
		t.Fatalf("ExecuteActivity: %v", err)
	}
	var out activities.RunAgentOutput
	if err := val.Get(&out); err != nil {
		t.Fatalf("decode result: %v", err)
	}

	gotRaw, err := os.ReadFile(out.RawPath)
	if err != nil {
		t.Fatalf("read raw file: %v", err)
	}
	if string(gotRaw) != resultLine {
		t.Errorf("raw file =\n%q\nwant only the result line\n%q", gotRaw, resultLine)
	}
	// The transcript is not lost — it is on the sink, in full.
	gotStream, err := os.ReadFile(streamPath(artifactsDir, "run-9", "coder", 0))
	if err != nil {
		t.Fatalf("read stream file: %v", err)
	}
	if string(gotStream) != transcript+"\n" {
		t.Errorf("stream file =\n%q\nwant the full transcript\n%q", gotStream, transcript)
	}
	if out.SessionID != "sess-1" {
		t.Errorf("SessionID = %q, want %q", out.SessionID, "sess-1")
	}
	if out.CostUSD != 0.25 || !out.CostKnown {
		t.Errorf("cost = (%v, %v), want (0.25, true)", out.CostUSD, out.CostKnown)
	}
}

// wrapperLine is the mock's result-event wrapper as the sink's final line.
// The "type":"result" is what makes it a genuine NDJSON result event, so the
// mock's stream ends the same way a real claude stream does.
func wrapperLine(t *testing.T, env config.Envelope, agent string) string {
	t.Helper()
	return mockWrapper(t, env, agent) + "\n"
}

// mockWrapper is the exact stdout the mock harness returns for env/agent.
func mockWrapper(t *testing.T, env config.Envelope, agent string) string {
	t.Helper()
	envBytes, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	wrapped, err := json.Marshal(struct {
		Type      string `json:"type"`
		Subtype   string `json:"subtype"`
		Result    string `json:"result"`
		SessionID string `json:"session_id"`
	}{Type: "result", Subtype: "success", Result: string(envBytes), SessionID: mock.SessionID(agent)})
	if err != nil {
		t.Fatalf("marshal wrapper: %v", err)
	}
	return string(wrapped)
}

// TestRunAgent_StreamFileTruncatedOnRetry covers what Temporal's
// RetryPolicy does to this file: a retry re-runs the same
// RunID/agent/invocation, so it lands on the same filename. O_TRUNC means
// the survivor describes ONE attempt — the same one the .raw.json beside it
// describes. Appending would splice two attempts together and leave a tail
// ending on the dead attempt's output.
func TestRunAgent_StreamFileTruncatedOnRetry(t *testing.T) {
	tmplPath := writeTemplate(t, t.TempDir(), "prompt.md", "Task: {{.Task}}")
	artifactsDir := t.TempDir()

	run := func(chunk, raw string) {
		t.Helper()
		env, a := streamEnv(t, artifactsDir, &streamingHarness{name: "streamer", chunks: []string{chunk}, raw: raw})
		if _, err := env.ExecuteActivity(a.RunAgent, activities.RunAgentInput{
			RunID: "run-retry", AgentName: "coder", Invocation: 0, Harness: "streamer",
			PromptTemplate: tmplPath, Params: activities.PromptParams{Task: "do it"},
		}); err != nil {
			t.Fatalf("ExecuteActivity: %v", err)
		}
	}

	const first = `{"type":"result","subtype":"error_during_execution","is_error":true}`
	const second = `{"type":"result","subtype":"success","is_error":false}`
	run(first, `{"result":"{\"status\":\"FAILED\",\"message\":\"boom\"}","session_id":"s1"}`)
	run(second, `{"result":"{\"status\":\"COMPLETED\",\"message\":\"ok\"}","session_id":"s1"}`)

	got, err := os.ReadFile(streamPath(artifactsDir, "run-retry", "coder", 0))
	if err != nil {
		t.Fatalf("read stream file: %v", err)
	}
	if strings.Contains(string(got), first) {
		t.Errorf("stream file still contains the first attempt's output:\n%s", got)
	}
	if !strings.Contains(string(got), second) {
		t.Errorf("stream file is missing the second attempt's output:\n%s", got)
	}
	if n := strings.Count(string(got), `"type":"result"`); n != 1 {
		t.Errorf("stream file has %d result lines, want exactly 1 — two spliced attempts break last-result selection", n)
	}
}

// TestRunAgent_StreamOpenFailureIsNotFatal is the load-bearing one: live
// output is observability layered onto a PAID CLI invocation, so a sink
// that cannot be opened must not fail the activity. Failing would trip
// Temporal's RetryPolicy and re-invoke — re-pay for — the agent.
//
// A directory sitting where the stream file belongs fails only the
// os.OpenFile, leaving every other path (raw file, session, cost) intact.
func TestRunAgent_StreamOpenFailureIsNotFatal(t *testing.T) {
	tmplPath := writeTemplate(t, t.TempDir(), "prompt.md", "Task: {{.Task}}")
	artifactsDir := t.TempDir()

	blocked := streamPath(artifactsDir, "run-1", "coder", 0)
	if err := os.MkdirAll(blocked, 0o755); err != nil {
		t.Fatalf("pre-create blocking directory: %v", err)
	}

	raw := `{"result":"{\"status\":\"COMPLETED\",\"message\":\"ok\"}","session_id":"sess-9","total_cost_usd":2.5}`
	env, a := streamEnv(t, artifactsDir, &streamingHarness{
		name: "streamer", chunks: []string{`{"type":"system","subtype":"init"}`}, raw: raw,
	})

	val, err := env.ExecuteActivity(a.RunAgent, activities.RunAgentInput{
		RunID: "run-1", AgentName: "coder", Invocation: 0, Harness: "streamer",
		PromptTemplate: tmplPath, Params: activities.PromptParams{Task: "do it"},
	})
	if err != nil {
		t.Fatalf("ExecuteActivity errored on an unopenable stream sink: %v", err)
	}
	var out activities.RunAgentOutput
	if err := val.Get(&out); err != nil {
		t.Fatalf("decode result: %v", err)
	}

	wantRaw, err := filepath.Abs(filepath.Join(artifactsDir, "run-1", "coder-0.raw.json"))
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}
	if out.RawPath != wantRaw {
		t.Errorf("RawPath = %q, want %q", out.RawPath, wantRaw)
	}
	if out.SessionID != "sess-9" {
		t.Errorf("SessionID = %q, want %q", out.SessionID, "sess-9")
	}
	if out.CostUSD != 2.5 || !out.CostKnown {
		t.Errorf("cost = (%v, %v), want (2.5, true)", out.CostUSD, out.CostKnown)
	}
}

// TestRunAgent_PartialStreamSurvivesHarnessError keeps the debugging
// artifact: when the harness fails partway, the activity still fails — but
// whatever the agent managed to emit stays on disk, which is exactly what a
// human investigating that failure opens.
func TestRunAgent_PartialStreamSurvivesHarnessError(t *testing.T) {
	tmplPath := writeTemplate(t, t.TempDir(), "prompt.md", "Task: {{.Task}}")
	artifactsDir := t.TempDir()

	chunks := []string{
		`{"type":"system","subtype":"init"}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"go build ./..."}}]}}`,
	}
	env, a := streamEnv(t, artifactsDir, &streamingHarness{
		name: "streamer", chunks: chunks, err: errors.New("cli exited 1"),
	})

	_, err := env.ExecuteActivity(a.RunAgent, activities.RunAgentInput{
		RunID: "run-2", AgentName: "coder", Invocation: 0, Harness: "streamer",
		PromptTemplate: tmplPath, Params: activities.PromptParams{Task: "do it"},
	})
	if err == nil {
		t.Fatal("ExecuteActivity succeeded, want the harness error surfaced as before")
	}

	got, err := os.ReadFile(streamPath(artifactsDir, "run-2", "coder", 0))
	if err != nil {
		t.Fatalf("read partial stream file: %v", err)
	}
	if want := chunks[0] + "\n" + chunks[1] + "\n"; string(got) != want {
		t.Errorf("partial stream file = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(artifactsDir, "run-2", "coder-0.raw.json")); !os.IsNotExist(err) {
		t.Errorf("raw file exists after a harness error; only the stream file should survive (stat err = %v)", err)
	}
}

// TestRunAgent_HeartbeatCarriesDigest walks the whole Phase-2 path inside
// the worker: sink bytes -> tap digest -> activity.RecordHeartbeat details.
// internal/ui reads those details back out of DescribeWorkflowExecution;
// that half is covered in internal/ui.
//
// The interval is shortened because production is 30s. Note the SDK
// delivers the FIRST heartbeat immediately and then batches the rest for
// ~80% of the HeartbeatTimeout, so the assertion is on the first one — the
// same ~48s-granular behaviour production sees, only sped up.
func TestRunAgent_HeartbeatCarriesDigest(t *testing.T) {
	defer activities.SetHeartbeatInterval(100 * time.Millisecond)()

	tmplPath := writeTemplate(t, t.TempDir(), "prompt.md", "Task: {{.Task}}")
	artifactsDir := t.TempDir()

	h := &streamingHarness{
		name: "streamer",
		chunks: []string{
			`{"type":"system","subtype":"init"}`,
			`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"src/foo.go"}}]}}`,
		},
		raw:     `{"result":"{\"status\":\"COMPLETED\",\"message\":\"ok\"}","session_id":"s1"}`,
		wrote:   make(chan struct{}),
		release: make(chan struct{}),
	}
	env, a := streamEnv(t, artifactsDir, h)

	// Buffered and non-blocking: the listener runs on the heartbeat
	// goroutine, which stopHeartbeat joins synchronously — a listener that
	// blocked would hang the activity's return.
	beats := make(chan activities.AgentHeartbeat, 16)
	env.SetOnActivityHeartbeatListener(func(_ *activity.Info, details converter.EncodedValues) {
		var hb activities.AgentHeartbeat
		if err := details.Get(&hb); err != nil {
			return
		}
		select {
		case beats <- hb:
		default:
		}
	})

	var wg sync.WaitGroup
	wg.Add(1)
	var runErr error
	go func() {
		defer wg.Done()
		_, runErr = env.ExecuteActivity(a.RunAgent, activities.RunAgentInput{
			RunID: "run-3", AgentName: "coder", Invocation: 0, Harness: "streamer",
			PromptTemplate: tmplPath, Params: activities.PromptParams{Task: "do it"},
		})
	}()

	<-h.wrote // both chunks are in the tap before the first tick can fire
	var hb activities.AgentHeartbeat
	select {
	case hb = <-beats:
	case <-time.After(10 * time.Second):
		close(h.release)
		wg.Wait()
		t.Fatal("no heartbeat details arrived within 10s")
	}
	close(h.release)
	wg.Wait()

	if runErr != nil {
		t.Fatalf("ExecuteActivity: %v", runErr)
	}
	if hb.Agent != "coder" {
		t.Errorf("Agent = %q, want %q — the UI has no other way to attribute a pending activity to a branch", hb.Agent, "coder")
	}
	if hb.Line != "Edit(src/foo.go)" {
		t.Errorf("Line = %q, want %q", hb.Line, "Edit(src/foo.go)")
	}
	if hb.Events != 2 {
		t.Errorf("Events = %d, want 2", hb.Events)
	}
	if hb.ElapsedSec < 0 {
		t.Errorf("ElapsedSec = %d, want >= 0", hb.ElapsedSec)
	}
}

// TestRunAgent_ForwardsModel asserts the config's per-agent model reaches the
// harness verbatim on RunRequest, and that an unset one stays unset (the
// adapters read "" as "omit the flag").
func TestRunAgent_ForwardsModel(t *testing.T) {
	for _, model := range []string{"claude-opus-5", ""} {
		t.Run("model="+model, func(t *testing.T) {
			h, env, a := followupEnv(t)

			in := activities.RunAgentInput{
				RunID:          "run-1",
				AgentName:      "coder",
				Invocation:     1,
				Harness:        "capture",
				Model:          model,
				PromptTemplate: filepath.Join(t.TempDir(), "does-not-exist.md"),
				SessionID:      "sess-1",
				Params:         activities.PromptParams{Task: "build the thing"},
			}
			if _, err := env.ExecuteActivity(a.RunAgent, in); err != nil {
				t.Fatalf("ExecuteActivity: %v", err)
			}
			if h.gotRequest.Model != model {
				t.Errorf("RunRequest.Model = %q, want %q", h.gotRequest.Model, model)
			}
		})
	}
}
