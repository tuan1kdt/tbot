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

	// Branches mirrors State.Branches for the run's most recent fan-out, so a
	// closed run's per-branch outcomes survive: the UI reads State only for
	// running workflows and RunResult only for closed ones. Empty for runs
	// that traversed no fan-out edge. Artifacts here are the branches' own;
	// Artifacts above keeps meaning exactly what it always has — the terminal
	// envelope's — and is never a merge of the two.
	Branches []activities.BranchResult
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

		runAgentOpts: workflow.ActivityOptions{
			StartToCloseTimeout: 30 * time.Minute,
			HeartbeatTimeout:    time.Minute,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
		},
		validateOpts: workflow.ActivityOptions{
			StartToCloseTimeout: time.Minute,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
		},
		worktreeOpts: workflow.ActivityOptions{
			StartToCloseTimeout: 5 * time.Minute,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
		},
		publishOpts: workflow.ActivityOptions{
			StartToCloseTimeout: time.Minute,
			RetryPolicy:         &temporal.RetryPolicy{MaximumAttempts: 3},
		},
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
	result.Branches = state.Branches

	// 6. Every terminal outcome cleans up this run's worktrees, when
	// worktrees are in play at all (in.RepoPath != ""). r.loop only ever
	// returns once one of COMPLETED/FAILED/BUDGET_EXHAUSTED/ESCALATED has
	// been decided, so this single call site covers all four. A cleanup
	// failure must not change the run's outcome: it's logged and swallowed.
	if in.RepoPath != "" {
		cleanupIn := activities.CleanupWorktreesInput{RepoPath: in.RepoPath, ShortRunID: r.shortRunID}
		wctx := workflow.WithActivityOptions(ctx, r.worktreeOpts)
		if err := workflow.ExecuteActivity(wctx, activities.CleanupWorktreesActivity, cleanupIn).Get(ctx, nil); err != nil {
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

	// Activity option bags, not pre-derived contexts. Every call site
	// derives its own context from the CALLER's ctx
	// (workflow.WithActivityOptions(ctx, r.runAgentOpts)). This is
	// load-bearing for fan-out, not cosmetic: an activity future must be
	// created and awaited on a context carrying the *current* coroutine's
	// dispatcher state, so a coroutine cannot reuse a context derived once
	// from the parent's. The option bag is an immutable value and is safe
	// to share; the context is not.
	runAgentOpts workflow.ActivityOptions
	validateOpts workflow.ActivityOptions
	worktreeOpts workflow.ActivityOptions
	publishOpts  workflow.ActivityOptions

	loopsTaken int // global count of loop-edge traversals for the whole run

	// lastBranch is the branch of the most recently prepared agent's
	// worktree, empty until the first agent is prepared. Each agent's
	// worktree branch is based on it, so a downstream agent (e.g. a
	// tester) sees an upstream agent's (e.g. a coder's) commits. Only
	// meaningful when in.RepoPath != "".
	//
	// A fan-out is the one place this is graph-correct rather than merely
	// recency-based: runFanout captures its value once as the common fork
	// base and does NOT advance it, so every branch and the join all fork
	// from the same point and the branches are chaining dead-ends. Recency
	// chaining resumes from the join's branch afterwards.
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
		if budgetResult, exhausted := r.costExhausted(agent, envelope); exhausted {
			return budgetResult, nil
		}

		var waitDuration time.Duration
		if edge.Wait != "" {
			parsedWait, parseErr := time.ParseDuration(edge.Wait)
			if parseErr != nil {
				return RunResult{}, fmt.Errorf("workflow: parse edge wait %q on edge from %q on %q: %w", edge.Wait, edge.From, edge.On, parseErr)
			}
			waitDuration = parsedWait
		}

		// A fan-out edge forks into edge.Fanout, waits for every branch, and
		// then continues to edge.To as the join. Config validation guarantees
		// such an edge sets neither signal nor loop and does not target
		// "human", so this block cannot interact with the three that follow
		// it; `wait` IS legal and sleeps once here, before the fork, rather
		// than once per branch. An edge without Fanout creates zero
		// coroutines and takes exactly the path it took before this existed.
		if len(edge.Fanout) > 0 {
			if waitDuration > 0 {
				if err := workflow.Sleep(r.ctx, waitDuration); err != nil {
					return RunResult{}, fmt.Errorf("workflow: wait on edge from %q on %q: %w", edge.From, edge.On, err)
				}
			}
			joinParams, fanoutFail, ok := r.runFanout(edge, envelope)
			if !ok {
				return fanoutFail, nil
			}
			// The barrier just folded N branch turns into the accounted cost,
			// and the join is the next paid turn, so the gate is re-evaluated
			// here. Skipping it would bill the join unconditionally and make
			// the overshoot N+1 turns (each up to validation_retry_max + 1 paid
			// invocations) rather than the one turn the gate promises. This is
			// not the mid-fan-out gate v1 deliberately lacks: it runs after
			// every branch has drained, so it needs no cancellation story.
			if budgetResult, exhausted := r.costExhausted(agent, envelope); exhausted {
				return budgetResult, nil
			}
			// Nothing special happens after the join: the next iteration runs
			// it through the unmodified runAgentWithRetries and the
			// unmodified resolveEdge, so terminality, the cost gate, wait,
			// loop, human and signal edges all apply to it as to any agent.
			agent = edge.To
			params = joinParams
			r.state.CurrentAgent = agent
			continue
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
	// Prepare the agent's worktree once per agent turn, before the
	// validation-retry loop below — retries reuse the same worktree. A
	// disabled RepoPath keeps today's behavior exactly: Workdir stays "".
	workdir := r.in.RepoPath
	if r.in.RepoPath != "" {
		// false: the sequential path is a chain, so reuse fast-forwards and a
		// diverged branch stays a hard error rather than losing commits.
		wd, branch, fail, prepared := r.prepareWorktree(r.ctx, agent, r.lastBranch, false)
		if !prepared {
			return config.Envelope{}, fail, false
		}
		// The sequential path owns the recency cursor; prepareWorktree
		// deliberately does not, so a fan-out's branch preparations leave it
		// pointing at the common fork base.
		workdir, r.lastBranch = wd, branch
	}
	return r.runAgentTurn(r.ctx, agent, workdir, params, r.addCostLive)
}

// prepareWorktree prepares agent's worktree from baseRef and returns its
// workdir and branch. It deliberately does NOT touch r.lastBranch — callers
// own that cursor. On activity failure it returns ok=false with the terminal
// FAILED RunResult the caller returns from Run.
//
// resetToBase distinguishes the two shapes an agent's branch can have, and
// only the fan-out's branch prepares pass true: a fork must be re-pointed at
// its (possibly advanced) base on a later round, where a chain link must be
// fast-forwarded onto it and must never lose its own commits. See
// worktree.PrepareRequest.ResetToBase.
//
// ctx is the CALLER's workflow context: this may be invoked from the main
// coroutine (the sequential path) and must derive its activity context from
// whichever coroutine is current.
func (r *runner) prepareWorktree(ctx workflow.Context, agent, baseRef string, resetToBase bool) (workdir, branch string, fail RunResult, ok bool) {
	prepIn := activities.PrepareWorktreeInput{
		RepoPath:    r.in.RepoPath,
		ShortRunID:  r.shortRunID,
		Agent:       agent,
		BaseRef:     baseRef,
		ResetToBase: resetToBase,
	}
	var prep activities.PrepareWorktreeOutput
	wctx := workflow.WithActivityOptions(ctx, r.worktreeOpts)
	if err := workflow.ExecuteActivity(wctx, activities.PrepareWorktreeActivity, prepIn).Get(ctx, &prep); err != nil {
		return "", "", RunResult{
			Outcome:    OutcomeFailed,
			FinalAgent: agent,
			Message:    fmt.Sprintf("agent %q: PrepareWorktree activity failed: %v", agent, err),
		}, false
	}
	return prep.Path, prep.Branch, RunResult{}, true
}

// runAgentTurn is the validation-retry loop for one agent turn, over an
// already-resolved workdir. ctx is the caller's workflow context — the main
// coroutine's on the sequential path, a branch coroutine's own during a
// fan-out — and every activity future is created and awaited on it.
//
// onCost is called with each invocation's reported cost at exactly the point
// the accumulation happens: immediately after the RunAgent activity returns,
// for EVERY invocation including validation retries. The sequential path
// passes r.addCostLive, which writes State straight away so a GetState query
// landing mid-turn sees it; a branch coroutine passes its own private
// accumulator, so the parent can fold branch costs into State in declared
// order after the barrier.
func (r *runner) runAgentTurn(ctx workflow.Context, agent, workdir string, params activities.PromptParams, onCost func(usd float64, known bool)) (envelope config.Envelope, failResult RunResult, ok bool) {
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
			Model:          agentCfg.Model,
			PromptTemplate: agentCfg.PromptTemplate,
			Workdir:        workdir,
			Params:         params,
			SessionID:      as.SessionID,
		}
		actx := workflow.WithActivityOptions(ctx, r.runAgentOpts)
		if err := workflow.ExecuteActivity(actx, activities.RunAgentActivity, runIn).Get(ctx, &out); err != nil {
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
		onCost(out.CostUSD, out.CostKnown)

		var res activities.ValidateOutputResult
		valIn := activities.ValidateOutputInput{RawPath: out.RawPath, ResponseSchema: agentCfg.ResponseSchema}
		vctx := workflow.WithActivityOptions(ctx, r.validateOpts)
		if err := workflow.ExecuteActivity(vctx, activities.ValidateOutputActivity, valIn).Get(ctx, &res); err != nil {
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
			pctx := workflow.WithActivityOptions(ctx, r.publishOpts)
			if err := workflow.ExecuteActivity(pctx, activities.PublishArtifactActivity, publishIn).Get(ctx, &pubOut); err != nil {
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

// costAcc is a private cost accumulator a branch coroutine folds its own
// invocations into, off State, so the parent can add branch costs to State
// itself in config-declared order after the barrier. Float addition is not
// associative: folding in completion order could differ in the last bits from
// folding in declared order, and declared order is the only one stable across
// a replay.
type costAcc struct {
	USD   float64
	Known bool
}

func (c *costAcc) add(usd float64, known bool) {
	if known {
		c.USD += usd
		c.Known = true
	}
}

// addCostLive is the sequential path's cost callback: it writes State directly,
// at exactly the point the code accumulated cost before this callback existed,
// so a GetState query landing between RunAgent and ValidateOutput still sees
// the new cost.
func (r *runner) addCostLive(usd float64, known bool) {
	if known {
		r.state.CostUSD += usd
		r.state.CostKnown = true
	}
}

// costExhausted reports whether budgets.cost_max_usd has been reached, along
// with the terminal BUDGET_EXHAUSTED result the caller returns from Run. agent
// and envelope identify the turn the budget stopped *after*, and its artifacts
// are carried through so a stopped run still reports what it produced. At the
// sequential call site that is the last turn actually paid for; at the
// post-barrier call site it is the fan-out SOURCE — the last edge-resolved
// turn — even though the spend that crossed the cap was the branches': a
// branch is not an edge-resolved turn, and picking one of N would be
// arbitrary. The branches' own statuses and artifacts are not lost, they are
// in RunResult.Branches.
//
// Enforcement is inherently post-hoc: cost is only known once the CLI has been
// paid for, so the budget stops the next turn. It is evaluated at every point
// where a next paid turn is about to start — after an agent's turn resolves an
// edge, and again after a fan-out's barrier folds its branches in, before the
// join runs — so the overshoot stays one agent turn (validation_retry_max + 1
// invocations, since the gate sits outside the validation-retry loop) plus, for
// a fan-out, the N branch turns that were already running concurrently and are
// never cancelled.
//
// The CostKnown guard is arithmetically redundant — an unknown cost sums as 0 —
// and kept because it states the rule: the budget fires only on cost a harness
// actually reported, never on an absent one read as $0.
func (r *runner) costExhausted(agent string, envelope config.Envelope) (RunResult, bool) {
	limit := r.in.Config.Budgets.CostMaxUSD
	if limit <= 0 || !r.state.CostKnown || r.state.CostUSD < limit {
		return RunResult{}, false
	}
	return RunResult{
		Outcome:     OutcomeBudgetExhausted,
		FinalAgent:  agent,
		FinalStatus: envelope.Status,
		Message:     fmt.Sprintf("cost budget exhausted: $%.4f accounted >= budgets.cost_max_usd $%.4f", r.state.CostUSD, limit),
		Artifacts:   envelope.Artifacts,
	}, true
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
