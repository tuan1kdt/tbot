package workflow

import (
	"fmt"
	"strings"

	"go.temporal.io/sdk/workflow"

	"github.com/tuanla/tbot/internal/activities"
	"github.com/tuanla/tbot/internal/config"
)

// branchSlot is one branch's private result cell. Indexed by DECLARED
// position, never keyed by agent name: a map's iteration order must never
// reach a decision, and a slice index makes that structurally impossible.
type branchSlot struct {
	env    config.Envelope
	branch string
	cost   costAcc
	fail   RunResult
	ok     bool
}

// runFanout runs every agent in edge.Fanout concurrently for exactly one turn
// each, waits for all of them, and returns the PromptParams for the join agent
// (edge.To). On any branch failure it returns ok=false together with the
// terminal RunResult the caller returns straight from Run.
//
// Determinism, which is the whole point of the shape below:
//
//   - Coroutines are created by iterating a slice in declared order, so
//     creation order — and therefore the order their activities are scheduled
//     in — is fixed on both the original execution and every replay.
//   - The barrier is a WaitGroup, whose wake condition is a count, never an
//     identity. Nothing here observes which branch finished first.
//   - Results live in a slice indexed by declared position, and every
//     reduction below ranges that slice. No map is ranged over to make a
//     decision anywhere in this feature.
//   - The shared scalars (CostUSD, CostKnown, lastBranch, loopsTaken,
//     CurrentAgent, Phase, WaitingSignal, ActiveAgents, Branches) are written
//     only by the parent, before the fork or after the barrier. The only
//     shared thing a coroutine touches is r.state.Agents[itsOwnName], and
//     validation guarantees no two coroutines share an agent name.
//
// The governing failure rule is DRAIN, NEVER CANCEL: all N branches run to
// their own completion before any decision is made. A branch that fails in ten
// seconds still waits out a sibling's full CLI call; a cancelled branch would
// leave a half-written worktree and a half-finished CLI session, and it was
// paid for the moment its process started.
func (r *runner) runFanout(edge config.Edge, from config.Envelope) (activities.PromptParams, RunResult, bool) {
	n := len(edge.Fanout)

	// forkBase is captured ONCE: every branch forks from the same ref, a star
	// rather than the sequential path's chain. Chaining branch i off branch
	// i-1 would serialise the very thing being parallelised and make the
	// declared order semantically load-bearing.
	forkBase := r.lastBranch

	// 1. Worktree prep runs SEQUENTIALLY, in declared order, in the parent
	//    coroutine, before any workflow.Go. internal/worktree.Prepare shells
	//    out to git with no in-process lock and its safety under concurrent
	//    same-repo `git worktree add` is unverified; serialising costs N
	//    sub-second git calls and deletes the question, while the concurrency
	//    that actually matters — the long CLI call — is fully preserved.
	//    This is also failure tier 0: a prepare failure here means zero CLIs
	//    were launched and there is nothing to drain.
	//
	//    r.lastBranch is deliberately NOT written, so it stays forkBase and
	//    the join, running through the ordinary sequential path afterwards,
	//    forks from the same point. That is what makes
	//    `git diff HEAD..tbot/<short>/linter` a clean per-branch delta from
	//    the join's own worktree.
	//
	//    Branch prepares pass resetToBase=true. A branch is a FORK, not a
	//    chain link: nothing ever merges its commits, and on a second
	//    traversal of this edge (the shipped example loops back through the
	//    join into the source, which then fans out again) forkBase has moved
	//    past the branch's round-1 commits. The chain path's `--ff-only`
	//    refresh cannot fast-forward a fork onto a base that advanced past it,
	//    so it would hard-error at this tier and discard the entire round;
	//    re-pointing the branch at forkBase is what "every branch forks from
	//    forkBase" already claims to mean. Round-1 branch commits are lost by
	//    that — see worktree.PrepareRequest.ResetToBase for why that is the
	//    cheaper of the two losses.
	//    ActiveAgents is set BEFORE the prep loop: the fan-out has begun the
	//    moment its edge resolved, and prep is up to N sequential activities
	//    (each with a 5m StartToClose and 3 attempts) during which a GetState
	//    query would otherwise show the run idling on the source with no
	//    branches in sight. A tier-0 failure clears it — and clears Branches,
	//    which still holds the PREVIOUS round's outcomes: the failure result
	//    names an agent of THIS round, and RunResult.Branches is copied from
	//    State unconditionally, so leaving the stale round in place would
	//    present it as if it belonged to the failed one. (Tiers 1-3 never
	//    have this problem: they return after step 4 rewrites Branches.)
	r.state.ActiveAgents = append([]string(nil), edge.Fanout...)
	workdirs := make([]string, n)
	branches := make([]string, n)
	for i, name := range edge.Fanout {
		workdirs[i] = r.in.RepoPath
		if r.in.RepoPath != "" {
			wd, branch, fail, ok := r.prepareWorktree(r.ctx, name, forkBase, true)
			if !ok {
				r.state.ActiveAgents = nil
				r.state.Branches = nil
				return activities.PromptParams{}, fail, false
			}
			workdirs[i], branches[i] = wd, branch
		}
	}

	// 2. Fan out. Each coroutine writes ONLY its own slot and its own
	//    r.state.Agents entry, and runs its activities on its own ctx.
	slots := make([]branchSlot, n)
	wg := workflow.NewWaitGroup(r.ctx)
	wg.Add(n)
	// i and name are per-iteration variables (Go >= 1.22), so each closure
	// captures its own branch. Under the pre-1.22 shared-variable semantics
	// every coroutine would run the last branch — silently, and only under
	// concurrency — so this is load-bearing, not idiom.
	for i, name := range edge.Fanout {
		// The branch's brief is the fan-out source's message. The source is
		// upstream of everything the join will see, and is deliberately not
		// re-threaded to the join.
		bp := activities.PromptParams{Task: r.in.Task, Feedback: from.Message}
		workflow.Go(r.ctx, func(gctx workflow.Context) {
			defer wg.Done()
			env, fail, ok := r.runAgentTurn(gctx, name, workdirs[i], bp, slots[i].cost.add)
			slots[i].env, slots[i].fail, slots[i].ok = env, fail, ok
			slots[i].branch = branches[i]
		})
	}

	// 3. Barrier. Drain all n, always: no selector, no cancellation, no
	//    first-wins race.
	wg.Wait(r.ctx)
	r.state.ActiveAgents = nil

	// 4. Fold the shared scalars, single-threaded, in DECLARED order. Float
	//    addition is not associative, so the cost fold's order is part of the
	//    run's output, not an implementation detail.
	results := make([]activities.BranchResult, 0, n)
	for i, name := range edge.Fanout {
		if slots[i].cost.Known {
			r.state.CostUSD += slots[i].cost.USD
			r.state.CostKnown = true
		}
		br := activities.BranchResult{Agent: name, Branch: slots[i].branch}
		if slots[i].ok {
			br.Status, br.Message, br.Artifacts = slots[i].env.Status, slots[i].env.Message, slots[i].env.Artifacts
		} else {
			br.Error = slots[i].fail.Message
		}
		results = append(results, br)
	}
	// Only the most recent fan-out is kept; a config that fans out twice
	// reports the last round. Recorded before the ladder below so a failed
	// fan-out still reports all N outcomes, siblings included.
	r.state.Branches = results

	// 5. Reduce by a FIXED severity ladder, scanning DECLARED order within
	//    each tier, so FinalAgent is a function of the config and never of
	//    which branch happened to finish first.
	//
	//    Tier 1 — an activity error or exhausted validation retries —
	//    outranks tier 2 because an infrastructure or schema failure is
	//    strictly worse-known than a modelled FAILED; tier 2 outranks tier 3
	//    because FAILED is the more actionable report. In every one of them
	//    the join never runs, so its contract stays simple: it only ever sees
	//    N healthy branches.
	for i := range slots {
		if !slots[i].ok {
			return activities.PromptParams{}, slots[i].fail, false
		}
	}
	for i, name := range edge.Fanout {
		if slots[i].env.Status == config.StatusFailed {
			return activities.PromptParams{}, RunResult{
				Outcome:     OutcomeFailed,
				FinalAgent:  name,
				FinalStatus: config.StatusFailed,
				Message:     fmt.Sprintf("fan-out branch %q failed: %s", name, slots[i].env.Message),
				Artifacts:   slots[i].env.Artifacts,
			}, false
		}
	}
	// NEED_INFO escalates rather than parking or being passed to the join as
	// data. v1 cannot park inside a branch — State.Phase/WaitingSignal are
	// scalars and the human-answer payload has no branch qualifier — and
	// ESCALATED already means "a human was needed and could not be reached".
	// Escalating makes the limitation observable instead of quietly letting
	// another model answer a question meant for a person. Note this is why a
	// wildcard NEED_INFO -> human edge does not fire for a branch agent:
	// branch statuses are never edge-resolved at all.
	for i, name := range edge.Fanout {
		if slots[i].env.Status == config.StatusNeedInfo {
			return activities.PromptParams{}, RunResult{
				Outcome:     OutcomeEscalated,
				FinalAgent:  name,
				FinalStatus: config.StatusNeedInfo,
				Message:     fmt.Sprintf("fan-out branch %q needs information and v1 cannot pause inside a branch: %s", name, slots[i].env.Message),
			}, false
		}
	}

	// 6. Tier 4: every branch produced a healthy envelope, so build the
	//    join's params. Feedback holds the same content as Branches on
	//    purpose — see PromptParams.Branches.
	return activities.PromptParams{
		Task:     r.in.Task,
		Feedback: branchFeedback(results),
		Branches: results,
	}, RunResult{}, true
}

// branchFeedback renders the branch results as the plain-text Feedback a
// template that predates .Branches still understands, in the same declared
// order as the slice it folds.
func branchFeedback(brs []activities.BranchResult) string {
	lines := make([]string, 0, len(brs))
	for _, br := range brs {
		lines = append(lines, fmt.Sprintf("[%s] %s: %s", br.Agent, br.Status, br.Message))
	}
	return strings.Join(lines, "\n\n")
}
