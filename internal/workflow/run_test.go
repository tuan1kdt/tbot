package workflow_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/testsuite"

	"github.com/tuanla/tbot/internal/activities"
	"github.com/tuanla/tbot/internal/config"
	"github.com/tuanla/tbot/internal/workflow"
)

// anyArg matches any argument, exactly like testify's mock.Anything (which
// is nothing more than the string constant "mock.Anything" — see
// (mock.Arguments).Diff's default case in the testify version the SDK
// depends on). tbot's permitted dependency list is deliberately short, so
// this spells the same wildcard without importing testify just to reach
// one constant.
const anyArg = "mock.Anything"

// noopLogger discards all output: several scenarios below intentionally
// exercise terminal-but-not-error paths, and the SDK's default logger would
// otherwise print noise for each one.
type noopLogger struct{}

func (noopLogger) Debug(string, ...interface{}) {}
func (noopLogger) Info(string, ...interface{})  {}
func (noopLogger) Warn(string, ...interface{})  {}
func (noopLogger) Error(string, ...interface{}) {}

// rawPath is the fake RawPath the RunAgent mock hands back for a given
// agent/invocation; the ValidateOutput mock reads it back to decide which
// scripted result to return, so a test's ValidateOutput script can be
// keyed purely on (agent, invocation) without any shared call counter.
func rawPath(agent string, invocation int) string {
	return fmt.Sprintf("%s-%d.raw.json", agent, invocation)
}

// script maps a RawPath (see rawPath) to the ValidateOutputResult a test
// wants ValidateOutput to return for it.
type script map[string]activities.ValidateOutputResult

// scriptedValidate returns a ValidateOutput mock implementation driven by
// s. A RawPath missing from s fails the test via t.Errorf (safe to call
// from the mock's own goroutine, unlike Fatalf) and returns an invalid
// result so the workflow still terminates instead of hanging.
func scriptedValidate(t *testing.T, s script) func(context.Context, activities.ValidateOutputInput) (activities.ValidateOutputResult, error) {
	return func(_ context.Context, in activities.ValidateOutputInput) (activities.ValidateOutputResult, error) {
		res, ok := s[in.RawPath]
		if !ok {
			t.Errorf("unscripted ValidateOutput call for RawPath %q", in.RawPath)
			return activities.ValidateOutputResult{Valid: false, Errors: []string{"unscripted"}}, nil
		}
		return res, nil
	}
}

// newTestEnv returns a TestWorkflowEnvironment with workflow.Run and the
// two activity names registered (so env.OnActivity(name, ...) doesn't
// panic for an unregistered activity). It registers no real activity
// bodies: every test supplies its own via OnActivity(...).Return(...).
func newTestEnv(t *testing.T) *testsuite.TestWorkflowEnvironment {
	t.Helper()
	suite := &testsuite.WorkflowTestSuite{}
	suite.SetLogger(noopLogger{})
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterWorkflow(workflow.Run)

	env.RegisterActivityWithOptions(
		func(context.Context, activities.RunAgentInput) (activities.RunAgentOutput, error) {
			return activities.RunAgentOutput{}, nil
		},
		activity.RegisterOptions{Name: activities.RunAgentActivity},
	)
	env.RegisterActivityWithOptions(
		func(context.Context, activities.ValidateOutputInput) (activities.ValidateOutputResult, error) {
			return activities.ValidateOutputResult{}, nil
		},
		activity.RegisterOptions{Name: activities.ValidateOutputActivity},
	)
	env.RegisterActivityWithOptions(
		func(context.Context, activities.PrepareWorktreeInput) (activities.PrepareWorktreeOutput, error) {
			return activities.PrepareWorktreeOutput{}, nil
		},
		activity.RegisterOptions{Name: activities.PrepareWorktreeActivity},
	)
	env.RegisterActivityWithOptions(
		func(context.Context, activities.CleanupWorktreesInput) error {
			return nil
		},
		activity.RegisterOptions{Name: activities.CleanupWorktreesActivity},
	)
	env.RegisterActivityWithOptions(
		func(_ context.Context, in activities.PublishArtifactInput) (activities.PublishArtifactOutput, error) {
			// Pass-through default: tests that don't care about publishing
			// (most of them) see the envelope's artifacts unchanged rather
			// than a zero value that would silently drop them.
			return activities.PublishArtifactOutput{Artifacts: in.Artifacts}, nil
		},
		activity.RegisterOptions{Name: activities.PublishArtifactActivity},
	)
	return env
}

// mustGetState queries GetState and decodes the result.
func mustGetState(t *testing.T, env *testsuite.TestWorkflowEnvironment) workflow.State {
	t.Helper()
	encoded, err := env.QueryWorkflow(workflow.GetStateQuery)
	if err != nil {
		t.Fatalf("QueryWorkflow(%s): %v", workflow.GetStateQuery, err)
	}
	var state workflow.State
	if err := encoded.Get(&state); err != nil {
		t.Fatalf("decode %s result: %v", workflow.GetStateQuery, err)
	}
	return state
}

// mustGetResult asserts the workflow completed without error and decodes
// its RunResult.
func mustGetResult(t *testing.T, env *testsuite.TestWorkflowEnvironment) workflow.RunResult {
	t.Helper()
	if !env.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	var result workflow.RunResult
	if err := env.GetWorkflowResult(&result); err != nil {
		t.Fatalf("GetWorkflowResult: %v", err)
	}
	return result
}

// recordingRunAgent returns a RunAgent mock implementation that appends
// every input it sees to *calls (guarded by mu, since mock callbacks run on
// their own goroutine) and hands back a RawPath encoding (AgentName,
// Invocation) for a paired ValidateOutput script to key off.
func recordingRunAgent(mu *sync.Mutex, calls *[]activities.RunAgentInput) func(context.Context, activities.RunAgentInput) (activities.RunAgentOutput, error) {
	return func(_ context.Context, in activities.RunAgentInput) (activities.RunAgentOutput, error) {
		mu.Lock()
		*calls = append(*calls, in)
		mu.Unlock()
		return activities.RunAgentOutput{
			RawPath:   rawPath(in.AgentName, in.Invocation),
			SessionID: "sess-" + in.AgentName,
		}, nil
	}
}

func TestRun_HappyPath(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, To: "tester"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "coder done"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted || result.FinalAgent != "tester" || result.FinalStatus != config.StatusTested {
		t.Fatalf("result = %+v, want Outcome=COMPLETED FinalAgent=tester FinalStatus=TESTED", result)
	}

	state := mustGetState(t, env)
	if state.Agents["coder"].Invocations != 1 || state.Agents["tester"].Invocations != 1 {
		t.Fatalf("Agents invocations = %+v, want coder=1 tester=1", state.Agents)
	}
}

func TestRun_WaitEdgeDelaysThenProceeds(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, To: "tester", Wait: "2m"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "coder done"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
	}))

	env.RegisterDelayedCallback(func() {
		mu.Lock()
		defer mu.Unlock()
		if len(calls) != 1 {
			t.Errorf("RunAgent call count at +1m = %d, want 1 (downstream agent must wait)", len(calls))
		}
	}, time.Minute)

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted || result.FinalAgent != "tester" || result.FinalStatus != config.StatusTested {
		t.Fatalf("result = %+v, want Outcome=COMPLETED FinalAgent=tester FinalStatus=TESTED", result)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("RunAgent call count = %d, want 2 (coder then tester)", len(calls))
	}
}

func TestRun_SignalEdgeProceedsWithPayloadAndReportsWaitingState(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, To: "tester", Signal: "pr-approved"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m", SignalTimeout: "10m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "coder done"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
	}))

	env.RegisterDelayedCallback(func() {
		state := mustGetState(t, env)
		if state.Phase != "waiting_signal" {
			t.Errorf("state.Phase = %q, want %q while waiting on signal edge", state.Phase, "waiting_signal")
		}
		if state.WaitingSignal != "pr-approved" {
			t.Errorf("state.WaitingSignal = %q, want %q", state.WaitingSignal, "pr-approved")
		}
		env.SignalWorkflow("pr-approved", "approved by CI")
	}, time.Minute)

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted || result.FinalAgent != "tester" || result.FinalStatus != config.StatusTested {
		t.Fatalf("result = %+v, want Outcome=COMPLETED FinalAgent=tester FinalStatus=TESTED", result)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("RunAgent call count = %d, want 2 (coder then tester)", len(calls))
	}
	if calls[1].Params.SignalPayload != "approved by CI" {
		t.Fatalf("tester Params.SignalPayload = %q, want %q", calls[1].Params.SignalPayload, "approved by CI")
	}
}

func TestRun_SignalEdgeTimeoutEscalates(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, To: "tester", Signal: "pr-approved"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m", SignalTimeout: "10m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "coder done"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeEscalated || result.FinalAgent != "coder" || result.FinalStatus != config.StatusCompleted {
		t.Fatalf("result = %+v, want Outcome=ESCALATED FinalAgent=coder FinalStatus=COMPLETED", result)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("RunAgent call count = %d, want 1 (must time out before invoking downstream agent)", len(calls))
	}
}

func TestRun_CriticLoopBudgetExhausted(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, To: "tester"},
			{From: "tester", On: config.StatusBugDetected, To: "coder", Loop: true},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(
		func(_ context.Context, in activities.RunAgentInput) (activities.RunAgentOutput, error) {
			return activities.RunAgentOutput{RawPath: rawPath(in.AgentName, in.Invocation)}, nil
		},
	)
	// tester always reports BUG_DETECTED, coder always reports COMPLETED,
	// so every pass around the loop is identical: the run can only end via
	// the loop budget.
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(
		func(_ context.Context, in activities.ValidateOutputInput) (activities.ValidateOutputResult, error) {
			if strings.HasPrefix(in.RawPath, "coder-") {
				return activities.ValidateOutputResult{Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "coder done"}}, nil
			}
			return activities.ValidateOutputResult{Valid: true, Envelope: config.Envelope{Status: config.StatusBugDetected, Message: "bug found"}}, nil
		},
	)

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeBudgetExhausted || result.FinalAgent != "tester" || result.FinalStatus != config.StatusBugDetected {
		t.Fatalf("result = %+v, want Outcome=BUDGET_EXHAUSTED FinalAgent=tester FinalStatus=BUG_DETECTED", result)
	}

	state := mustGetState(t, env)
	if state.Loops["tester->coder"] != 5 {
		t.Fatalf("Loops[tester->coder] = %d, want 5", state.Loops["tester->coder"])
	}
	if state.BudgetRemaining != 0 {
		t.Fatalf("BudgetRemaining = %d, want 0", state.BudgetRemaining)
	}
}

func TestRun_FeedbackPropagated(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, To: "tester"},
			{From: "tester", On: config.StatusBugDetected, To: "coder", Loop: true},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "first pass"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusBugDetected, Message: "fix the off-by-one in parse()"}},
		rawPath("coder", 1):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "fixed"}},
		rawPath("tester", 1): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})
	_ = mustGetResult(t, env)

	mu.Lock()
	defer mu.Unlock()
	var found bool
	for _, c := range calls {
		if c.AgentName == "coder" && c.Invocation == 1 {
			found = true
			if c.Params.Feedback != "fix the off-by-one in parse()" {
				t.Fatalf("coder retry Params.Feedback = %q, want tester's envelope message", c.Params.Feedback)
			}
		}
	}
	if !found {
		t.Fatal("coder was never re-invoked after the loop")
	}
}

func TestRun_ValidationRetryRecovers(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder": {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0): {Valid: false, Errors: []string{"missing field status"}},
		rawPath("coder", 1): {Valid: false, Errors: []string{"missing field message"}},
		rawPath("coder", 2): {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("Outcome = %s, want COMPLETED", result.Outcome)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 3 {
		t.Fatalf("RunAgent call count = %d, want 3", len(calls))
	}
	for i, c := range calls {
		if c.Invocation != i {
			t.Fatalf("calls[%d].Invocation = %d, want %d", i, c.Invocation, i)
		}
	}
	if calls[1].Params.ValidationError != "missing field status" {
		t.Fatalf("calls[1].Params.ValidationError = %q, want %q", calls[1].Params.ValidationError, "missing field status")
	}
	if calls[2].Params.ValidationError != "missing field message" {
		t.Fatalf("calls[2].Params.ValidationError = %q, want %q", calls[2].Params.ValidationError, "missing field message")
	}
}

func TestRun_ValidationRetryExhausted(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder": {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	// Four consecutive invalid results: 1 initial attempt + 3 retries
	// (validation_retry_max) is the last allowed attempt, so the 4th
	// invalid result exhausts the budget.
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(
		func(_ context.Context, in activities.ValidateOutputInput) (activities.ValidateOutputResult, error) {
			return activities.ValidateOutputResult{Valid: false, Errors: []string{"still invalid: " + in.RawPath}}, nil
		},
	)

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeFailed {
		t.Fatalf("Outcome = %s, want FAILED", result.Outcome)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 4 {
		t.Fatalf("RunAgent call count = %d, want 4 (1 initial + 3 retries)", len(calls))
	}
}

func TestRun_NeedInfoTimeoutEscalates(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder": {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusNeedInfo, To: "human"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "10m"},
	}

	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(
		func(_ context.Context, in activities.RunAgentInput) (activities.RunAgentOutput, error) {
			return activities.RunAgentOutput{RawPath: rawPath(in.AgentName, in.Invocation)}, nil
		},
	)
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(
		func(_ context.Context, in activities.ValidateOutputInput) (activities.ValidateOutputResult, error) {
			return activities.ValidateOutputResult{Valid: true, Envelope: config.Envelope{Status: config.StatusNeedInfo, Message: "need clarification"}}, nil
		},
	)
	// No signal is ever sent: the test environment's virtual clock
	// advances straight past need_info_timeout.

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeEscalated || result.FinalAgent != "coder" || result.FinalStatus != config.StatusNeedInfo {
		t.Fatalf("result = %+v, want Outcome=ESCALATED FinalAgent=coder FinalStatus=NEED_INFO", result)
	}
}

func TestRun_NeedInfoAnswered(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder": {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusNeedInfo, To: "human"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "10m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusNeedInfo, Message: "need clarification"}},
		rawPath("coder", 1): {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done, thanks"}},
	}))

	// Sent well before need_info_timeout (10m).
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.HumanAnswerSignal, "use option B")
	}, time.Minute)

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("Outcome = %s, want COMPLETED", result.Outcome)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("RunAgent call count = %d, want 2", len(calls))
	}
	if calls[1].AgentName != "coder" || calls[1].Params.HumanAnswer != "use option B" {
		t.Fatalf("resumed call = %+v, want AgentName=coder Params.HumanAnswer=%q", calls[1], "use option B")
	}
}

func TestRun_HumanLoopEdgeDoesNotConsumeLoopBudget(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder": {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusNeedInfo, To: "human", Loop: true},
		},
		Budgets: config.Budgets{CriticLoopMax: 1, ValidationRetryMax: 3, NeedInfoTimeout: "10m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusNeedInfo, Message: "need first answer"}},
		rawPath("coder", 1): {Valid: true, Envelope: config.Envelope{Status: config.StatusNeedInfo, Message: "need second answer"}},
		rawPath("coder", 2): {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
	}))

	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.HumanAnswerSignal, "first answer")
	}, time.Minute)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.HumanAnswerSignal, "second answer")
	}, 2*time.Minute)

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted || result.FinalAgent != "coder" || result.FinalStatus != config.StatusCompleted {
		t.Fatalf("result = %+v, want Outcome=COMPLETED FinalAgent=coder FinalStatus=COMPLETED", result)
	}

	state := mustGetState(t, env)
	if state.BudgetRemaining != 1 {
		t.Fatalf("BudgetRemaining = %d, want 1 (human loop edges must not consume critic loop budget)", state.BudgetRemaining)
	}
	if state.Loops["coder->human"] != 0 {
		t.Fatalf("Loops[coder->human] = %d, want 0 (human loop edges must not increment loop counters)", state.Loops["coder->human"])
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 3 {
		t.Fatalf("RunAgent call count = %d, want 3 (initial + 2 resumed calls)", len(calls))
	}
	if calls[1].Params.HumanAnswer != "first answer" {
		t.Fatalf("calls[1].Params.HumanAnswer = %q, want %q", calls[1].Params.HumanAnswer, "first answer")
	}
	if calls[2].Params.HumanAnswer != "second answer" {
		t.Fatalf("calls[2].Params.HumanAnswer = %q, want %q", calls[2].Params.HumanAnswer, "second answer")
	}
}

func TestRun_ExactBeatsWildcard(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, To: "tester"},
			{From: "tester", On: config.StatusNeedInfo, To: "human"}, // exact: should win
			{From: "*", On: config.StatusNeedInfo, To: "coder"},      // wildcard: should lose
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "10m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "coder done"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusNeedInfo, Message: "need clarification"}},
		rawPath("tester", 1): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
	}))

	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.HumanAnswerSignal, "clarified")
	}, time.Minute)

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	// If the wildcard had won, the run would route straight to "coder"
	// with no pause and no terminal TESTED status from tester.
	if result.Outcome != workflow.OutcomeCompleted || result.FinalAgent != "tester" || result.FinalStatus != config.StatusTested {
		t.Fatalf("result = %+v, want Outcome=COMPLETED FinalAgent=tester FinalStatus=TESTED (exact edge to human, not wildcard to coder)", result)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 3 {
		t.Fatalf("RunAgent call count = %d, want 3 (coder once, tester twice)", len(calls))
	}
	// The human pause re-runs the emitting agent (tester), never the
	// wildcard edge's To ("coder").
	if calls[2].AgentName != "tester" || calls[2].Params.HumanAnswer != "clarified" {
		t.Fatalf("resumed call = %+v, want AgentName=tester Params.HumanAnswer=%q", calls[2], "clarified")
	}
}

// fakePrepareWorktree returns a PrepareWorktree mock that records every
// input it sees (guarded by mu) and hands back a deterministic
// Path/Branch pair derived from the input, so a test can assert
// RunAgentInput.Workdir against it without depending on real git.
func fakePrepareWorktree(mu *sync.Mutex, calls *[]activities.PrepareWorktreeInput) func(context.Context, activities.PrepareWorktreeInput) (activities.PrepareWorktreeOutput, error) {
	return func(_ context.Context, in activities.PrepareWorktreeInput) (activities.PrepareWorktreeOutput, error) {
		mu.Lock()
		*calls = append(*calls, in)
		mu.Unlock()
		return activities.PrepareWorktreeOutput{
			Path:   fmt.Sprintf("%s/.tbot/worktrees/%s/%s", in.RepoPath, in.ShortRunID, in.Agent),
			Branch: fmt.Sprintf("tbot/%s/%s", in.ShortRunID, in.Agent),
		}, nil
	}
}

// fakeCleanupWorktrees returns a CleanupWorktrees mock that records every
// input it sees (guarded by mu) and returns err.
func fakeCleanupWorktrees(mu *sync.Mutex, calls *[]activities.CleanupWorktreesInput, err error) func(context.Context, activities.CleanupWorktreesInput) error {
	return func(_ context.Context, in activities.CleanupWorktreesInput) error {
		mu.Lock()
		*calls = append(*calls, in)
		mu.Unlock()
		return err
	}
}

func TestRun_WorktreeWiring(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, To: "tester"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var prepCalls []activities.PrepareWorktreeInput
	var cleanupCalls []activities.CleanupWorktreesInput
	env.OnActivity(activities.PrepareWorktreeActivity, anyArg, anyArg).Return(fakePrepareWorktree(&mu, &prepCalls))
	env.OnActivity(activities.CleanupWorktreesActivity, anyArg, anyArg).Return(fakeCleanupWorktrees(&mu, &cleanupCalls, nil))

	var runCalls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &runCalls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "coder done"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing", RepoPath: "/repo"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("Outcome = %s, want COMPLETED", result.Outcome)
	}

	mu.Lock()
	defer mu.Unlock()

	if len(prepCalls) != 2 {
		t.Fatalf("PrepareWorktree call count = %d, want 2 (once per agent turn)", len(prepCalls))
	}
	shortID := prepCalls[0].ShortRunID
	if shortID == "" || len(shortID) > 8 {
		t.Fatalf("ShortRunID = %q, want non-empty and at most 8 chars", shortID)
	}
	if prepCalls[0].RepoPath != "/repo" || prepCalls[0].Agent != "coder" || prepCalls[0].BaseRef != "" {
		t.Fatalf("prepCalls[0] = %+v, want RepoPath=/repo Agent=coder BaseRef=\"\" (chain starts empty)", prepCalls[0])
	}
	wantCoderBranch := fmt.Sprintf("tbot/%s/coder", shortID)
	if prepCalls[1].Agent != "tester" || prepCalls[1].BaseRef != wantCoderBranch {
		t.Fatalf("prepCalls[1] = %+v, want Agent=tester BaseRef=%q (chained from coder's branch)", prepCalls[1], wantCoderBranch)
	}

	if len(runCalls) != 2 {
		t.Fatalf("RunAgent call count = %d, want 2", len(runCalls))
	}
	wantCoderWorkdir := fmt.Sprintf("/repo/.tbot/worktrees/%s/coder", shortID)
	if runCalls[0].Workdir != wantCoderWorkdir {
		t.Fatalf("coder Workdir = %q, want %q (the returned worktree path)", runCalls[0].Workdir, wantCoderWorkdir)
	}
	wantTesterWorkdir := fmt.Sprintf("/repo/.tbot/worktrees/%s/tester", shortID)
	if runCalls[1].Workdir != wantTesterWorkdir {
		t.Fatalf("tester Workdir = %q, want %q (the returned worktree path)", runCalls[1].Workdir, wantTesterWorkdir)
	}

	if len(cleanupCalls) != 1 {
		t.Fatalf("CleanupWorktrees call count = %d, want 1 (at the terminal outcome)", len(cleanupCalls))
	}
	if cleanupCalls[0].RepoPath != "/repo" || cleanupCalls[0].ShortRunID != shortID {
		t.Fatalf("cleanupCalls[0] = %+v, want RepoPath=/repo ShortRunID=%s", cleanupCalls[0], shortID)
	}
}

func TestRun_WorktreePreparedOncePerAgentTurn(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder": {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var prepCalls []activities.PrepareWorktreeInput
	env.OnActivity(activities.PrepareWorktreeActivity, anyArg, anyArg).Return(fakePrepareWorktree(&mu, &prepCalls))
	env.OnActivity(activities.CleanupWorktreesActivity, anyArg, anyArg).Return(fakeCleanupWorktrees(&mu, &[]activities.CleanupWorktreesInput{}, nil))

	var runCalls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &runCalls))
	// The first RunAgent call fails validation, forcing a validation retry
	// within the same agent turn.
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0): {Valid: false, Errors: []string{"missing field status"}},
		rawPath("coder", 1): {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing", RepoPath: "/repo"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("Outcome = %s, want COMPLETED", result.Outcome)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(runCalls) != 2 {
		t.Fatalf("RunAgent call count = %d, want 2 (one validation retry)", len(runCalls))
	}
	if len(prepCalls) != 1 {
		t.Fatalf("PrepareWorktree call count = %d, want 1 (not repeated across a validation retry)", len(prepCalls))
	}
	if runCalls[0].Workdir != runCalls[1].Workdir {
		t.Fatalf("Workdir changed across a validation retry: %q vs %q", runCalls[0].Workdir, runCalls[1].Workdir)
	}
}

// TestRun_LoopBackBaseRefFollowsMostRecentlyPrepared documents current
// accepted behavior for runner.lastBranch, not an ideal one (see the
// "Caveat" paragraph in docs/architecture.md's worktree section):
// lastBranch is a single value overwritten by every PrepareWorktree call,
// so a given agent's BaseRef is whichever agent was prepared *most
// recently*, not necessarily that agent's predecessor in the config's edge
// graph. For the shipped two-agent coder<->tester critic loop exercised
// here the two notions happen to coincide at every step (tester is both
// "most recently prepared" and coder's graph predecessor on the loop-back
// edge), so this test can't by itself distinguish "correct chaining" from
// "recency tracking" — that's exactly the point: it pins down today's
// value so a future change to the chaining logic cannot silently alter it,
// without asserting that the logic is graph-aware (it isn't).
func TestRun_LoopBackBaseRefFollowsMostRecentlyPrepared(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, To: "tester"},
			{From: "tester", On: config.StatusBugDetected, To: "coder", Loop: true},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var prepCalls []activities.PrepareWorktreeInput
	env.OnActivity(activities.PrepareWorktreeActivity, anyArg, anyArg).Return(fakePrepareWorktree(&mu, &prepCalls))
	env.OnActivity(activities.CleanupWorktreesActivity, anyArg, anyArg).Return(fakeCleanupWorktrees(&mu, &[]activities.CleanupWorktreesInput{}, nil))

	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &[]activities.RunAgentInput{}))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "first pass"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusBugDetected, Message: "fix it"}},
		rawPath("coder", 1):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "fixed"}},
		rawPath("tester", 1): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing", RepoPath: "/repo"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("Outcome = %s, want COMPLETED", result.Outcome)
	}

	mu.Lock()
	defer mu.Unlock()

	// Four agent turns: coder, tester, coder (loop-back), tester again.
	if len(prepCalls) != 4 {
		t.Fatalf("PrepareWorktree call count = %d, want 4 (one per agent turn)", len(prepCalls))
	}
	shortID := prepCalls[0].ShortRunID
	coderBranch := fmt.Sprintf("tbot/%s/coder", shortID)
	testerBranch := fmt.Sprintf("tbot/%s/tester", shortID)

	if prepCalls[0].Agent != "coder" || prepCalls[0].BaseRef != "" {
		t.Fatalf("prepCalls[0] = %+v, want Agent=coder BaseRef=\"\" (chain starts empty)", prepCalls[0])
	}
	if prepCalls[1].Agent != "tester" || prepCalls[1].BaseRef != coderBranch {
		t.Fatalf("prepCalls[1] = %+v, want Agent=tester BaseRef=%q", prepCalls[1], coderBranch)
	}
	// The loop-back: coder's second turn. Its BaseRef is testerBranch here
	// because tester is both the most-recently-prepared agent AND coder's
	// graph predecessor on this edge — this test cannot tell those two
	// apart, only confirm the current, recency-based value.
	if prepCalls[2].Agent != "coder" || prepCalls[2].BaseRef != testerBranch {
		t.Fatalf("prepCalls[2] = %+v, want Agent=coder BaseRef=%q (most recently prepared agent's branch)", prepCalls[2], testerBranch)
	}
	if prepCalls[3].Agent != "tester" || prepCalls[3].BaseRef != coderBranch {
		t.Fatalf("prepCalls[3] = %+v, want Agent=tester BaseRef=%q", prepCalls[3], coderBranch)
	}
	// The sequential path is a CHAIN: every branch is a link a later agent
	// inherits, so reuse must stay a fast-forward that refuses to discard an
	// agent's commits. ResetToBase belongs to fan-out branches alone.
	for i, c := range prepCalls {
		if c.ResetToBase {
			t.Fatalf("prepCalls[%d] = %+v, want ResetToBase=false on the sequential path", i, c)
		}
	}
}

func TestRun_EmptyRepoPath_NoWorktreeActivities(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder": {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	env.OnActivity(activities.PrepareWorktreeActivity, anyArg, anyArg).Return(
		func(context.Context, activities.PrepareWorktreeInput) (activities.PrepareWorktreeOutput, error) {
			t.Error("PrepareWorktree scheduled despite empty RepoPath")
			return activities.PrepareWorktreeOutput{}, nil
		},
	)
	env.OnActivity(activities.CleanupWorktreesActivity, anyArg, anyArg).Return(
		func(context.Context, activities.CleanupWorktreesInput) error {
			t.Error("CleanupWorktrees scheduled despite empty RepoPath")
			return nil
		},
	)
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(
		func(_ context.Context, in activities.RunAgentInput) (activities.RunAgentOutput, error) {
			if in.Workdir != "" {
				t.Errorf("Workdir = %q, want empty (RepoPath disables worktrees)", in.Workdir)
			}
			return activities.RunAgentOutput{RawPath: rawPath(in.AgentName, in.Invocation)}, nil
		},
	)
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(
		func(context.Context, activities.ValidateOutputInput) (activities.ValidateOutputResult, error) {
			return activities.ValidateOutputResult{Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}}, nil
		},
	)

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("Outcome = %s, want COMPLETED", result.Outcome)
	}
}

// fakePublishArtifact returns a PublishArtifact mock that records every
// input it sees (guarded by mu) and rewrites every non-branch ref to a
// deterministic fake published path, so a test can assert the final
// RunResult.Artifacts carries the *rewritten* refs rather than the
// envelope's originals.
func fakePublishArtifact(mu *sync.Mutex, calls *[]activities.PublishArtifactInput) func(context.Context, activities.PublishArtifactInput) (activities.PublishArtifactOutput, error) {
	return func(_ context.Context, in activities.PublishArtifactInput) (activities.PublishArtifactOutput, error) {
		mu.Lock()
		*calls = append(*calls, in)
		mu.Unlock()

		rewritten := make([]config.ArtifactRef, len(in.Artifacts))
		for i, ref := range in.Artifacts {
			if ref.Type == "branch" {
				rewritten[i] = ref
				continue
			}
			rewritten[i] = config.ArtifactRef{Type: ref.Type, Ref: "/artifacts/published/" + ref.Ref}
		}
		return activities.PublishArtifactOutput{Artifacts: rewritten}, nil
	}
}

func TestRun_PublishArtifactRewritesFinalArtifacts(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder": {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var pubCalls []activities.PublishArtifactInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(
		func(_ context.Context, in activities.RunAgentInput) (activities.RunAgentOutput, error) {
			return activities.RunAgentOutput{RawPath: rawPath(in.AgentName, in.Invocation)}, nil
		},
	)
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(
		func(context.Context, activities.ValidateOutputInput) (activities.ValidateOutputResult, error) {
			return activities.ValidateOutputResult{Valid: true, Envelope: config.Envelope{
				Status:  config.StatusCompleted,
				Message: "done",
				Artifacts: []config.ArtifactRef{
					{Type: "diff", Ref: "patch.diff"},
					{Type: "branch", Ref: "tbot/xyz/coder"},
				},
			}}, nil
		},
	)
	env.OnActivity(activities.PublishArtifactActivity, anyArg, anyArg).Return(fakePublishArtifact(&mu, &pubCalls))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("Outcome = %s, want COMPLETED", result.Outcome)
	}

	want := []config.ArtifactRef{
		{Type: "diff", Ref: "/artifacts/published/patch.diff"},
		{Type: "branch", Ref: "tbot/xyz/coder"},
	}
	if len(result.Artifacts) != len(want) {
		t.Fatalf("Artifacts = %+v, want %+v", result.Artifacts, want)
	}
	for i := range want {
		if result.Artifacts[i] != want[i] {
			t.Fatalf("Artifacts[%d] = %+v, want %+v", i, result.Artifacts[i], want[i])
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(pubCalls) != 1 {
		t.Fatalf("PublishArtifact call count = %d, want 1", len(pubCalls))
	}
	if pubCalls[0].AgentName != "coder" || pubCalls[0].RunID == "" {
		t.Fatalf("pubCalls[0] = %+v, want AgentName=coder and non-empty RunID", pubCalls[0])
	}
}

func TestRun_WorktreeCleanupFailureKeepsOutcome(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder": {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var cleanupCalls []activities.CleanupWorktreesInput
	env.OnActivity(activities.PrepareWorktreeActivity, anyArg, anyArg).Return(fakePrepareWorktree(&mu, &[]activities.PrepareWorktreeInput{}))
	env.OnActivity(activities.CleanupWorktreesActivity, anyArg, anyArg).Return(fakeCleanupWorktrees(&mu, &cleanupCalls, errors.New("boom: worktree busy")))
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(
		func(_ context.Context, in activities.RunAgentInput) (activities.RunAgentOutput, error) {
			return activities.RunAgentOutput{RawPath: rawPath(in.AgentName, in.Invocation)}, nil
		},
	)
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(
		func(context.Context, activities.ValidateOutputInput) (activities.ValidateOutputResult, error) {
			return activities.ValidateOutputResult{Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}}, nil
		},
	)

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing", RepoPath: "/repo"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("Outcome = %s, want COMPLETED despite CleanupWorktrees failing", result.Outcome)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(cleanupCalls) == 0 {
		t.Fatal("CleanupWorktrees was never called")
	}
}

// sessionAt returns calls[i].SessionID with bounds checking, so a failed
// expectation reports which call was missing instead of panicking.
func sessionAt(t *testing.T, calls []activities.RunAgentInput, i int) string {
	t.Helper()
	if i >= len(calls) {
		t.Fatalf("want at least %d RunAgent calls, got %d", i+1, len(calls))
	}
	return calls[i].SessionID
}

// TestRun_SessionThreadsThroughCriticLoop asserts each agent's first turn
// starts fresh and every later turn of the same agent resumes the session
// its previous turn reported — the BUG_DETECTED loop simply messages the
// coder's existing session.
func TestRun_SessionThreadsThroughCriticLoop(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, To: "tester"},
			{From: "tester", On: config.StatusBugDetected, To: "coder", Loop: true},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "v1 done"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusBugDetected, Message: "null pointer"}},
		rawPath("coder", 1):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "v2 done"}},
		rawPath("tester", 1): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})
	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("result = %+v, want COMPLETED", result)
	}

	mu.Lock()
	defer mu.Unlock()
	// Call order: coder-0, tester-0, coder-1, tester-1.
	if got := sessionAt(t, calls, 0); got != "" {
		t.Errorf("coder first turn SessionID = %q, want empty (fresh session)", got)
	}
	if got := sessionAt(t, calls, 1); got != "" {
		t.Errorf("tester first turn SessionID = %q, want empty (fresh session)", got)
	}
	if got := sessionAt(t, calls, 2); got != "sess-coder" {
		t.Errorf("coder second turn SessionID = %q, want %q (resume own session)", got, "sess-coder")
	}
	if got := sessionAt(t, calls, 3); got != "sess-tester" {
		t.Errorf("tester second turn SessionID = %q, want %q (resume own session)", got, "sess-tester")
	}

	state := mustGetState(t, env)
	if state.Agents["coder"].SessionID != "sess-coder" {
		t.Errorf("state.Agents[coder].SessionID = %q, want %q", state.Agents["coder"].SessionID, "sess-coder")
	}
}

// TestRun_SessionlessHarnessKeepsSessionIDEmpty pins the backward-compat
// promise for harnesses that never report a session: when RunAgent returns
// an empty SessionID, every subsequent turn — including critic-loop
// re-invocations of the same agent — must carry an empty SessionID (fresh
// prompt render each time, never a bogus resume).
func TestRun_SessionlessHarnessKeepsSessionIDEmpty(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, To: "tester"},
			{From: "tester", On: config.StatusBugDetected, To: "coder", Loop: true},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	// Unlike recordingRunAgent, this mock models a session-less harness:
	// SessionID in the output is always empty.
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(
		func(_ context.Context, in activities.RunAgentInput) (activities.RunAgentOutput, error) {
			mu.Lock()
			calls = append(calls, in)
			mu.Unlock()
			return activities.RunAgentOutput{RawPath: rawPath(in.AgentName, in.Invocation)}, nil
		})
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "v1 done"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusBugDetected, Message: "null pointer"}},
		rawPath("coder", 1):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "v2 done"}},
		rawPath("tester", 1): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})
	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("result = %+v, want COMPLETED", result)
	}

	mu.Lock()
	defer mu.Unlock()
	// Call order: coder-0, tester-0, coder-1, tester-1.
	if len(calls) != 4 {
		t.Fatalf("RunAgent call count = %d, want 4", len(calls))
	}
	for i := range calls {
		if got := sessionAt(t, calls, i); got != "" {
			t.Errorf("call %d (%s) SessionID = %q, want empty (session-less harness)", i, calls[i].AgentName, got)
		}
	}

	state := mustGetState(t, env)
	if got := state.Agents["coder"].SessionID; got != "" {
		t.Errorf("state.Agents[coder].SessionID = %q, want empty", got)
	}
}

// TestRun_NeedInfoResumeReusesSession asserts the human's answer is
// delivered into the session of the agent that asked.
func TestRun_NeedInfoResumeReusesSession(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder": {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusNeedInfo, To: "human"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "10m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusNeedInfo, Message: "which db?"}},
		rawPath("coder", 1): {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
	}))

	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.HumanAnswerSignal, "use postgres")
	}, time.Minute)

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})
	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("result = %+v, want COMPLETED", result)
	}

	mu.Lock()
	defer mu.Unlock()
	if got := sessionAt(t, calls, 1); got != "sess-coder" {
		t.Errorf("resumed turn SessionID = %q, want %q", got, "sess-coder")
	}
	if calls[1].Params.HumanAnswer != "use postgres" {
		t.Errorf("resumed turn HumanAnswer = %q, want %q", calls[1].Params.HumanAnswer, "use postgres")
	}
}

// TestRun_ValidationRetryResumesSession asserts a schema-invalid response
// is corrected inside the session the failed attempt just created, not in
// a fresh one.
func TestRun_ValidationRetryResumesSession(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder": {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
		},
		Edges:   []config.Edge{},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0): {Valid: false, Errors: []string{"missing status"}},
		rawPath("coder", 1): {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})
	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("result = %+v, want COMPLETED", result)
	}

	mu.Lock()
	defer mu.Unlock()
	if got := sessionAt(t, calls, 0); got != "" {
		t.Errorf("first attempt SessionID = %q, want empty", got)
	}
	if got := sessionAt(t, calls, 1); got != "sess-coder" {
		t.Errorf("validation retry SessionID = %q, want %q (resume the session the invalid attempt created)", got, "sess-coder")
	}
	if calls[1].Params.ValidationError != "missing status" {
		t.Errorf("retry ValidationError = %q, want %q", calls[1].Params.ValidationError, "missing status")
	}
}

// costScript maps a RawPath (see rawPath) to the USD cost a test wants the
// RunAgent mock to report for that invocation, exactly as script does for
// ValidateOutput. A RawPath missing from the script reports no cost at all —
// the cursor/mock case, where the harness reports nothing.
type costScript map[string]float64

// costRunAgent returns a RunAgent mock implementation that records every
// input it sees (guarded by mu) and reports the scripted cost for the
// (agent, invocation) it was called with.
func costRunAgent(mu *sync.Mutex, calls *[]activities.RunAgentInput, cs costScript) func(context.Context, activities.RunAgentInput) (activities.RunAgentOutput, error) {
	return func(_ context.Context, in activities.RunAgentInput) (activities.RunAgentOutput, error) {
		mu.Lock()
		*calls = append(*calls, in)
		mu.Unlock()
		cost, known := cs[rawPath(in.AgentName, in.Invocation)]
		return activities.RunAgentOutput{
			RawPath:   rawPath(in.AgentName, in.Invocation),
			SessionID: "sess-" + in.AgentName,
			CostUSD:   cost,
			CostKnown: known,
		}, nil
	}
}

// wantCost asserts an accounted cost equals want, comparing the USD figure
// within a float epsilon (a sum of decimal costs is not exactly
// representable in binary floating point).
func wantCost(t *testing.T, label string, gotUSD float64, gotKnown bool, wantUSD float64, wantKnown bool) {
	t.Helper()
	if gotKnown != wantKnown {
		t.Fatalf("%s known = %v, want %v", label, gotKnown, wantKnown)
	}
	if diff := gotUSD - wantUSD; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("%s = %v, want %v", label, gotUSD, wantUSD)
	}
}

// TestRun_CostAccumulatesAcrossCriticLoop asserts every invocation's reported
// cost lands in the run total over four agent turns of a BUG_DETECTED critic
// loop, and that the total reaches RunResult (the only place the numbers
// survive once the run closes).
func TestRun_CostAccumulatesAcrossCriticLoop(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, To: "tester"},
			{From: "tester", On: config.StatusBugDetected, To: "coder", Loop: true},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(costRunAgent(&mu, &calls, costScript{
		rawPath("coder", 0):  0.01,
		rawPath("tester", 0): 0.02,
		rawPath("coder", 1):  0.04,
		rawPath("tester", 1): 0.08,
	}))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "v1"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusBugDetected, Message: "bug"}},
		rawPath("coder", 1):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "v2"}},
		rawPath("tester", 1): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("Outcome = %s, want COMPLETED", result.Outcome)
	}

	state := mustGetState(t, env)
	wantCost(t, "State.CostUSD", state.CostUSD, state.CostKnown, 0.15, true)
	wantCost(t, "RunResult.CostUSD", result.CostUSD, result.CostKnown, 0.15, true)

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 4 {
		t.Fatalf("RunAgent call count = %d, want 4", len(calls))
	}
}

// TestRun_CostAccumulatesAcrossValidationRetries asserts the accumulator runs
// on EVERY RunAgent result, including the invocations whose output failed
// schema validation: those CLI calls were paid for too.
func TestRun_CostAccumulatesAcrossValidationRetries(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder": {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(costRunAgent(&mu, &calls, costScript{
		rawPath("coder", 0): 0.25,
		rawPath("coder", 1): 0.25,
		rawPath("coder", 2): 0.25,
	}))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0): {Valid: false, Errors: []string{"missing field status"}},
		rawPath("coder", 1): {Valid: false, Errors: []string{"missing field message"}},
		rawPath("coder", 2): {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("Outcome = %s, want COMPLETED", result.Outcome)
	}

	state := mustGetState(t, env)
	wantCost(t, "State.CostUSD", state.CostUSD, state.CostKnown, 0.75, true)
	wantCost(t, "RunResult.CostUSD", result.CostUSD, result.CostKnown, 0.75, true)

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 3 {
		t.Fatalf("RunAgent call count = %d, want 3 (2 validation retries)", len(calls))
	}
}

// TestRun_CostBudgetExhaustedMidRun asserts budgets.cost_max_usd ends the run
// BUDGET_EXHAUSTED once accounted cost reaches the limit, that the message
// names both numbers, and that the paid-for artifacts of the last turn
// survive.
func TestRun_CostBudgetExhaustedMidRun(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, To: "tester"},
			{From: "tester", On: config.StatusBugDetected, To: "coder", Loop: true},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m", CostMaxUSD: 1.0},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(costRunAgent(&mu, &calls, costScript{
		rawPath("coder", 0):  0.6,
		rawPath("tester", 0): 0.6,
	}))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "v1"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{
			Status:    config.StatusBugDetected,
			Message:   "bug",
			Artifacts: []config.ArtifactRef{{Type: "report", Ref: "bugs.md"}},
		}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeBudgetExhausted || result.FinalAgent != "tester" || result.FinalStatus != config.StatusBugDetected {
		t.Fatalf("result = %+v, want Outcome=BUDGET_EXHAUSTED FinalAgent=tester FinalStatus=BUG_DETECTED", result)
	}
	if !strings.Contains(result.Message, "cost budget exhausted") {
		t.Fatalf("Message = %q, want it to say the cost budget was exhausted", result.Message)
	}
	if !strings.Contains(result.Message, "1.2000") || !strings.Contains(result.Message, "1.0000") {
		t.Fatalf("Message = %q, want it to name the accounted cost (1.2000) and the limit (1.0000)", result.Message)
	}
	if len(result.Artifacts) != 1 || result.Artifacts[0].Ref != "bugs.md" {
		t.Fatalf("Artifacts = %+v, want the last envelope's paid-for artifacts", result.Artifacts)
	}
	wantCost(t, "RunResult.CostUSD", result.CostUSD, result.CostKnown, 1.2, true)

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("RunAgent call count = %d, want 2 (the gate must stop the next turn)", len(calls))
	}
}

// TestRun_CostBudgetNotTrippedWhenNoCostReported is the mock/cursor case: a
// harness reporting nothing at all must neither trip the budget nor crash.
// Absent cost stays unknown, on the closed run's result as well as on the live
// State — never collapsed into a real 0, which is what would make the cap look
// enforceable over a harness it cannot see.
func TestRun_CostBudgetNotTrippedWhenNoCostReported(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, To: "tester"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m", CostMaxUSD: 0.01},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	// recordingRunAgent reports no cost at all — 0 with CostKnown false,
	// exactly what the mock and cursor harnesses produce.
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "v1"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted || result.FinalAgent != "tester" {
		t.Fatalf("result = %+v, want Outcome=COMPLETED FinalAgent=tester (an unreported cost can never trip the budget)", result)
	}
	wantCost(t, "RunResult.CostUSD", result.CostUSD, result.CostKnown, 0, false)

	state := mustGetState(t, env)
	wantCost(t, "State.CostUSD", state.CostUSD, state.CostKnown, 0, false)
}

// TestRun_NoCostBudgetNeverTrips pins the disabled case: cost_max_usd unset
// (the Go zero value, and every shipped config) must behave exactly as before
// the budget existed, however much the run reports spending.
func TestRun_NoCostBudgetNeverTrips(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, To: "tester"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(costRunAgent(&mu, &calls, costScript{
		rawPath("coder", 0):  999,
		rawPath("tester", 0): 999,
	}))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "v1"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted || result.FinalAgent != "tester" || result.FinalStatus != config.StatusTested {
		t.Fatalf("result = %+v, want Outcome=COMPLETED FinalAgent=tester FinalStatus=TESTED (no cost budget configured)", result)
	}
	wantCost(t, "RunResult.CostUSD", result.CostUSD, result.CostKnown, 1998, true)
}

// TestRun_CostBudgetDoesNotFireOnTerminalStatus pins the load-bearing gate
// placement: the check sits AFTER resolveEdge, so a turn whose status has no
// outgoing edge still ends on its own natural outcome. Gating earlier would
// relabel a finished run BUDGET_EXHAUSTED and drop its artifacts.
func TestRun_CostBudgetDoesNotFireOnTerminalStatus(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder": {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m", CostMaxUSD: 1.0},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(costRunAgent(&mu, &calls, costScript{
		rawPath("coder", 0): 5.0,
	}))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0): {Valid: true, Envelope: config.Envelope{
			Status:    config.StatusCompleted,
			Message:   "done",
			Artifacts: []config.ArtifactRef{{Type: "diff", Ref: "patch.diff"}},
		}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted || result.Message != "done" {
		t.Fatalf("result = %+v, want Outcome=COMPLETED Message=done (a terminal status has no next turn to stop)", result)
	}
	if len(result.Artifacts) != 1 {
		t.Fatalf("Artifacts = %+v, want the completed run's artifacts", result.Artifacts)
	}
	wantCost(t, "RunResult.CostUSD", result.CostUSD, result.CostKnown, 5.0, true)
}

// TestRun_GetStateReportsCostMidRun asserts the accounting is visible to a
// GetState query while the run is still open — the UI reads State for running
// workflows, so numbers that only appear in RunResult would be invisible
// exactly while a user still has time to intervene.
func TestRun_GetStateReportsCostMidRun(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder": {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusNeedInfo, To: "human"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "10m", CostMaxUSD: 50},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	// The first turn reports no cost; the second reports one.
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(costRunAgent(&mu, &calls, costScript{
		rawPath("coder", 1): 2.5,
	}))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusNeedInfo, Message: "which db?"}},
		rawPath("coder", 1): {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
	}))

	env.RegisterDelayedCallback(func() {
		st := mustGetState(t, env)
		if st.Phase != "waiting_human" {
			t.Errorf("Phase = %q, want waiting_human", st.Phase)
		}
		if st.CostKnown {
			t.Errorf("mid-run State.CostKnown = true, want false (the first turn reported no cost)")
		}
		env.SignalWorkflow(workflow.HumanAnswerSignal, "use postgres")
	}, time.Minute)

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("Outcome = %s, want COMPLETED", result.Outcome)
	}
	// Only the second turn reported a cost, so the total is that turn's alone:
	// the unpriced first turn contributed nothing rather than a fabricated $0.
	wantCost(t, "RunResult.CostUSD", result.CostUSD, result.CostKnown, 2.5, true)
}

// TestRun_PerAgentModelReachesActivity asserts each agent's config `model` is
// threaded into that agent's own RunAgentInput — per agent, not per run — and
// that an agent without one gets the empty value the adapters read as "omit
// the flag".
func TestRun_PerAgentModelReachesActivity(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json", Model: "claude-opus-5"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, To: "tester"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "coder done"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	if result := mustGetResult(t, env); result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("result = %+v, want Outcome=COMPLETED", result)
	}

	mu.Lock()
	defer mu.Unlock()
	want := map[string]string{"coder": "claude-opus-5", "tester": ""}
	if len(calls) != 2 {
		t.Fatalf("RunAgent calls = %d, want 2", len(calls))
	}
	for _, c := range calls {
		if got := c.Model; got != want[c.AgentName] {
			t.Errorf("RunAgentInput{%s}.Model = %q, want %q", c.AgentName, got, want[c.AgentName])
		}
	}
}
