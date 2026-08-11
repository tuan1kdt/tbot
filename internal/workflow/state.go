package workflow

import (
	"github.com/tuanla/tbot/internal/activities"
	"github.com/tuanla/tbot/internal/config"
)

// AgentState is the per-agent bookkeeping exposed by the GetState query.
type AgentState struct {
	LastStatus        string // the status of the last successfully validated envelope
	Invocations       int    // total RunAgent calls for this agent, including validation retries
	ValidationRetries int    // count of invalid ValidateOutput results seen for this agent

	// SessionID is the CLI session this agent's invocations converse in,
	// as reported by the harness ("" for session-less harnesses). Set from
	// RunAgentOutput.SessionID after every invocation and threaded back
	// into the next RunAgentInput for this agent, so a NEED_INFO answer, a
	// critic-loop feedback pass, or a validation retry is a follow-up
	// message in the same session rather than a fresh conversation.
	SessionID string
}

// State is the live status of a workflow run, returned by the GetState
// query. A single State value is owned and mutated only by the main
// workflow goroutine (Run and its helpers); the query handler never mutates
// it and only ever returns a snapshot (see snapshot below).
type State struct {
	CurrentAgent    string
	Phase           string // "running" | "waiting_human" | "waiting_signal" | "done"
	WaitingSignal   string // non-empty only while Phase=="waiting_signal"
	Agents          map[string]AgentState
	Loops           map[string]int // "tester->coder" -> traversals
	BudgetRemaining int
	Outcome         string

	// CostUSD is the run's accounted spend: the sum of the USD costs the
	// harnesses themselves reported, over every invocation of every agent.
	// CostKnown is false until at least one of them reported a cost at all,
	// and it is what tells "nothing was reported" apart from "$0 was
	// reported" — an unreported cost is never a real $0. Both are zero for
	// runs recorded before these fields existed.
	CostUSD   float64
	CostKnown bool

	// ActiveAgents lists the branch agents of a fan-out running concurrently
	// right now, in the edge's declared order. Empty except while a fan-out's
	// branches are in flight — which is always, for a config that uses none.
	// CurrentAgent deliberately stays at the fan-out's SOURCE for the whole
	// parallel phase: picking one branch out of N would be an arbitrary
	// answer where this field is the honest one, and a consumer that predates
	// fan-out never sees an idle-looking run.
	ActiveAgents []string

	// Branches records the most recently completed fan-out's per-branch
	// outcomes, in declared order — including the siblings of a branch that
	// failed, so a failed fan-out is not a black hole. A later fan-out
	// replaces it wholesale rather than accumulating, which bounds this query
	// payload. Empty until one completes — and cleared again if a later
	// fan-out fails during worktree prep, before launching any branch: the
	// terminal result names that round's failure, and a previous round's
	// outcomes must not masquerade as its per-branch detail.
	Branches []activities.BranchResult
}

// snapshot returns a copy of s safe to hand to a query caller. Both maps and
// both slices are copied — cp := *s aliases backing arrays — so a query racing
// a workflow mutation can never observe, or hand out, state aliased with the
// live State. Branches is written entry by entry while the parent folds branch
// results after a barrier, so a shallow copy could expose a half-written
// round.
func (s *State) snapshot() State {
	cp := *s

	cp.Agents = make(map[string]AgentState, len(s.Agents))
	for name, as := range s.Agents {
		cp.Agents[name] = as
	}

	cp.Loops = make(map[string]int, len(s.Loops))
	for edge, n := range s.Loops {
		cp.Loops[edge] = n
	}

	cp.ActiveAgents = append([]string(nil), s.ActiveAgents...)

	cp.Branches = append([]activities.BranchResult(nil), s.Branches...)
	for i := range cp.Branches {
		cp.Branches[i].Artifacts = append([]config.ArtifactRef(nil), cp.Branches[i].Artifacts...)
	}

	return cp
}
