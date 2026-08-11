package workflow_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/worker"
	sdkworkflow "go.temporal.io/sdk/workflow"

	"github.com/tuanla/tbot/internal/activities"
	"github.com/tuanla/tbot/internal/config"
	"github.com/tuanla/tbot/internal/workflow"
)

// fanoutConfig is examples/fanout.json's shape as a Go value: coder fans out
// to linter and tester (in that DECLARED order, which every assertion below
// keys off) and joins on reviewer.
func fanoutConfig() config.Config {
	return config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":    {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
			"linter":   {Harness: "mock", PromptTemplate: "linter.md", ResponseSchema: "tester.json"},
			"tester":   {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
			"reviewer": {Harness: "mock", PromptTemplate: "reviewer.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, Fanout: []string{"linter", "tester"}, To: "reviewer"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}
}

// agentNames maps RunAgent inputs to the agent names they named, in the order
// the mock saw them.
func agentNames(calls []activities.RunAgentInput) []string {
	names := make([]string, 0, len(calls))
	for _, c := range calls {
		names = append(names, c.AgentName)
	}
	return names
}

// calledAgents reports whether every name was seen among calls.
func calledAgents(calls []activities.RunAgentInput, names ...string) bool {
	seen := make(map[string]bool, len(calls))
	for _, c := range calls {
		seen[c.AgentName] = true
	}
	for _, n := range names {
		if !seen[n] {
			return false
		}
	}
	return true
}

// findCall returns the first RunAgent input for agent, or nil.
func findCall(calls []activities.RunAgentInput, agent string) *activities.RunAgentInput {
	for i := range calls {
		if calls[i].AgentName == agent {
			return &calls[i]
		}
	}
	return nil
}

// wantBranches asserts got matches want field by field, naming the index that
// differs. Artifacts are compared by length and by ref.
func wantBranches(t *testing.T, label string, got, want []activities.BranchResult) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s = %+v, want %d entries %+v", label, got, len(want), want)
	}
	for i := range want {
		if got[i].Agent != want[i].Agent || got[i].Status != want[i].Status ||
			got[i].Message != want[i].Message || got[i].Branch != want[i].Branch {
			t.Fatalf("%s[%d] = %+v, want %+v", label, i, got[i], want[i])
		}
		if (got[i].Error == "") != (want[i].Error == "") {
			t.Fatalf("%s[%d].Error = %q, want error-set=%v", label, i, got[i].Error, want[i].Error != "")
		}
	}
}

// TestRun_FanoutRunsBranchesThenJoin is the tier-4 happy path: both branches
// run, then the join runs with both results in declared order, and the run
// ends on the join's own status through ordinary edge resolution.
func TestRun_FanoutRunsBranchesThenJoin(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):    {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "implemented fizzbuzz"}},
		rawPath("linter", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "gofmt and go vet are clean"}},
		rawPath("tester", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusBugDetected, Message: "fizzbuzz(15) returned Fizz"}},
		rawPath("reviewer", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "approved"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted || result.FinalAgent != "reviewer" || result.FinalStatus != config.StatusTested {
		t.Fatalf("result = %+v, want Outcome=COMPLETED FinalAgent=reviewer FinalStatus=TESTED", result)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 4 {
		t.Fatalf("RunAgent calls = %v, want 4 (coder, both branches, reviewer)", agentNames(calls))
	}
	if calls[0].AgentName != "coder" || calls[3].AgentName != "reviewer" {
		t.Fatalf("RunAgent order = %v, want coder first and reviewer last", agentNames(calls))
	}
	if !calledAgents(calls, "linter", "tester") {
		t.Fatalf("RunAgent order = %v, want both branches invoked", agentNames(calls))
	}

	want := []activities.BranchResult{
		{Agent: "linter", Status: config.StatusTested, Message: "gofmt and go vet are clean"},
		{Agent: "tester", Status: config.StatusBugDetected, Message: "fizzbuzz(15) returned Fizz"},
	}

	join := findCall(calls, "reviewer")
	wantBranches(t, "join Params.Branches", join.Params.Branches, want)

	wantFeedback := "[linter] TESTED: gofmt and go vet are clean\n\n[tester] BUG_DETECTED: fizzbuzz(15) returned Fizz"
	if join.Params.Feedback != wantFeedback {
		t.Fatalf("join Params.Feedback = %q, want %q", join.Params.Feedback, wantFeedback)
	}
	if join.Params.Task != "build the thing" {
		t.Fatalf("join Params.Task = %q, want the run's task", join.Params.Task)
	}
	if join.Params.ValidationError != "" || join.Params.HumanAnswer != "" || join.Params.SignalPayload != "" {
		t.Fatalf("join Params = %+v, want ValidationError/HumanAnswer/SignalPayload all empty", join.Params)
	}

	// Each branch's own brief is the fan-out source's message, not the
	// siblings' output.
	for _, name := range []string{"linter", "tester"} {
		c := findCall(calls, name)
		if c.Params.Feedback != "implemented fizzbuzz" {
			t.Fatalf("%s Params.Feedback = %q, want the fan-out source's message", name, c.Params.Feedback)
		}
		if len(c.Params.Branches) != 0 {
			t.Fatalf("%s Params.Branches = %+v, want empty on a non-join turn", name, c.Params.Branches)
		}
	}

	wantBranches(t, "RunResult.Branches", result.Branches, want)
	state := mustGetState(t, env)
	wantBranches(t, "State.Branches", state.Branches, want)
	if len(state.ActiveAgents) != 0 {
		t.Fatalf("State.ActiveAgents = %v, want empty once the fan-out is done", state.ActiveAgents)
	}
}

// TestRun_FanoutDeclaredOrderBeatsCompletionOrder forces branch[1] (tester) to
// finish strictly before branch[0] (linter) by gating linter on tester, and
// asserts nothing observable moved. The gate doubles as proof the branches
// genuinely overlap: if the engine ran them one at a time in declared order,
// linter would wait for a tester that has not started and the mock would fail
// with an explicit message rather than hanging.
func TestRun_FanoutDeclaredOrderBeatsCompletionOrder(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	var finished []string
	testerRunning := make(chan struct{})

	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(
		func(_ context.Context, in activities.RunAgentInput) (activities.RunAgentOutput, error) {
			mu.Lock()
			calls = append(calls, in)
			mu.Unlock()

			switch in.AgentName {
			case "tester":
				close(testerRunning)
			case "linter":
				select {
				case <-testerRunning:
				case <-time.After(10 * time.Second):
					return activities.RunAgentOutput{}, errors.New("linter waited 10s for tester to start: fan-out branches did not overlap")
				}
			}

			mu.Lock()
			finished = append(finished, in.AgentName)
			mu.Unlock()
			return activities.RunAgentOutput{RawPath: rawPath(in.AgentName, in.Invocation)}, nil
		})
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):    {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
		rawPath("linter", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "lint clean"}},
		rawPath("tester", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
		rawPath("reviewer", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "approved"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted || result.FinalAgent != "reviewer" {
		t.Fatalf("result = %+v, want Outcome=COMPLETED FinalAgent=reviewer", result)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(finished) != 4 || finished[1] != "tester" || finished[2] != "linter" {
		t.Fatalf("RunAgent completion order = %v, want the branches finishing tester-then-linter", finished)
	}

	want := []activities.BranchResult{
		{Agent: "linter", Status: config.StatusTested, Message: "lint clean"},
		{Agent: "tester", Status: config.StatusTested, Message: "tests pass"},
	}
	join := findCall(calls, "reviewer")
	wantBranches(t, "join Params.Branches", join.Params.Branches, want)
	if join.Params.Feedback != "[linter] TESTED: lint clean\n\n[tester] TESTED: tests pass" {
		t.Fatalf("join Params.Feedback = %q, want the declared-order fold", join.Params.Feedback)
	}
	wantBranches(t, "RunResult.Branches", result.Branches, want)
}

// TestRun_FanoutBranchesOverlapOnTheWorkflowClock proves the branches really
// run at the same time rather than being merely interleaved bookkeeping: with
// every RunAgent taking 5 minutes of the workflow clock, a fan-out of two plus
// a source and a join must take 15 minutes, not the 20 a chain would.
func TestRun_FanoutBranchesOverlapOnTheWorkflowClock(t *testing.T) {
	env := newTestEnv(t)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	env.SetStartTime(start)
	cfg := fanoutConfig()

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).
		After(5 * time.Minute).
		Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):    {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
		rawPath("linter", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "lint clean"}},
		rawPath("tester", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
		rawPath("reviewer", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "approved"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	if _ = mustGetResult(t, env); env.Now().Sub(start) != 15*time.Minute {
		t.Fatalf("elapsed workflow time = %v, want 15m (coder + max(branches) + reviewer); 20m means the branches ran in sequence", env.Now().Sub(start))
	}
}

// TestRun_FanoutStateReportsActiveAgentsAndSourceCurrentAgent pins what a
// GetState query sees mid-fan-out: ActiveAgents in declared order and
// CurrentAgent still the fan-out's source, never one arbitrarily chosen branch
// and never empty.
func TestRun_FanoutStateReportsActiveAgentsAndSourceCurrentAgent(t *testing.T) {
	env := newTestEnv(t)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	env.SetStartTime(start)
	cfg := fanoutConfig()

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).
		After(5 * time.Minute).
		Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):    {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
		rawPath("linter", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "lint clean"}},
		rawPath("tester", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
		rawPath("reviewer", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "approved"}},
	}))

	// Coder's turn ends at +5m and the branches run until +10m, so +7m is
	// inside the parallel phase.
	env.RegisterDelayedCallback(func() {
		st := mustGetState(t, env)
		if len(st.ActiveAgents) != 2 || st.ActiveAgents[0] != "linter" || st.ActiveAgents[1] != "tester" {
			t.Errorf("mid-fan-out State.ActiveAgents = %v, want [linter tester] in declared order", st.ActiveAgents)
		}
		if st.CurrentAgent != "coder" {
			t.Errorf("mid-fan-out State.CurrentAgent = %q, want the fan-out source %q", st.CurrentAgent, "coder")
		}
		if st.Phase != "running" {
			t.Errorf("mid-fan-out State.Phase = %q, want running", st.Phase)
		}
	}, 7*time.Minute)

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})
	_ = mustGetResult(t, env)
}

// TestRun_FanoutWaitSleepsOnceBeforeTheFork pins that `wait` on a fan-out edge
// is a single delay before the fork, not a per-branch one.
func TestRun_FanoutWaitSleepsOnceBeforeTheFork(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()
	cfg.Edges[0].Wait = "2m"

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):    {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
		rawPath("linter", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "lint clean"}},
		rawPath("tester", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
		rawPath("reviewer", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "approved"}},
	}))

	env.RegisterDelayedCallback(func() {
		mu.Lock()
		defer mu.Unlock()
		if len(calls) != 1 {
			t.Errorf("RunAgent call count at +1m = %d, want 1 (the fork must wait)", len(calls))
		}
	}, time.Minute)

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted || result.FinalAgent != "reviewer" {
		t.Fatalf("result = %+v, want Outcome=COMPLETED FinalAgent=reviewer", result)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 4 {
		t.Fatalf("RunAgent calls = %v, want 4", agentNames(calls))
	}
}

// TestRun_FanoutStarForkAndJoinBaseRef pins the whole worktree story: every
// branch is prepared from the SAME base (a star, not a chain), all prepares
// happen before any branch's RunAgent, the join forks from that same base, and
// only after the join does the recency cursor move on — so a loop-back to the
// source bases on the JOIN's branch.
func TestRun_FanoutStarForkAndJoinBaseRef(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()
	cfg.Edges = append(cfg.Edges, config.Edge{From: "reviewer", On: config.StatusBugDetected, To: "coder", Loop: true})

	var mu sync.Mutex
	var prepCalls []activities.PrepareWorktreeInput
	var runCalls []activities.RunAgentInput
	// events records prepare/run interleaving across both mocks under one
	// lock, so "all branch worktrees are prepared before any branch runs" is
	// an assertion about actual ordering rather than two separate counts.
	var events []string

	env.OnActivity(activities.PrepareWorktreeActivity, anyArg, anyArg).Return(
		func(_ context.Context, in activities.PrepareWorktreeInput) (activities.PrepareWorktreeOutput, error) {
			mu.Lock()
			prepCalls = append(prepCalls, in)
			events = append(events, "prepare:"+in.Agent)
			mu.Unlock()
			return activities.PrepareWorktreeOutput{
				Path:   fmt.Sprintf("%s/.tbot/worktrees/%s/%s", in.RepoPath, in.ShortRunID, in.Agent),
				Branch: fmt.Sprintf("tbot/%s/%s", in.ShortRunID, in.Agent),
			}, nil
		})
	env.OnActivity(activities.CleanupWorktreesActivity, anyArg, anyArg).Return(fakeCleanupWorktrees(&mu, &[]activities.CleanupWorktreesInput{}, nil))
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(
		func(_ context.Context, in activities.RunAgentInput) (activities.RunAgentOutput, error) {
			mu.Lock()
			runCalls = append(runCalls, in)
			events = append(events, "run:"+in.AgentName)
			mu.Unlock()
			return activities.RunAgentOutput{RawPath: rawPath(in.AgentName, in.Invocation)}, nil
		})
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):    {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "v1"}},
		rawPath("linter", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "lint clean"}},
		rawPath("tester", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusBugDetected, Message: "bug"}},
		rawPath("reviewer", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusBugDetected, Message: "fix it"}},
		rawPath("coder", 1):    {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "v2"}},
		rawPath("linter", 1):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "still clean"}},
		rawPath("tester", 1):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "all pass"}},
		rawPath("reviewer", 1): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "approved"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing", RepoPath: "/repo"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted || result.FinalAgent != "reviewer" {
		t.Fatalf("result = %+v, want Outcome=COMPLETED FinalAgent=reviewer", result)
	}

	mu.Lock()
	defer mu.Unlock()

	if len(prepCalls) != 8 {
		t.Fatalf("PrepareWorktree call count = %d, want 8 (two rounds of coder + linter + tester + reviewer)", len(prepCalls))
	}
	shortID := prepCalls[0].ShortRunID
	coderBranch := fmt.Sprintf("tbot/%s/coder", shortID)
	reviewerBranch := fmt.Sprintf("tbot/%s/reviewer", shortID)

	// ResetToBase is what makes the SECOND round survive: a branch is a fork,
	// so re-preparing it means "be exactly the (now advanced) fork base",
	// where the chain path's --ff-only refresh would hard-error on any commit
	// the branch made in round 1 and lose the whole round. Only branch
	// prepares carry it; the source and the join are chain links and must keep
	// the never-discard-commits guarantee.
	type prep struct {
		agent, baseRef string
		resetToBase    bool
	}
	wantPreps := []prep{
		{agent: "coder", baseRef: ""},
		{agent: "linter", baseRef: coderBranch, resetToBase: true}, // star fork: both branches share the source's branch...
		{agent: "tester", baseRef: coderBranch, resetToBase: true},
		{agent: "reviewer", baseRef: coderBranch}, // ...and so does the join
		{agent: "coder", baseRef: reviewerBranch}, // loop-back: the recency cursor moved to the JOIN, not a branch
		{agent: "linter", baseRef: coderBranch, resetToBase: true},
		{agent: "tester", baseRef: coderBranch, resetToBase: true},
		{agent: "reviewer", baseRef: coderBranch},
	}
	for i, want := range wantPreps {
		got := prepCalls[i]
		if got.Agent != want.agent || got.BaseRef != want.baseRef || got.ResetToBase != want.resetToBase {
			t.Fatalf("prepCalls[%d] = {Agent:%s BaseRef:%s ResetToBase:%v}, want {Agent:%s BaseRef:%s ResetToBase:%v}",
				i, got.Agent, got.BaseRef, got.ResetToBase, want.agent, want.baseRef, want.resetToBase)
		}
	}

	// Every branch prepare precedes every branch run, in both rounds.
	firstBranchRun := -1
	for i, e := range events {
		if e == "run:linter" || e == "run:tester" {
			firstBranchRun = i
			break
		}
	}
	if firstBranchRun < 0 {
		t.Fatalf("events = %v, want at least one branch run", events)
	}
	for _, want := range []string{"prepare:linter", "prepare:tester"} {
		at := -1
		for i, e := range events {
			if e == want {
				at = i
				break
			}
		}
		if at > firstBranchRun {
			t.Fatalf("%s happened at %d, after the first branch run at %d; prepares must be serialized before the fork (events=%v)", want, at, firstBranchRun, events)
		}
	}

	// The branch worktree paths reach the branch agents' RunAgent inputs.
	for _, name := range []string{"linter", "tester"} {
		c := findCall(runCalls, name)
		want := fmt.Sprintf("/repo/.tbot/worktrees/%s/%s", shortID, name)
		if c.Workdir != want {
			t.Fatalf("%s Workdir = %q, want %q", name, c.Workdir, want)
		}
	}

	// The branch names reach the join as data, which is the only way its CLI
	// can diff a sibling's work.
	join := findCall(runCalls, "reviewer")
	want := []activities.BranchResult{
		{Agent: "linter", Status: config.StatusTested, Message: "lint clean", Branch: fmt.Sprintf("tbot/%s/linter", shortID)},
		{Agent: "tester", Status: config.StatusBugDetected, Message: "bug", Branch: fmt.Sprintf("tbot/%s/tester", shortID)},
	}
	wantBranches(t, "join Params.Branches", join.Params.Branches, want)
}

// TestRun_FanoutTier0PrepareWorktreeFailsLaunchesNoCLI covers failure tier 0:
// a branch's PrepareWorktree failure is caught in the sequential pre-fork
// phase, so no branch CLI is ever launched and there is nothing to drain.
func TestRun_FanoutTier0PrepareWorktreeFailsLaunchesNoCLI(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()

	var mu sync.Mutex
	var runCalls []activities.RunAgentInput
	env.OnActivity(activities.PrepareWorktreeActivity, anyArg, anyArg).Return(
		func(_ context.Context, in activities.PrepareWorktreeInput) (activities.PrepareWorktreeOutput, error) {
			if in.Agent == "tester" {
				return activities.PrepareWorktreeOutput{}, errors.New("boom: worktree add failed")
			}
			return activities.PrepareWorktreeOutput{
				Path:   fmt.Sprintf("%s/.tbot/worktrees/%s/%s", in.RepoPath, in.ShortRunID, in.Agent),
				Branch: fmt.Sprintf("tbot/%s/%s", in.ShortRunID, in.Agent),
			}, nil
		})
	env.OnActivity(activities.CleanupWorktreesActivity, anyArg, anyArg).Return(fakeCleanupWorktrees(&mu, &[]activities.CleanupWorktreesInput{}, nil))
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &runCalls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing", RepoPath: "/repo"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeFailed || result.FinalAgent != "tester" {
		t.Fatalf("result = %+v, want Outcome=FAILED FinalAgent=tester", result)
	}
	if !strings.Contains(result.Message, "PrepareWorktree activity failed") {
		t.Fatalf("Message = %q, want today's PrepareWorktree failure wording", result.Message)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(runCalls) != 1 || runCalls[0].AgentName != "coder" {
		t.Fatalf("RunAgent calls = %v, want only coder (tier 0 launches no branch CLI)", agentNames(runCalls))
	}
}

// TestRun_FanoutSecondRoundTier0FailureClearsStaleBranches pins that a tier-0
// failure on a LATER round does not leave the previous round's Branches in the
// terminal result: RunResult.FinalAgent/Message name a round-2 failure, so
// carrying round 1's per-branch envelopes and artifacts alongside them would
// present stale outcomes as if they belonged to the failed round.
func TestRun_FanoutSecondRoundTier0FailureClearsStaleBranches(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()
	cfg.Edges = append(cfg.Edges, config.Edge{From: "reviewer", On: config.StatusBugDetected, To: "coder", Loop: true})

	var mu sync.Mutex
	var runCalls []activities.RunAgentInput
	prepSeen := map[string]int{}
	env.OnActivity(activities.PrepareWorktreeActivity, anyArg, anyArg).Return(
		func(_ context.Context, in activities.PrepareWorktreeInput) (activities.PrepareWorktreeOutput, error) {
			mu.Lock()
			prepSeen[in.Agent]++
			n := prepSeen[in.Agent]
			mu.Unlock()
			// n counts attempts, not logical calls: the activity retry policy
			// (MaximumAttempts: 3) re-invokes this mock, so every attempt of the
			// second logical prep must fail or a retry would quietly succeed.
			if in.Agent == "tester" && n >= 2 {
				return activities.PrepareWorktreeOutput{}, errors.New("boom: round-2 worktree add failed")
			}
			return activities.PrepareWorktreeOutput{
				Path:   fmt.Sprintf("%s/.tbot/worktrees/%s/%s", in.RepoPath, in.ShortRunID, in.Agent),
				Branch: fmt.Sprintf("tbot/%s/%s", in.ShortRunID, in.Agent),
			}, nil
		})
	env.OnActivity(activities.CleanupWorktreesActivity, anyArg, anyArg).Return(fakeCleanupWorktrees(&mu, &[]activities.CleanupWorktreesInput{}, nil))
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &runCalls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):    {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "v1"}},
		rawPath("linter", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "lint clean"}},
		rawPath("tester", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusBugDetected, Message: "bug"}},
		rawPath("reviewer", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusBugDetected, Message: "fix it"}},
		rawPath("coder", 1):    {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "v2"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing", RepoPath: "/repo"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeFailed || result.FinalAgent != "tester" {
		t.Fatalf("result = %+v, want Outcome=FAILED FinalAgent=tester", result)
	}
	if !strings.Contains(result.Message, "PrepareWorktree activity failed") {
		t.Fatalf("Message = %q, want the PrepareWorktree failure wording", result.Message)
	}
	if len(result.Branches) != 0 {
		t.Fatalf("RunResult.Branches = %+v, want empty: round 1's outcomes must not masquerade as the failed round-2's", result.Branches)
	}
	state := mustGetState(t, env)
	if len(state.ActiveAgents) != 0 {
		t.Fatalf("State.ActiveAgents = %v, want empty after a tier-0 failure ends the run", state.ActiveAgents)
	}
}

// TestRun_FanoutStateShowsActiveAgentsDuringWorktreePrep pins that ActiveAgents
// is visible for the WHOLE fan-out, including the sequential worktree-prep
// phase before the fork — up to N PrepareWorktree activities, each with a 5m
// StartToClose and 3 attempts, during which a GetState query would otherwise
// show the run idling on the source with no branches in sight.
func TestRun_FanoutStateShowsActiveAgentsDuringWorktreePrep(t *testing.T) {
	env := newTestEnv(t)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	env.SetStartTime(start)
	cfg := fanoutConfig()

	var mu sync.Mutex
	var runCalls []activities.RunAgentInput
	env.OnActivity(activities.PrepareWorktreeActivity, anyArg, anyArg).
		After(time.Minute).
		Return(func(_ context.Context, in activities.PrepareWorktreeInput) (activities.PrepareWorktreeOutput, error) {
			return activities.PrepareWorktreeOutput{
				Path:   fmt.Sprintf("%s/.tbot/worktrees/%s/%s", in.RepoPath, in.ShortRunID, in.Agent),
				Branch: fmt.Sprintf("tbot/%s/%s", in.ShortRunID, in.Agent),
			}, nil
		})
	env.OnActivity(activities.CleanupWorktreesActivity, anyArg, anyArg).Return(fakeCleanupWorktrees(&mu, &[]activities.CleanupWorktreesInput{}, nil))
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).
		After(5 * time.Minute).
		Return(recordingRunAgent(&mu, &runCalls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):    {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
		rawPath("linter", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "lint clean"}},
		rawPath("tester", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
		rawPath("reviewer", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "approved"}},
	}))

	// Timeline: coder's prep 0-1m, coder's run 1-6m, then the branch preps run
	// sequentially 6-7m (linter) and 7-8m (tester). +6m30s is inside linter's
	// prep — after the fan-out edge resolved, before any branch CLI started.
	env.RegisterDelayedCallback(func() {
		st := mustGetState(t, env)
		if len(st.ActiveAgents) != 2 || st.ActiveAgents[0] != "linter" || st.ActiveAgents[1] != "tester" {
			t.Errorf("State.ActiveAgents during branch worktree prep = %v, want [linter tester]", st.ActiveAgents)
		}
		if st.CurrentAgent != "coder" {
			t.Errorf("State.CurrentAgent during branch worktree prep = %q, want the fan-out source %q", st.CurrentAgent, "coder")
		}
	}, 6*time.Minute+30*time.Second)

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing", RepoPath: "/repo"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted || result.FinalAgent != "reviewer" {
		t.Fatalf("result = %+v, want Outcome=COMPLETED FinalAgent=reviewer", result)
	}
}

// TestRun_FanoutTier1ActivityErrorDrainsSiblings covers failure tier 1: a
// branch whose RunAgent activity fails outright still lets its siblings run to
// completion, the join never runs, and all N outcomes are recorded.
func TestRun_FanoutTier1ActivityErrorDrainsSiblings(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(
		func(_ context.Context, in activities.RunAgentInput) (activities.RunAgentOutput, error) {
			mu.Lock()
			calls = append(calls, in)
			mu.Unlock()
			if in.AgentName == "tester" {
				return activities.RunAgentOutput{}, errors.New("boom: harness exploded")
			}
			return activities.RunAgentOutput{RawPath: rawPath(in.AgentName, in.Invocation)}, nil
		})
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
		rawPath("linter", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "lint clean"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeFailed || result.FinalAgent != "tester" {
		t.Fatalf("result = %+v, want Outcome=FAILED FinalAgent=tester", result)
	}
	if !strings.Contains(result.Message, "RunAgent activity failed") {
		t.Fatalf("Message = %q, want the RunAgent failure wording runAgentTurn already builds", result.Message)
	}

	wantBranches(t, "RunResult.Branches", result.Branches, []activities.BranchResult{
		{Agent: "linter", Status: config.StatusTested, Message: "lint clean"},
		{Agent: "tester", Error: "set"},
	})

	mu.Lock()
	defer mu.Unlock()
	if !calledAgents(calls, "linter", "tester") {
		t.Fatalf("RunAgent calls = %v, want the healthy sibling drained too", agentNames(calls))
	}
	if findCall(calls, "reviewer") != nil {
		t.Fatalf("RunAgent calls = %v, want the join never to run", agentNames(calls))
	}
}

// TestRun_FanoutTier2BranchFailedStatus covers failure tier 2: a branch
// envelope with status FAILED ends the run FAILED after the siblings drain,
// carrying that branch's artifacts.
func TestRun_FanoutTier2BranchFailedStatus(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
		rawPath("linter", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "lint clean"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{
			Status:    config.StatusFailed,
			Message:   "the test binary would not build",
			Artifacts: []config.ArtifactRef{{Type: "report", Ref: "build.log"}},
		}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeFailed || result.FinalAgent != "tester" || result.FinalStatus != config.StatusFailed {
		t.Fatalf("result = %+v, want Outcome=FAILED FinalAgent=tester FinalStatus=FAILED", result)
	}
	wantMsg := `fan-out branch "tester" failed: the test binary would not build`
	if result.Message != wantMsg {
		t.Fatalf("Message = %q, want %q", result.Message, wantMsg)
	}
	if len(result.Artifacts) != 1 || result.Artifacts[0].Ref != "build.log" {
		t.Fatalf("Artifacts = %+v, want the failing branch's published artifacts", result.Artifacts)
	}

	wantBranches(t, "RunResult.Branches", result.Branches, []activities.BranchResult{
		{Agent: "linter", Status: config.StatusTested, Message: "lint clean"},
		{Agent: "tester", Status: config.StatusFailed, Message: "the test binary would not build"},
	})

	mu.Lock()
	defer mu.Unlock()
	if !calledAgents(calls, "linter", "tester") {
		t.Fatalf("RunAgent calls = %v, want both branches drained", agentNames(calls))
	}
	if findCall(calls, "reviewer") != nil {
		t.Fatalf("RunAgent calls = %v, want the join never to run", agentNames(calls))
	}
}

// TestRun_FanoutTier3BranchNeedInfoEscalates covers failure tier 3, including
// the documented surprise: the wildcard NEED_INFO -> human edge this config
// carries does NOT fire for a branch agent. Branch statuses are never
// edge-resolved, so the run escalates immediately instead of parking.
func TestRun_FanoutTier3BranchNeedInfoEscalates(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()
	cfg.Edges = append(cfg.Edges, config.Edge{From: "*", On: config.StatusNeedInfo, To: "human"})

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
		rawPath("linter", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusNeedInfo, Message: "which lint profile?"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeEscalated || result.FinalAgent != "linter" || result.FinalStatus != config.StatusNeedInfo {
		t.Fatalf("result = %+v, want Outcome=ESCALATED FinalAgent=linter FinalStatus=NEED_INFO", result)
	}
	// The wording distinguishes this from a human pause that timed out: that
	// path leaves Message empty.
	wantMsg := `fan-out branch "linter" needs information and v1 cannot pause inside a branch: which lint profile?`
	if result.Message != wantMsg {
		t.Fatalf("Message = %q, want %q", result.Message, wantMsg)
	}

	wantBranches(t, "RunResult.Branches", result.Branches, []activities.BranchResult{
		{Agent: "linter", Status: config.StatusNeedInfo, Message: "which lint profile?"},
		{Agent: "tester", Status: config.StatusTested, Message: "tests pass"},
	})

	mu.Lock()
	defer mu.Unlock()
	if !calledAgents(calls, "linter", "tester") {
		t.Fatalf("RunAgent calls = %v, want both branches drained", agentNames(calls))
	}
	if findCall(calls, "reviewer") != nil {
		t.Fatalf("RunAgent calls = %v, want the join never to run", agentNames(calls))
	}
}

// TestRun_FanoutTierOrderActivityErrorBeatsFailedStatus pins the severity
// ladder's precedence: with branch[0] returning a modelled FAILED and branch[1]
// failing at the activity level, tier 1 wins even though the FAILED branch
// comes first in declared order.
func TestRun_FanoutTierOrderActivityErrorBeatsFailedStatus(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(
		func(_ context.Context, in activities.RunAgentInput) (activities.RunAgentOutput, error) {
			mu.Lock()
			calls = append(calls, in)
			mu.Unlock()
			if in.AgentName == "tester" {
				return activities.RunAgentOutput{}, errors.New("boom")
			}
			return activities.RunAgentOutput{RawPath: rawPath(in.AgentName, in.Invocation)}, nil
		})
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
		rawPath("linter", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusFailed, Message: "lint exploded"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeFailed || result.FinalAgent != "tester" {
		t.Fatalf("result = %+v, want Outcome=FAILED FinalAgent=tester (tier 1 outranks tier 2)", result)
	}
}

// TestRun_FanoutTierOrderFailedBeatsNeedInfo pins the rest of the ladder:
// FAILED (tier 2) outranks NEED_INFO (tier 3) even when the NEED_INFO branch is
// declared first.
func TestRun_FanoutTierOrderFailedBeatsNeedInfo(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
		rawPath("linter", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusNeedInfo, Message: "which profile?"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusFailed, Message: "tests exploded"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeFailed || result.FinalAgent != "tester" || result.FinalStatus != config.StatusFailed {
		t.Fatalf("result = %+v, want Outcome=FAILED FinalAgent=tester (tier 2 outranks tier 3)", result)
	}
}

// TestRun_FanoutBranchValidationRetriesExhaust is the other half of tier 1: a
// branch whose output never validates exhausts its own retry budget and fails
// the run, with the siblings still drained.
func TestRun_FanoutBranchValidationRetriesExhaust(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(
		func(_ context.Context, in activities.ValidateOutputInput) (activities.ValidateOutputResult, error) {
			switch {
			case strings.HasPrefix(in.RawPath, "coder-"):
				return activities.ValidateOutputResult{Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}}, nil
			case strings.HasPrefix(in.RawPath, "linter-"):
				return activities.ValidateOutputResult{Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "lint clean"}}, nil
			default:
				return activities.ValidateOutputResult{Valid: false, Errors: []string{"missing field status"}}, nil
			}
		})

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeFailed || result.FinalAgent != "tester" {
		t.Fatalf("result = %+v, want Outcome=FAILED FinalAgent=tester", result)
	}
	if !strings.Contains(result.Message, "validation failed after") {
		t.Fatalf("Message = %q, want the validation-exhausted wording", result.Message)
	}

	mu.Lock()
	defer mu.Unlock()
	// 1 coder + 1 linter + 4 tester attempts (1 initial + validation_retry_max).
	if len(calls) != 6 {
		t.Fatalf("RunAgent calls = %v, want 6 (coder, linter, and tester's 4 attempts)", agentNames(calls))
	}
	state := mustGetState(t, env)
	if state.Agents["tester"].ValidationRetries != 4 {
		t.Fatalf("tester ValidationRetries = %d, want 4 (a branch keeps its own per-agent bookkeeping)", state.Agents["tester"].ValidationRetries)
	}
}

// TestRun_FanoutCostFoldsInDeclaredOrder asserts every branch invocation is
// accounted and that the fold is the declared-order sum, computed in the parent
// after the barrier rather than from inside the coroutines.
func TestRun_FanoutCostFoldsInDeclaredOrder(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(costRunAgent(&mu, &calls, costScript{
		rawPath("coder", 0):    0.01,
		rawPath("linter", 0):   0.02,
		rawPath("tester", 0):   0.04,
		rawPath("reviewer", 0): 0.08,
	}))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):    {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
		rawPath("linter", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "lint clean"}},
		rawPath("tester", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
		rawPath("reviewer", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "approved"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("Outcome = %s, want COMPLETED", result.Outcome)
	}

	// Exact, not epsilon: the sum is accumulated here in the same declared
	// order the engine must use, so an implementation that folded in
	// completion order would have to reproduce this bit pattern by luck.
	var want float64
	for _, c := range []float64{0.01, 0.02, 0.04, 0.08} {
		want += c
	}
	if result.CostUSD != want || !result.CostKnown {
		t.Fatalf("RunResult cost = (%v, %v), want (%v, true)", result.CostUSD, result.CostKnown, want)
	}
	state := mustGetState(t, env)
	if state.CostUSD != want || !state.CostKnown {
		t.Fatalf("State cost = (%v, %v), want (%v, true)", state.CostUSD, state.CostKnown, want)
	}
}

// TestRun_FanoutUnreportedBranchCostStaysUnknown pins that a branch reporting
// no cost contributes nothing and cannot flip CostKnown — the same rule the
// sequential path already keeps.
func TestRun_FanoutUnreportedBranchCostStaysUnknown(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(costRunAgent(&mu, &calls, costScript{}))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):    {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
		rawPath("linter", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "lint clean"}},
		rawPath("tester", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
		rawPath("reviewer", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "approved"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	wantCost(t, "RunResult.CostUSD", result.CostUSD, result.CostKnown, 0, false)
}

// TestRun_FanoutCostGateStopsBeforeTheJoin pins that the cost budget is
// re-evaluated after the barrier, on the branches' folded cost, BEFORE the join
// is paid for. The pre-fork gate only ever saw the source's cost, so without
// this the join was billed unconditionally and the overshoot the gate's own
// comment bounds at "one agent turn" silently became N+1 of them, each up to
// validation_retry_max + 1 paid CLI invocations.
func TestRun_FanoutCostGateStopsBeforeTheJoin(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()
	cfg.Budgets.CostMaxUSD = 1.0

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	// The source alone stays under the cap, so the fork happens; the two
	// branches together carry the total past it.
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(costRunAgent(&mu, &calls, costScript{
		rawPath("coder", 0):    0.5,
		rawPath("linter", 0):   0.3,
		rawPath("tester", 0):   0.3,
		rawPath("reviewer", 0): 0.8,
	}))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):    {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
		rawPath("linter", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "lint clean"}},
		rawPath("tester", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
		rawPath("reviewer", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "approved"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeBudgetExhausted || result.FinalAgent != "coder" || result.FinalStatus != config.StatusCompleted {
		t.Fatalf("result = %+v, want Outcome=BUDGET_EXHAUSTED FinalAgent=coder FinalStatus=COMPLETED (the turn the budget stopped after)", result)
	}
	if !strings.Contains(result.Message, "cost budget exhausted") {
		t.Fatalf("Message = %q, want the cost-budget wording", result.Message)
	}

	// All N branch outcomes still reach the operator: the budget stopping the
	// join is not a reason to lose what the branches reported.
	wantBranches(t, "RunResult.Branches", result.Branches, []activities.BranchResult{
		{Agent: "linter", Status: config.StatusTested, Message: "lint clean"},
		{Agent: "tester", Status: config.StatusTested, Message: "tests pass"},
	})
	wantCost(t, "RunResult.CostUSD", result.CostUSD, result.CostKnown, 1.1, true)

	mu.Lock()
	defer mu.Unlock()
	if findCall(calls, "reviewer") != nil {
		t.Fatalf("RunAgent calls = %v, want the join never invoked once the branches blew the budget", agentNames(calls))
	}
	if len(calls) != 3 || !calledAgents(calls, "coder", "linter", "tester") {
		t.Fatalf("RunAgent calls = %v, want exactly coder + both branches (branches always drain)", agentNames(calls))
	}
}

// TestRun_FanoutJoinSessionResumeCarriesBranchFold is the regression test the
// spec demands for the Feedback dual-write: on the second round the join
// resumes its CLI session, so RunAgent skips the prompt template entirely and
// builds its message from Params.Feedback. If the engine only populated
// Params.Branches, a revisited join would silently receive nothing.
func TestRun_FanoutJoinSessionResumeCarriesBranchFold(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()
	cfg.Edges = append(cfg.Edges, config.Edge{From: "reviewer", On: config.StatusBugDetected, To: "coder", Loop: true})

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):    {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "v1"}},
		rawPath("linter", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "lint clean"}},
		rawPath("tester", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusBugDetected, Message: "fizzbuzz(15) wrong"}},
		rawPath("reviewer", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusBugDetected, Message: "fix the multiples-of-15 case"}},
		rawPath("coder", 1):    {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "v2"}},
		rawPath("linter", 1):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "still clean"}},
		rawPath("tester", 1):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "all 12 cases pass"}},
		rawPath("reviewer", 1): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "approved"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted || result.FinalAgent != "reviewer" {
		t.Fatalf("result = %+v, want Outcome=COMPLETED FinalAgent=reviewer", result)
	}

	mu.Lock()
	defer mu.Unlock()

	var second *activities.RunAgentInput
	for i := range calls {
		if calls[i].AgentName == "reviewer" && calls[i].Invocation == 1 {
			second = &calls[i]
		}
	}
	if second == nil {
		t.Fatalf("RunAgent calls = %v, want a second reviewer turn", agentNames(calls))
	}
	if second.SessionID != "sess-reviewer" {
		t.Fatalf("second join turn SessionID = %q, want the resumed session", second.SessionID)
	}
	wantFold := "[linter] TESTED: still clean\n\n[tester] TESTED: all 12 cases pass"
	if second.Params.Feedback != wantFold {
		t.Fatalf("resumed join Params.Feedback = %q, want %q (followupMessage builds from Feedback, not the template)", second.Params.Feedback, wantFold)
	}
	if len(second.Params.Branches) != 2 {
		t.Fatalf("resumed join Params.Branches = %+v, want both branches", second.Params.Branches)
	}

	// Only the most recent round survives in Branches.
	wantBranches(t, "RunResult.Branches", result.Branches, []activities.BranchResult{
		{Agent: "linter", Status: config.StatusTested, Message: "still clean"},
		{Agent: "tester", Status: config.StatusTested, Message: "all 12 cases pass"},
	})
}

// TestRun_FanoutBranchArtifactsStayOutOfRunResultArtifacts pins the scope cut:
// RunResult.Artifacts keeps meaning the terminal envelope's artifacts, and a
// branch's artifacts are reachable only through Branches[i].Artifacts.
func TestRun_FanoutBranchArtifactsStayOutOfRunResultArtifacts(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	var pubCalls []activities.PublishArtifactInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.PublishArtifactActivity, anyArg, anyArg).Return(fakePublishArtifact(&mu, &pubCalls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
		rawPath("linter", 0): {Valid: true, Envelope: config.Envelope{
			Status: config.StatusTested, Message: "lint clean",
			Artifacts: []config.ArtifactRef{{Type: "report", Ref: "lint.md"}},
		}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{
			Status: config.StatusTested, Message: "tests pass",
			Artifacts: []config.ArtifactRef{{Type: "report", Ref: "tests.md"}},
		}},
		rawPath("reviewer", 0): {Valid: true, Envelope: config.Envelope{
			Status: config.StatusTested, Message: "approved",
			Artifacts: []config.ArtifactRef{{Type: "report", Ref: "review.md"}},
		}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})

	result := mustGetResult(t, env)
	if len(result.Artifacts) != 1 || result.Artifacts[0].Ref != "/artifacts/published/review.md" {
		t.Fatalf("RunResult.Artifacts = %+v, want only the terminal (join) envelope's published artifacts", result.Artifacts)
	}
	if len(result.Branches) != 2 {
		t.Fatalf("RunResult.Branches = %+v, want 2", result.Branches)
	}
	// Each branch publishes from its OWN workdir, and the rewritten refs are
	// what reaches the caller.
	for i, want := range []string{"/artifacts/published/lint.md", "/artifacts/published/tests.md"} {
		if len(result.Branches[i].Artifacts) != 1 || result.Branches[i].Artifacts[0].Ref != want {
			t.Fatalf("Branches[%d].Artifacts = %+v, want the published %q", i, result.Branches[i].Artifacts, want)
		}
	}
}

// TestRun_FanoutSnapshotDoesNotAliasBranches pins that GetState hands out a
// copy: a query result must not share backing arrays with the live State, or a
// later fan-out round would mutate an already-returned snapshot.
func TestRun_FanoutSnapshotDoesNotAliasBranches(t *testing.T) {
	env := newTestEnv(t)
	cfg := fanoutConfig()

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
		rawPath("linter", 0): {Valid: true, Envelope: config.Envelope{
			Status: config.StatusTested, Message: "lint clean",
			Artifacts: []config.ArtifactRef{{Type: "report", Ref: "lint.md"}},
		}},
		rawPath("tester", 0):   {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
		rawPath("reviewer", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "approved"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})
	_ = mustGetResult(t, env)

	first := mustGetState(t, env)
	second := mustGetState(t, env)
	if len(first.Branches) != 2 || len(second.Branches) != 2 {
		t.Fatalf("Branches = %+v / %+v, want 2 entries each", first.Branches, second.Branches)
	}
	first.Branches[0].Message = "mutated"
	first.Branches[0].Artifacts[0].Ref = "mutated"
	if second.Branches[0].Message == "mutated" || second.Branches[0].Artifacts[0].Ref == "mutated" {
		t.Fatal("mutating one GetState snapshot changed another: snapshot must copy Branches and each entry's Artifacts")
	}
}

// fanoutHistoryOpts selects which recorded execution fanoutReplayHistory
// models. The zero value is the simplest one: no worktrees, branches
// completing in declared order.
type fanoutHistoryOpts struct {
	// testerCompletesFirst swaps each parallel pair's completion events —
	// the history a real run records when branch[1] finishes before
	// branch[0]. The engine's declared-order collection must be indifferent
	// to it: completion order reaching a decision is exactly the replay bug
	// this feature must not have.
	testerCompletesFirst bool
	// repoPath, when non-empty, models a run with worktrees enabled, so the
	// history carries the interleaved PrepareWorktree activities (source,
	// then each branch sequentially pre-fork, then the join) and the final
	// CleanupWorktrees.
	repoPath string
}

// fanoutReplayHistory builds the synthetic history of a full fan-out run of
// workflow.Run: coder, the two branches in parallel, then the reviewer join.
// It is the only way to exercise the real replay path (the test environment
// records no history at all), and it is what proves the coroutines schedule
// their activities in a fixed order.
func fanoutReplayHistory(t *testing.T, cfg config.Config, opts fanoutHistoryOpts) *historypb.History {
	t.Helper()

	b := newHistoryBuilder(t)
	b.workflowStarted("Run", mustPayloads(t, workflow.RunInput{Config: cfg, Task: "build the thing", RepoPath: opts.repoPath}))
	b.workflowTask()

	prep := func(agent string) {
		if opts.repoPath == "" {
			return
		}
		p := b.activityScheduled(activities.PrepareWorktreeActivity)
		b.activityCompleted(p, mustPayloads(t, activities.PrepareWorktreeOutput{
			Path:   opts.repoPath + "/.tbot/worktrees/x/" + agent,
			Branch: "tbot/x/" + agent,
		}))
		b.workflowTask()
	}

	turn := func(agent string, invocation int, env config.Envelope) {
		prep(agent)
		run := b.activityScheduled(activities.RunAgentActivity)
		b.activityCompleted(run, mustPayloads(t, activities.RunAgentOutput{RawPath: rawPath(agent, invocation)}))
		b.workflowTask()
		val := b.activityScheduled(activities.ValidateOutputActivity)
		b.activityCompleted(val, mustPayloads(t, activities.ValidateOutputResult{Valid: true, Envelope: env}))
		b.workflowTask()
		pub := b.activityScheduled(activities.PublishArtifactActivity)
		b.activityCompleted(pub, mustPayloads(t, activities.PublishArtifactOutput{Artifacts: env.Artifacts}))
		b.workflowTask()
	}

	// pair is one step of the parallel phase: both coroutines schedule the
	// same activity type in the same workflow task (creation order is fixed:
	// linter first), and the completions land in whichever order opts says.
	pair := func(activityType string, linterOut, testerOut any) {
		l := b.activityScheduled(activityType)
		x := b.activityScheduled(activityType)
		if opts.testerCompletesFirst {
			b.activityCompleted(x, mustPayloads(t, testerOut))
			b.activityCompleted(l, mustPayloads(t, linterOut))
		} else {
			b.activityCompleted(l, mustPayloads(t, linterOut))
			b.activityCompleted(x, mustPayloads(t, testerOut))
		}
		b.workflowTask()
	}

	turn("coder", 0, config.Envelope{Status: config.StatusCompleted, Message: "done"})

	// The branch worktrees are prepared sequentially, in the parent, in
	// declared order, before the fork.
	prep("linter")
	prep("tester")

	// The fork: both coroutines are created in declared order and each
	// schedules its RunAgent before the parent blocks, so both scheduled
	// events belong to the same workflow task.
	pair(activities.RunAgentActivity,
		activities.RunAgentOutput{RawPath: rawPath("linter", 0)},
		activities.RunAgentOutput{RawPath: rawPath("tester", 0)})
	pair(activities.ValidateOutputActivity,
		activities.ValidateOutputResult{Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "lint clean"}},
		activities.ValidateOutputResult{Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}})
	pair(activities.PublishArtifactActivity,
		activities.PublishArtifactOutput{},
		activities.PublishArtifactOutput{})

	turn("reviewer", 0, config.Envelope{Status: config.StatusTested, Message: "approved"})

	if opts.repoPath != "" {
		c := b.activityScheduled(activities.CleanupWorktreesActivity)
		b.activityCompleted(c, mustPayloads(t, nil))
		b.workflowTask()
	}

	b.workflowCompleted(mustPayloads(t, workflow.RunResult{
		Outcome:     workflow.OutcomeCompleted,
		FinalAgent:  "reviewer",
		FinalStatus: config.StatusTested,
		Message:     "approved",
	}))
	return b.history()
}

// TestReplay_Fanout is the determinism gate for the feature: the fan-out
// engine must produce exactly the same commands, in the same order, when
// replayed against a recorded history — including the histories a run records
// when a branch finishes out of declared order, and when worktrees put the
// sequential PrepareWorktree calls and the interleaved branch activities into
// history.
func TestReplay_Fanout(t *testing.T) {
	cases := map[string]fanoutHistoryOpts{
		"declared completion order":         {},
		"tester completes first":            {testerCompletesFirst: true},
		"worktrees":                         {repoPath: "/repo"},
		"worktrees, tester completes first": {repoPath: "/repo", testerCompletesFirst: true},
	}
	for name, opts := range cases {
		t.Run(name, func(t *testing.T) {
			replayer := worker.NewWorkflowReplayer()
			replayer.RegisterWorkflowWithOptions(workflow.Run, sdkworkflow.RegisterOptions{Name: "Run"})

			if err := replayer.ReplayWorkflowHistory(nil, fanoutReplayHistory(t, fanoutConfig(), opts)); err != nil {
				t.Fatalf("ReplayWorkflowHistory: %v", err)
			}
		})
	}
}

// TestReplay_FanoutRejectsSequentialShapedHistory is the negative control that
// gives the test above its teeth: a history in which the two branch RunAgents
// are scheduled in SEPARATE workflow tasks — the shape a sequential engine
// produces — must NOT replay against the fan-out engine. Without this, a
// hand-built history that happened to be wrong in a forgiving way could let
// TestReplay_Fanout pass while proving nothing.
func TestReplay_FanoutRejectsSequentialShapedHistory(t *testing.T) {
	cfg := fanoutConfig()
	b := newHistoryBuilder(t)
	b.workflowStarted("Run", mustPayloads(t, workflow.RunInput{Config: cfg, Task: "build the thing"}))
	b.workflowTask()

	turn := func(agent string, invocation int, env config.Envelope) {
		run := b.activityScheduled(activities.RunAgentActivity)
		b.activityCompleted(run, mustPayloads(t, activities.RunAgentOutput{RawPath: rawPath(agent, invocation)}))
		b.workflowTask()
		val := b.activityScheduled(activities.ValidateOutputActivity)
		b.activityCompleted(val, mustPayloads(t, activities.ValidateOutputResult{Valid: true, Envelope: env}))
		b.workflowTask()
		pub := b.activityScheduled(activities.PublishArtifactActivity)
		b.activityCompleted(pub, mustPayloads(t, activities.PublishArtifactOutput{Artifacts: env.Artifacts}))
		b.workflowTask()
	}

	turn("coder", 0, config.Envelope{Status: config.StatusCompleted, Message: "done"})
	turn("linter", 0, config.Envelope{Status: config.StatusTested, Message: "lint clean"})
	turn("tester", 0, config.Envelope{Status: config.StatusTested, Message: "tests pass"})
	turn("reviewer", 0, config.Envelope{Status: config.StatusTested, Message: "approved"})
	b.workflowCompleted(mustPayloads(t, workflow.RunResult{Outcome: workflow.OutcomeCompleted}))

	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflowWithOptions(workflow.Run, sdkworkflow.RegisterOptions{Name: "Run"})
	if err := replayer.ReplayWorkflowHistory(nil, b.history()); err == nil {
		t.Fatal("sequential-shaped history replayed cleanly against the fan-out engine: the fan-out replay test has no teeth")
	} else {
		t.Logf("rejected as expected: %v", err)
	}
}
