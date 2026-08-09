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
	phaseRunning      = "running"
	phaseWaitingHuman = "waiting_human"
	phaseDone         = "done"
)

// RunInput is the input to Run.
type RunInput struct {
	Config config.Config
	Task   string
	// RepoPath is the git repository the agents work in. Empty disables
	// worktrees; a later task consumes it. It is also the activity Workdir.
	RepoPath string
}

// RunResult is Run's result.
type RunResult struct {
	Outcome     string
	FinalAgent  string
	FinalStatus string
	Message     string
	Artifacts   []config.ArtifactRef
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

	// 4. Register the human-answer signal channel.
	humanAnswerCh := workflow.GetSignalChannel(ctx, HumanAnswerSignal)

	r := &runner{
		ctx:   ctx,
		in:    in,
		state: state,
		runID: workflow.GetInfo(ctx).WorkflowExecution.RunID,

		needInfoTimeout: needInfoTimeout,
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
	}

	// 5. Loop the state machine until an outcome is reached.
	result := r.loop()

	state.Phase = phaseDone
	state.Outcome = result.Outcome

	return result, nil
}

// runner holds the values Run's state-machine loop and its helpers share.
// It exists purely to keep Run itself short; nothing here is exported.
type runner struct {
	ctx   workflow.Context
	in    RunInput
	state *State
	runID string

	needInfoTimeout time.Duration
	humanAnswerCh   workflow.ReceiveChannel

	runAgentCtx workflow.Context
	validateCtx workflow.Context

	loopsTaken int // global count of loop-edge traversals for the whole run
}

// loop runs the state machine from in.Config.Start until an outcome is
// reached, and returns the resulting RunResult.
func (r *runner) loop() RunResult {
	agent := r.in.Config.Start
	params := activities.PromptParams{Task: r.in.Task}

	for {
		envelope, failResult, ok := r.runAgentWithRetries(agent, params)
		if !ok {
			return failResult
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
			}
		}

		if edge.To == "human" {
			humanResult, nextAgent, nextParams, escalated := r.pauseForHuman(agent, envelope.Status)
			if escalated {
				return humanResult
			}
			agent = nextAgent
			params = nextParams
			continue
		}

		if edge.Loop {
			if r.loopsTaken >= r.in.Config.Budgets.CriticLoopMax {
				return RunResult{
					Outcome:     OutcomeBudgetExhausted,
					FinalAgent:  agent,
					FinalStatus: envelope.Status,
				}
			}
			r.loopsTaken++
			r.state.Loops[edge.From+"->"+edge.To]++
			r.state.BudgetRemaining = r.in.Config.Budgets.CriticLoopMax - r.loopsTaken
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
			Workdir:        r.in.RepoPath,
			Params:         params,
		}
		if err := workflow.ExecuteActivity(r.runAgentCtx, activities.RunAgentActivity, runIn).Get(r.ctx, &out); err != nil {
			return config.Envelope{}, RunResult{
				Outcome:    OutcomeFailed,
				FinalAgent: agent,
				Message:    fmt.Sprintf("agent %q: RunAgent activity failed: %v", agent, err),
			}, false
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
