// Package workflow implements tbot's Temporal workflow: it interprets a
// config.Config as a state machine, invoking agents through activities,
// routing on the status each agent's envelope reports, enforcing budgets,
// and pausing for human input. It performs no I/O and nothing
// non-deterministic itself — every side effect is an activity, called by
// name (see internal/activities' RunAgentActivity / ValidateOutputActivity
// constants) so this package never holds an *activities.Activities value.
package workflow

import (
	"fmt"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/tuanla/tbot/internal/activities"
	"github.com/tuanla/tbot/internal/config"
)

// Signal and query names.
const (
	HumanAnswerSignal = "human-answer"
	GetStateQuery     = "GetState"
)

// TaskQueue is the Temporal task queue the worker serves and the starter
// targets.
const TaskQueue = "tbot"

// Run outcomes.
const (
	OutcomeCompleted       = "COMPLETED"
	OutcomeFailed          = "FAILED"
	OutcomeBudgetExhausted = "BUDGET_EXHAUSTED"
	OutcomeEscalated       = "ESCALATED"
)

// Workflow phases, as reported by State.Phase.
const (
	phaseRunning       = "running"
	phaseWaitingHuman  = "waiting_human"
	phaseWaitingSignal = "waiting_signal"
	phaseDone          = "done"
)

// RunInput is the input to Run.
type RunInput struct {
	Config config.Config
	Task   string
	// RepoPath is the git repository the agents work in. Empty disables
	// worktrees entirely: no PrepareWorktree/CleanupWorktrees activity is
	// ever scheduled, and RunAgentInput.Workdir stays "". Non-empty, each
	// agent gets its own git worktree (see internal/worktree) and
	// RunAgentInput.Workdir becomes that worktree's path.
	RepoPath string
}

// RunResult is Run's result.
type RunResult struct {
	Outcome     string
	FinalAgent  string
	FinalStatus string
	Message     string
	Artifacts   []config.ArtifactRef

	// The run's accounted spend, present on every outcome and mirroring the
	// State fields of the same names. Duplicated onto the result on purpose:
	// the UI reads State only for running workflows and RunResult only for
	// closed ones, so anything missing here vanishes the moment a run
	// finishes. CostKnown false means no harness reported a cost — never a
	// real $0.
	CostUSD   float64
	CostKnown bool
}

// Run interprets in.Config as a state machine: it invokes agents through
// the RunAgent and ValidateOutput activities, routes on the status each
// validated envelope reports, enforces the critic-loop and validation-retry
// budgets, and pauses for human input on a "human" edge. It returns once an
// outcome (COMPLETED, FAILED, BUDGET_EXHAUSTED, or ESCALATED) is reached.
func Run(ctx workflow.Context, in RunInput) (RunResult, error) {
	state := &State{
		Agents: make(map[string]AgentState),
		Loops:  make(map[string]int),
	}

	// 1. Register the query handler first, so a query arriving during
	// workflow startup is answered.
	if err := workflow.SetQueryHandler(ctx, GetStateQuery, func() (State, error) {
		return state.snapshot(), nil
	}); err != nil {
		return RunResult{}, fmt.Errorf("workflow: register %s query handler: %w", GetStateQuery, err)
	}

	// 2. Initialise State.
	state.Phase = phaseRunning
	state.CurrentAgent = in.Config.Start
	state.BudgetRemaining = in.Config.Budgets.CriticLoopMax

	// 3. Parse the need-info timeout. The config was already validated
	// before the workflow ever saw it, but a parse failure here must
	// return a workflow error rather than panic.
	needInfoTimeout, err := time.ParseDuration(in.Config.Budgets.NeedInfoTimeout)
	if err != nil {
		return RunResult{}, fmt.Errorf("workflow: parse budgets.need_info_timeout %q: %w", in.Config.Budgets.NeedInfoTimeout, err)
	}

	var signalTimeout time.Duration
	if in.Config.Budgets.SignalTimeout != "" {
		parsedSignalTimeout, parseErr := time.ParseDuration(in.Config.Budgets.SignalTimeout)
		if parseErr != nil {
			return RunResult{}, fmt.Errorf("workflow: parse budgets.signal_timeout %q: %w", in.Config.Budgets.SignalTimeout, parseErr)
		}
		signalTimeout = parsedSignalTimeout
	}

	// 4. Register the human-answer signal channel.
	humanAnswerCh := workflow.GetSignalChannel(ctx, HumanAnswerSignal)

	runID := workflow.GetInfo(ctx).WorkflowExecution.RunID

	r := &runner{
		ctx:        ctx,
		in:         in,
		state:      state,
		runID:      runID,
		shortRunID: shortRunID(runID),

		needInfoTimeout: needInfoTimeout,
		signalTimeout:   signalTimeout,
		humanAnswerCh:   humanAnswerCh,

		runAgentCtx: workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: 30 * time.Minute,
			HeartbeatTimeout:    time.Minute,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
		}),
		validateCtx: workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: time.Minute,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
		}),
		worktreeCtx: workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: 5 * time.Minute,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
		}),
		publishCtx: workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
			StartToCloseTimeout: time.Minute,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
		}),
	}

	// 5. Loop the state machine until an outcome is reached.
	result, err := r.loop()
	if err != nil {
		return RunResult{}, err
	}

	// Attach the run's accounted spend once, here, rather than at each of
	// loop's terminal returns: state is the accumulator every one of them
	// leaves behind, so a single assignment covers all four outcomes and
	// cannot drift out of sync with a newly added return.
	result.CostUSD = state.CostUSD
	result.CostKnown = state.CostKnown

	// 6. Every terminal outcome cleans up this run's worktrees, when
	// worktrees are in play at all (in.RepoPath != ""). r.loop only ever
	// returns once one of COMPLETED/FAILED/BUDGET_EXHAUSTED/ESCALATED has
	// been decided, so this single call site covers all four. A cleanup
	// failure must not change the run's outcome: it's logged and swallowed.
	if in.RepoPath != "" {
		cleanupIn := activities.CleanupWorktreesInput{RepoPath: in.RepoPath, ShortRunID: r.shortRunID}
		if err := workflow.ExecuteActivity(r.worktreeCtx, activities.CleanupWorktreesActivity, cleanupIn).Get(ctx, nil); err != nil {
			workflow.GetLogger(ctx).Error("cleanup worktrees failed", "runID", runID, "error", err)
		}
	}

	state.Phase = phaseDone
	state.Outcome = result.Outcome

	return result, nil
}

// shortRunID returns the first 8 characters of a Temporal workflow run ID,
// or the whole ID when it is shorter. It is computed once, here, in the
// workflow — never inside an activity — and threaded through activity
// inputs as plain data.
func shortRunID(runID string) string {
	if len(runID) <= 8 {
		return runID
	}
	return runID[:8]
}

// runner holds the values Run's state-machine loop and its helpers share.
// It exists purely to keep Run itself short; nothing here is exported.
type runner struct {
	ctx        workflow.Context
	in         RunInput
	state      *State
	runID      string
	shortRunID string

	needInfoTimeout time.Duration
	signalTimeout   time.Duration
	humanAnswerCh   workflow.ReceiveChannel

	runAgentCtx workflow.Context
	validateCtx workflow.Context
	worktreeCtx workflow.Context
	publishCtx  workflow.Context

	loopsTaken int // global count of loop-edge traversals for the whole run

	// lastBranch is the branch of the most recently prepared agent's
	// worktree, empty until the first agent is prepared. Each agent's
	// worktree branch is based on it, so a downstream agent (e.g. a
	// tester) sees an upstream agent's (e.g. a coder's) commits. Only
	// meaningful when in.RepoPath != "".
	lastBranch string
}

// loop runs the state machine from in.Config.Start until an outcome is
// reached, and returns the resulting RunResult. If workflow-internal edge
// parameters cannot be parsed, it returns a workflow error.
func (r *runner) loop() (RunResult, error) {
	agent := r.in.Config.Start
	params := activities.PromptParams{Task: r.in.Task}

	for {
		envelope, failResult, ok := r.runAgentWithRetries(agent, params)
		if !ok {
			return failResult, nil
		}

		edge, found := resolveEdge(r.in.Config, agent, envelope.Status)
		if !found {
			// No edge matches: the status is terminal.
			outcome := OutcomeCompleted
			if envelope.Status == config.StatusFailed {
				outcome = OutcomeFailed
			}
			return RunResult{
				Outcome:     outcome,
				FinalAgent:  agent,
				FinalStatus: envelope.Status,
				Message:     envelope.Message,
				Artifacts:   envelope.Artifacts,
			}, nil
		}

		// An edge exists, so there is a next turn to stop: enforce the cost
		// budget. This sits deliberately AFTER the terminal-status return
		// above — gating earlier would relabel a run that had naturally
		// finished as BUDGET_EXHAUSTED and discard its artifacts.
		//
		// Enforcement is inherently post-hoc: cost is only known once the CLI
		// has been paid for, so the budget stops the next turn and overshoots
		// by at most one agent turn (validation_retry_max + 1 invocations,
		// since the gate sits outside the validation-retry loop). The
		// CostKnown guard is arithmetically redundant — an unknown cost sums
		// as 0 — and kept because it states the rule: the budget fires only on
		// cost a harness actually reported, never on an absent one read as $0.
		if limit := r.in.Config.Budgets.CostMaxUSD; limit > 0 && r.state.CostKnown && r.state.CostUSD >= limit {
			return RunResult{
				Outcome:     OutcomeBudgetExhausted,
				FinalAgent:  agent,
				FinalStatus: envelope.Status,
				Message:     fmt.Sprintf("cost budget exhausted: $%.4f accounted >= budgets.cost_max_usd $%.4f", r.state.CostUSD, limit),
				Artifacts:   envelope.Artifacts,
			}, nil
		}

		var waitDuration time.Duration
		if edge.Wait != "" {
			parsedWait, parseErr := time.ParseDuration(edge.Wait)
			if parseErr != nil {
				return RunResult{}, fmt.Errorf("workflow: parse edge wait %q on edge from %q on %q: %w", edge.Wait, edge.From, edge.On, parseErr)
			}
			waitDuration = parsedWait
		}

		if edge.To == "human" {
			// Keep legacy behavior: human edges do not consume critic loop
			// budget, even if loop:true is set on the edge.
			if waitDuration > 0 {
				if err := workflow.Sleep(r.ctx, waitDuration); err != nil {
					return RunResult{}, fmt.Errorf("workflow: wait on edge from %q on %q: %w", edge.From, edge.On, err)
				}
			}
			humanResult, nextAgent, nextParams, escalated := r.pauseForHuman(agent, envelope.Status)
			if escalated {
				return humanResult, nil
			}
			agent = nextAgent
			params = nextParams
			continue
		}

		if edge.Signal != "" {
			if r.signalTimeout <= 0 {
				return RunResult{}, fmt.Errorf("workflow: edge from %q on %q waits on signal %q but budgets.signal_timeout is empty or invalid", edge.From, edge.On, edge.Signal)
			}
			if waitDuration > 0 {
				if err := workflow.Sleep(r.ctx, waitDuration); err != nil {
					return RunResult{}, fmt.Errorf("workflow: wait on edge from %q on %q: %w", edge.From, edge.On, err)
				}
			}
			signalResult, nextAgent, nextParams, escalated := r.pauseForSignal(agent, envelope.Status, edge.Signal, edge.To, envelope.Message)
			if escalated {
				return signalResult, nil
			}
			agent = nextAgent
			params = nextParams
			r.state.CurrentAgent = agent
			continue
		}

		if edge.Loop {
			if r.loopsTaken >= r.in.Config.Budgets.CriticLoopMax {
				return RunResult{
					Outcome:     OutcomeBudgetExhausted,
					FinalAgent:  agent,
					FinalStatus: envelope.Status,
				}, nil
			}
			r.loopsTaken++
			r.state.Loops[edge.From+"->"+edge.To]++
			r.state.BudgetRemaining = r.in.Config.Budgets.CriticLoopMax - r.loopsTaken
		}

		if waitDuration > 0 {
			if err := workflow.Sleep(r.ctx, waitDuration); err != nil {
				return RunResult{}, fmt.Errorf("workflow: wait on edge from %q on %q: %w", edge.From, edge.On, err)
			}
		}

		agent = edge.To
		params = activities.PromptParams{Task: r.in.Task, Feedback: envelope.Message}
		r.state.CurrentAgent = agent
	}
}

// runAgentWithRetries runs agent A, feeding ValidateOutput failures back
// into the prompt and re-running A, until ValidateOutput reports Valid, an
// activity error occurs, or the validation-retry budget is exhausted.
//
// This is a plain for loop in workflow code — never conflate it with
// Temporal's activity RetryPolicy, which exists for infrastructure
// failures (network blips, worker crashes), not for feeding an agent its
// own mistakes back to it.
//
// On success it returns the validated envelope, records
// state.Agents[A].LastStatus, and ok=true. On failure (an activity error,
// or validation exhausted) it returns a terminal FAILED RunResult and
// ok=false; the caller returns that result directly from Run.
func (r *runner) runAgentWithRetries(agent string, params activities.PromptParams) (envelope config.Envelope, failResult RunResult, ok bool) {
	agentCfg := r.in.Config.Agents[agent]
	attempt := 0

	// Prepare the agent's worktree once per agent turn, before the
	// validation-retry loop below — retries reuse the same worktree. A
	// disabled RepoPath keeps today's behavior exactly: Workdir stays "".
	workdir := r.in.RepoPath
	if r.in.RepoPath != "" {
		prepIn := activities.PrepareWorktreeInput{
			RepoPath:   r.in.RepoPath,
			ShortRunID: r.shortRunID,
			Agent:      agent,
			BaseRef:    r.lastBranch,
		}
		var prep activities.PrepareWorktreeOutput
		if err := workflow.ExecuteActivity(r.worktreeCtx, activities.PrepareWorktreeActivity, prepIn).Get(r.ctx, &prep); err != nil {
			return config.Envelope{}, RunResult{
				Outcome:    OutcomeFailed,
				FinalAgent: agent,
				Message:    fmt.Sprintf("agent %q: PrepareWorktree activity failed: %v", agent, err),
			}, false
		}
		workdir = prep.Path
		r.lastBranch = prep.Branch
	}

	for {
		as := r.state.Agents[agent]
		inv := as.Invocations // 0-based
		as.Invocations++      // increments on EVERY RunAgent call, including validation retries
		r.state.Agents[agent] = as

		var out activities.RunAgentOutput
		runIn := activities.RunAgentInput{
			RunID:          r.runID,
			AgentName:      agent,
			Invocation:     inv,
			Harness:        agentCfg.Harness,
			PromptTemplate: agentCfg.PromptTemplate,
			Workdir:        workdir,
			Params:         params,
			SessionID:      as.SessionID,
		}
		if err := workflow.ExecuteActivity(r.runAgentCtx, activities.RunAgentActivity, runIn).Get(r.ctx, &out); err != nil {
			return config.Envelope{}, RunResult{
				Outcome:    OutcomeFailed,
				FinalAgent: agent,
				Message:    fmt.Sprintf("agent %q: RunAgent activity failed: %v", agent, err),
			}, false
		}

		if out.SessionID != "" {
			as = r.state.Agents[agent]
			as.SessionID = out.SessionID
			r.state.Agents[agent] = as
		}

		// Accumulate this invocation's cost. Deterministic by construction: out
		// is an activity result Temporal records once and replays verbatim, and
		// this is plain arithmetic. It runs for EVERY RunAgent call, validation
		// retries included — a retried CLI call was paid for just the same. A
		// cost the harness did not report contributes nothing and leaves
		// CostKnown alone, rather than being silently read as $0.
		if out.CostKnown {
			r.state.CostUSD += out.CostUSD
			r.state.CostKnown = true
		}

		var res activities.ValidateOutputResult
		valIn := activities.ValidateOutputInput{RawPath: out.RawPath, ResponseSchema: agentCfg.ResponseSchema}
		if err := workflow.ExecuteActivity(r.validateCtx, activities.ValidateOutputActivity, valIn).Get(r.ctx, &res); err != nil {
			return config.Envelope{}, RunResult{
				Outcome:    OutcomeFailed,
				FinalAgent: agent,
				Message:    fmt.Sprintf("agent %q: ValidateOutput activity failed: %v", agent, err),
			}, false
		}

		if res.Valid {
			as = r.state.Agents[agent]
			as.LastStatus = res.Envelope.Status
			r.state.Agents[agent] = as

			// Rewrite the envelope's artifact refs before anything downstream
			// (the final RunResult, in particular) sees them: diff/report
			// refs name files inside workdir, which is a disposable worktree
			// when worktrees are on, and die with it at cleanup otherwise.
			publishIn := activities.PublishArtifactInput{
				RunID:     r.runID,
				AgentName: agent,
				Workdir:   workdir,
				Artifacts: res.Envelope.Artifacts,
			}
			var pubOut activities.PublishArtifactOutput
			if err := workflow.ExecuteActivity(r.publishCtx, activities.PublishArtifactActivity, publishIn).Get(r.ctx, &pubOut); err != nil {
				return config.Envelope{}, RunResult{
					Outcome:    OutcomeFailed,
					FinalAgent: agent,
					Message:    fmt.Sprintf("agent %q: PublishArtifact activity failed: %v", agent, err),
				}, false
			}
			res.Envelope.Artifacts = pubOut.Artifacts

			return res.Envelope, RunResult{}, true
		}

		attempt++
		as = r.state.Agents[agent]
		as.ValidationRetries++
		r.state.Agents[agent] = as

		if attempt > r.in.Config.Budgets.ValidationRetryMax {
			return config.Envelope{}, RunResult{
				Outcome:    OutcomeFailed,
				FinalAgent: agent,
				Message:    fmt.Sprintf("agent %q: validation failed after %d attempt(s): %s", agent, attempt, strings.Join(res.Errors, "; ")),
			}, false
		}

		params.ValidationError = strings.Join(res.Errors, "; ")
	}
}

// pauseForHuman implements the human-input pause for an edge whose To is
// "human". agent is the agent whose status triggered the pause and status
// is that emitted status; both are used verbatim as FinalAgent/FinalStatus
// if the pause escalates.
//
// If the human-answer signal arrives before needInfoTimeout elapses, it
// returns escalated=false and the agent/params to resume with: the same
// agent that emitted the status (never edge.From — a wildcard edge's From
// is "*"), re-prompted with the answer. If the timer fires first, it
// returns escalated=true and a terminal ESCALATED RunResult.
func (r *runner) pauseForHuman(agent, status string) (result RunResult, nextAgent string, nextParams activities.PromptParams, escalated bool) {
	r.state.Phase = phaseWaitingHuman

	timerCtx, cancelTimer := workflow.WithCancel(r.ctx)
	timer := workflow.NewTimer(timerCtx, r.needInfoTimeout)

	var answer string
	var signaled bool

	selector := workflow.NewSelector(r.ctx)
	selector.AddReceive(r.humanAnswerCh, func(c workflow.ReceiveChannel, more bool) {
		c.Receive(r.ctx, &answer)
		signaled = true
	})
	selector.AddFuture(timer, func(f workflow.Future) {
		// Timer fired; nothing to do here but let signaled stay false —
		// handled below.
	})
	selector.Select(r.ctx)

	if signaled {
		cancelTimer()
		r.state.Phase = phaseRunning
		return RunResult{}, agent, activities.PromptParams{Task: r.in.Task, HumanAnswer: answer}, false
	}

	return RunResult{
		Outcome:     OutcomeEscalated,
		FinalAgent:  agent,
		FinalStatus: status,
	}, "", activities.PromptParams{}, true
}

// pauseForSignal implements the external-signal pause for an edge whose Signal
// field is set. agent/status identify the emitted envelope that triggered the
// pause and become FinalAgent/FinalStatus if it escalates. signalName is the
// Temporal signal channel name to wait on, toAgent is edge.To, and feedback is
// threaded through to the resumed prompt alongside the signal payload.
//
// If signalName arrives before signalTimeout elapses, escalated=false and the
// next turn proceeds to toAgent with PromptParams.SignalPayload populated. If
// the timer fires first, escalated=true with terminal ESCALATED outcome.
func (r *runner) pauseForSignal(agent, status, signalName, toAgent, feedback string) (result RunResult, nextAgent string, nextParams activities.PromptParams, escalated bool) {
	r.state.Phase = phaseWaitingSignal
	r.state.WaitingSignal = signalName

	timerCtx, cancelTimer := workflow.WithCancel(r.ctx)
	timer := workflow.NewTimer(timerCtx, r.signalTimeout)

	var payload string
	var signaled bool

	selector := workflow.NewSelector(r.ctx)
	selector.AddReceive(workflow.GetSignalChannel(r.ctx, signalName), func(c workflow.ReceiveChannel, more bool) {
		c.Receive(r.ctx, &payload)
		signaled = true
	})
	selector.AddFuture(timer, func(f workflow.Future) {
		// Timer fired; nothing to do here but let signaled stay false —
		// handled below.
	})
	selector.Select(r.ctx)

	if signaled {
		cancelTimer()
		r.state.Phase = phaseRunning
		r.state.WaitingSignal = ""
		return RunResult{}, toAgent, activities.PromptParams{Task: r.in.Task, Feedback: feedback, SignalPayload: payload}, false
	}

	r.state.WaitingSignal = ""
	return RunResult{
		Outcome:     OutcomeEscalated,
		FinalAgent:  agent,
		FinalStatus: status,
	}, "", activities.PromptParams{}, true
}
