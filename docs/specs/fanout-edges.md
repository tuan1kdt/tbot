# Spec: parallel fan-out / join edges

This spec extends tbot's config vocabulary and workflow interpreter so one
status can start **N agents concurrently**, wait for all of them, and then
run a single **join agent** that sees every branch's result. Today the
engine is strictly sequential: `internal/workflow/run.go` contains no
`workflow.Go` calls at all, one agent runs at a time, and `State` has a
single `CurrentAgent`.

It is split into milestones sized so that **one milestone fits comfortably
in a single agent invocation** (there is a 30-minute activity timeout).
Implement ONLY the milestone named in your task. Do not start the next one.

Sections 1–8 are the **binding contract**: they say exactly what to build.
Section 9 slices that contract into milestones with acceptance criteria.
Where this spec and your instinct disagree, the spec wins — it is the
resolution of a design bake-off, and the alternatives were rejected for
reasons recorded in section 8.

---

## 1. Motivation

The canonical review pipeline is not a chain. After a coder finishes you
want a linter, a test runner and a security scanner to look at the same
work *at the same time*, and then one reviewer to weigh what they all said.
Today that must be written as a chain (`coder -> linter -> tester ->
reviewer`), which is wrong in three ways: it is N times slower than it
needs to be, it makes the linter's output an input to the tester (they are
independent judgements), and the base-ref chain silently makes each
inspector's worktree depend on the previous inspector's.

Fan-out edges express the real shape: **one source status, N independent
branch agents, one join agent.**

Two properties are non-negotiable and shape every decision below:

- **Replay determinism.** Temporal recovers a run by replaying history. If
  any decision — an ordering, a sum, a "which one failed" — depends on
  which branch finished first in wall-clock time, a replay can diverge and
  corrupt the run silently. Therefore: **completion order is never an
  input to anything.** Every ordering in this feature comes from the
  config-declared branch order.
- **Backward compatibility.** An edge without `fanout` must behave
  byte-for-byte as it does today, producing an identical activity sequence
  and an identical history. Every config in `examples/` must load,
  validate and run unchanged.

---

## 2. Config syntax

### 2.1 The field

`config.Edge` gains exactly one field (`internal/config/config.go`):

```go
// Edge is a state-machine transition triggered by an agent's response status.
type Edge struct {
	From string `json:"from"`
	On   string `json:"on"`
	To   string `json:"to"`
	// Fanout, when non-empty, makes this a fan-out edge: every agent named
	// here runs concurrently from a common base ref for exactly one turn,
	// and only when all of them have finished does To run as the join
	// agent, seeing every branch's result. Empty (the default, and the
	// shape of every edge written before this field existed) means an
	// ordinary edge.
	Fanout []string `json:"fanout,omitempty"`
	Loop   bool     `json:"loop,omitempty"`
	Wait   string   `json:"wait,omitempty"`
	Signal string   `json:"signal,omitempty"`
}
```

Adding a field to `Edge` is replay-safe: `RunInput` carries the whole
`Config` into Temporal history, and a payload recorded before this field
existed decodes with `Fanout == nil`. Renaming or retyping an existing
field would **not** be safe, which is why `To` stays a required scalar
`string` instead of becoming `[]string`.

`To` staying a required scalar also buys three things for free:

- `config.Validate`'s duplicate-`(from, on)` rejection
  (`internal/config/validate.go`) never has to be relaxed: one fan-out is
  one `Edge` value, so it occupies one `(from, on)` key.
- `reachableAgents`' BFS already reaches the join through `To`.
- A fan-out with no join is syntactically inexpressible, so v1 needs no
  join-matching or convergence analysis at all.

### 2.2 Why `fanout` and not `parallel`

The field is named `fanout` to match the feature's name in the docs, the
spec file, and the example files. Read the edge left to right and it is
prose: *from `coder`, on `COMPLETED`, fan out through `linter` and
`tester`, to `reviewer`.* JSON keys are unordered, but they are *read* in
written order, so write `fanout` before `to`.

### 2.3 Worked example — `examples/fanout.json`

`examples/critic-loop.json` is deliberately **not** modified: leaving it
untouched makes rule "no fan-out means no behavior change" provable by
diff.

```json
{
  "version": "1",
  "start": "coder",
  "agents": {
    "coder":    { "harness": "mock", "prompt_template": "prompts/coder.md",    "response_schema": "../schemas/responses/coder.json" },
    "linter":   { "harness": "mock", "prompt_template": "prompts/linter.md",   "response_schema": "../schemas/responses/tester.json" },
    "tester":   { "harness": "mock", "prompt_template": "prompts/tester.md",   "response_schema": "../schemas/responses/tester.json" },
    "reviewer": { "harness": "mock", "prompt_template": "prompts/reviewer.md", "response_schema": "../schemas/responses/tester.json" }
  },
  "edges": [
    { "from": "coder",    "on": "COMPLETED",    "fanout": ["linter", "tester"], "to": "reviewer" },
    { "from": "reviewer", "on": "BUG_DETECTED", "to": "coder", "loop": true },
    { "from": "*",        "on": "NEED_INFO",    "to": "human" }
  ],
  "budgets": {
    "critic_loop_max": 5,
    "validation_retry_max": 3,
    "need_info_timeout": "30m"
  }
}
```

No change to `schemas/embed.go` is required: `linter`, `tester` and
`reviewer` all resolve `response_schema` by **base name** to the already
registered `tester.json`, whose status enum is
`TESTED | BUG_DETECTED | FAILED | NEED_INFO`.

Read it: `coder` COMPLETED forks into `linter` and `tester` running
concurrently; when both are done, `reviewer` runs as the join with both
results in its prompt. `reviewer` BUG_DETECTED is an *ordinary* loop edge
back to `coder` (consuming `critic_loop_max` as today), and the second pass
through `coder` COMPLETED fans out again. The wildcard NEED_INFO edge
governs `coder` and `reviewer` — and deliberately does **not** govern
`linter`/`tester`; see §4.3.

---

## 3. Runtime semantics

### 3.1 Where the fan-out happens in `loop()`

Inside `runner.loop()`, after the terminal-status return, after the cost
gate, and after `waitDuration` is parsed, insert **one** new block, placed
**before** the `edge.To == "human"` block:

```go
if len(edge.Fanout) > 0 {
	if waitDuration > 0 {
		if err := workflow.Sleep(r.ctx, waitDuration); err != nil {
			return RunResult{}, fmt.Errorf("workflow: wait on edge from %q on %q: %w", edge.From, edge.On, err)
		}
	}
	joinParams, failResult, ok := r.runFanout(edge, envelope)
	if !ok {
		return failResult, nil
	}
	agent = edge.To
	params = joinParams
	r.state.CurrentAgent = agent
	continue
}
```

`wait` on a fan-out edge sleeps **once, before the fork** — it is not a
per-branch delay. Validation (§6) guarantees a fan-out edge sets neither
`signal` nor `loop` and does not target `human`, so this block cannot
interact with the three blocks that follow it.

### 3.2 Prerequisite refactor (behavior-preserving, no new tests)

Three mechanical changes must land first, with the existing suite green and
**no behavior change on the sequential path**. They are the highest
regression risk in the whole feature and belong in their own commit.

**(a) Store `ActivityOptions` values, not pre-derived contexts.** Replace
`runner`'s four `runAgentCtx / validateCtx / worktreeCtx / publishCtx`
fields with the four `workflow.ActivityOptions` values
(`runAgentOpts / validateOpts / worktreeOpts / publishOpts`). Every call
site derives its own context from the **caller's** ctx:

```go
actx := workflow.WithActivityOptions(ctx, r.runAgentOpts)
```

This is load-bearing, not cosmetic. Inside a `workflow.Go` coroutine you
must create and await activity futures on a context carrying *that*
coroutine's dispatcher state; blocking on a parent-derived future from a
child coroutine is the classic way to get "block on coroutine that is not
current". The option bag is an immutable value and is safe to share; the
context is not. **Verify this against SDK v1.47 with a replay test before
writing anything else** (see §9, Milestone B).

**(b) Split the worktree prep out of `runAgentWithRetries`:**

```go
// prepareWorktree prepares agent's worktree from baseRef and returns its
// workdir and branch. It deliberately does NOT touch r.lastBranch —
// callers own that cursor.
func (r *runner) prepareWorktree(ctx workflow.Context, agent, baseRef string) (workdir, branch string, fail RunResult, ok bool)

// runAgentTurn is today's validation-retry loop verbatim, minus the
// worktree block, taking an already-resolved workdir and the caller's ctx.
func (r *runner) runAgentTurn(ctx workflow.Context, agent, workdir string, params activities.PromptParams, onCost func(usd float64, known bool)) (config.Envelope, RunResult, bool)
```

`runAgentWithRetries` keeps its exact signature and becomes:

```go
func (r *runner) runAgentWithRetries(agent string, params activities.PromptParams) (config.Envelope, RunResult, bool) {
	workdir := r.in.RepoPath
	if r.in.RepoPath != "" {
		wd, br, fail, ok := r.prepareWorktree(r.ctx, agent, r.lastBranch)
		if !ok {
			return config.Envelope{}, fail, false
		}
		workdir, r.lastBranch = wd, br
	}
	return r.runAgentTurn(r.ctx, agent, workdir, params, r.addCostLive)
}
```

**(c) Make cost accumulation a parameter.** `runAgentTurn` calls
`onCost(out.CostUSD, out.CostKnown)` at exactly the point today's code
accumulates cost — immediately after the `RunAgent` activity's `.Get`,
inside the validation-retry loop. Two callers supply it:

```go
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

// addCostLive is the sequential path's callback: it writes State directly,
// preserving today's mid-turn observability exactly (a GetState query
// landing between RunAgent and ValidateOutput sees the new cost).
func (r *runner) addCostLive(usd float64, known bool) {
	if known {
		r.state.CostUSD += usd
		r.state.CostKnown = true
	}
}
```

A branch coroutine passes `slots[i].cost.add` instead, so branch costs
accumulate off `State` and are folded in by the parent, in declared order,
after the barrier. Float addition is not associative: folding in completion
order could differ in the last bits from folding in config order, and
config order is the only order that is stable across re-runs.
`TestRun_GetStateReportsCostMidRun` must still pass unchanged.

### 3.3 `runFanout` — the normative implementation

```go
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

// runFanout runs every agent in edge.Fanout concurrently for exactly one
// turn each, waits for all of them, and returns the PromptParams for the
// join agent (edge.To). On any branch failure it returns ok=false with the
// terminal RunResult the caller returns from Run.
func (r *runner) runFanout(edge config.Edge, from config.Envelope) (activities.PromptParams, RunResult, bool) {
	n := len(edge.Fanout)
	forkBase := r.lastBranch // captured ONCE: every branch forks from here

	// 1. SEQUENTIAL worktree prep, in declared order, in the parent
	//    coroutine, before any workflow.Go. internal/worktree.Prepare holds
	//    no in-process lock and its safety under concurrent same-repo
	//    `git worktree add` is unverified; serialising costs milliseconds
	//    and removes the question. r.lastBranch is deliberately NOT
	//    written, so it stays forkBase and the join forks from it too.
	workdirs := make([]string, n)
	branches := make([]string, n)
	for i, name := range edge.Fanout {
		workdirs[i] = r.in.RepoPath
		if r.in.RepoPath != "" {
			wd, br, fail, ok := r.prepareWorktree(r.ctx, name, forkBase)
			if !ok {
				return activities.PromptParams{}, fail, false
			}
			workdirs[i], branches[i] = wd, br
		}
	}

	r.state.ActiveAgents = append([]string(nil), edge.Fanout...)

	// 2. Fan out. Each coroutine writes ONLY slots[i] and its own
	//    r.state.Agents[name] entry. Nothing else shared is touched.
	slots := make([]branchSlot, n)
	wg := workflow.NewWaitGroup(r.ctx)
	wg.Add(n)
	for i := range edge.Fanout {
		i, name := i, edge.Fanout[i]
		bp := activities.PromptParams{Task: r.in.Task, Feedback: from.Message}
		workflow.Go(r.ctx, func(gctx workflow.Context) {
			defer wg.Done()
			env, fail, ok := r.runAgentTurn(gctx, name, workdirs[i], bp, slots[i].cost.add)
			slots[i].env, slots[i].fail, slots[i].ok = env, fail, ok
			slots[i].branch = branches[i]
		})
	}

	// 3. BARRIER. Drain all n, always. No selector, no cancellation, no
	//    first-wins race: nothing here inspects WHICH branch finished.
	wg.Wait(r.ctx)
	r.state.ActiveAgents = nil

	// 4. Fold shared scalars, single-threaded, in DECLARED order.
	results := make([]activities.BranchResult, 0, n)
	for i, name := range edge.Fanout {
		r.state.CostUSD, r.state.CostKnown = foldCost(r.state.CostUSD, r.state.CostKnown, slots[i].cost)
		br := activities.BranchResult{Agent: name, Branch: slots[i].branch}
		if slots[i].ok {
			br.Status, br.Message, br.Artifacts = slots[i].env.Status, slots[i].env.Message, slots[i].env.Artifacts
		} else {
			br.Error = slots[i].fail.Message
		}
		results = append(results, br)
	}
	r.state.Branches = results // most recent fan-out wins; see §5

	// 5. Severity ladder (§4), scanning DECLARED order within each tier.
	//    FinalAgent is therefore a config-order function, never a
	//    wall-clock one.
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

	// 6. Success: build the join's params.
	return activities.PromptParams{
		Task:     r.in.Task,
		Feedback: branchFeedback(results),
		Branches: results,
	}, RunResult{}, true
}
```

`foldCost` is a two-line helper (`if c.Known { usd += c.USD; known = true }`)
or an inline block — implementer's choice, but the fold must be in declared
order and must run in the parent after the barrier.

### 3.4 Determinism audit — the properties an implementation must preserve

Every one of these is checkable by reading `runFanout`:

- Coroutines are created by iterating a **slice** in declared order, so
  creation order is fixed on both original execution and replay.
- The barrier is a `workflow.WaitGroup`, whose wake condition is a count,
  never an identity. Nothing observes which branch finished first.
- Results live in a slice indexed by declared position. **No map is ranged
  over to make a decision anywhere in this feature.**
- Shared scalars — `CostUSD`, `CostKnown`, `lastBranch`, `loopsTaken`,
  `CurrentAgent`, `Phase`, `WaitingSignal`, `ActiveAgents`, `Branches` —
  are written **only** by the parent, before the fork or after the barrier.
- The only shared thing a coroutine touches besides its own slot is
  `r.state.Agents[itsOwnName]`. Validation (§6) guarantees no two
  coroutines share an agent name, and Temporal coroutines are cooperatively
  scheduled (one runs at a time, yielding only at await points), so the
  existing read-modify-write pattern stays safe with no lock.
- No `time.Now()`, no bare `go`, no I/O, no `workflow.Selector`.
- When `Fanout` is empty, **zero** coroutines are created and the code path
  is exactly today's. A fan-out-free config produces a byte-identical
  history.

### 3.5 What the join agent receives

`activities.PromptParams` gains one field:

```go
// Branches carries one entry per branch of the fan-out that led to this
// agent, in the CONFIG-DECLARED order of that edge's fanout list — never
// completion order. Empty on every non-join turn.
Branches []BranchResult
```

The join's params are exactly:

| field | value |
| --- | --- |
| `Task` | `r.in.Task`, as always |
| `Feedback` | the deterministic fold of `Branches` (below) |
| `Branches` | all N `BranchResult`s, declared order |
| `ValidationError` | `""` (populated normally by the join's own validation-retry loop) |
| `HumanAnswer`, `SignalPayload` | `""` |

`Feedback` is a deterministic fold over the same slice, in the same order:

```go
// branchFeedback renders the branch results as the plain-text Feedback a
// template that predates .Branches still understands.
func branchFeedback(brs []activities.BranchResult) string {
	lines := make([]string, 0, len(brs))
	for _, br := range brs {
		lines = append(lines, fmt.Sprintf("[%s] %s: %s", br.Agent, br.Status, br.Message))
	}
	return strings.Join(lines, "\n\n")
}
```

Holding the same data twice is a deliberate cost, paid for two concrete
reasons:

1. A prompt template that only knows `{{.Feedback}}` — i.e. every template
   written before this feature — still receives the branch content instead
   of an empty string.
2. `activities.followupMessage` ignores the template entirely on a
   session-resume turn and builds its message from
   `Feedback`/`HumanAnswer`/`SignalPayload`. Setting `Feedback` means
   **`followupMessage` needs no change at all**, and a join agent revisited
   through a loop-back still receives its branches' content. This is not an
   assumption: §9 Milestone C requires a regression test that loops back
   into a join agent and asserts the resumed turn's message still contains
   the fold.

**Whose feedback reaches whom.** Each *branch* receives the fan-out
source's message as its `Feedback` — that is the branch's brief. The
*join* receives the branches. The source's message is therefore upstream of
everything in `Branches` and is deliberately not re-threaded to the join;
if an author wants it verbatim they put it in the branch prompts.

`renderPrompt` uses `Option("missingkey=error")`, which errors on a missing
map key, not on an unreferenced struct field, so every existing template
keeps rendering unchanged.

### 3.6 After the join responds

Nothing new happens. The fan-out block ends by setting `agent = edge.To`
and `params = joinParams`; the next `loop()` iteration runs the join
through the unmodified `runAgentWithRetries` and the unmodified
`resolveEdge`. Terminality, the cost gate, `wait`, `loop`, human edges and
signal edges all apply to the join exactly as they apply to any agent
today. In the worked example the join's BUG_DETECTED takes the ordinary
loop edge back to `coder`; a join status with no matching edge terminates
the run (COMPLETED, or FAILED if the status was FAILED).

---

## 4. Failure matrix

**Governing rule: v1 DRAINS, NEVER CANCELS.** All N branches always run to
their own completion before any decision is made. No sibling is ever
cancelled.

Why: cancellation needs a per-branch `workflow.WithCancel` context,
cancellation propagation into `RunProcess`'s process-group kill, and a
Temporal-cancellation-vs-activity-error distinction in the runner — a large
new surface. A cancelled agent also leaves a half-written worktree and a
half-finished CLI session, and tbot has no story for either. And the branch
was paid for the moment its CLI started.

After the barrier, reduce by a **fixed severity ladder**, scanning branches
in **declared order within each tier**:

| # | Condition | Siblings | Join runs? | `Outcome` | `FinalAgent` | `FinalStatus` | `Message` |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 0 | `PrepareWorktree` fails for a branch | not yet started | no | `FAILED` | that branch | `""` | today's `agent %q: PrepareWorktree activity failed: %v` |
| 1 | A branch's activity errors, or its validation retries exhaust | drained | no | `FAILED` | that branch | `""` | the `failResult.Message` `runAgentTurn` already builds |
| 2 | A branch envelope has `status: "FAILED"` | drained | no | `FAILED` | that branch | `FAILED` | `fan-out branch %q failed: <envelope message>` |
| 3 | A branch envelope has `status: "NEED_INFO"` | drained | no | `ESCALATED` | that branch | `NEED_INFO` | `fan-out branch %q needs information and v1 cannot pause inside a branch: <question>` |
| 4 | Every branch produced a valid envelope that is neither FAILED nor NEED_INFO | — | **yes** | decided by the join's own status, through ordinary edge resolution | | | |

In tiers 1–3 the join **never runs**, and `State.Branches` /
`RunResult.Branches` still record **all N** outcomes — a failed fan-out is
not a black hole, the operator sees the whole picture including the
siblings' published artifacts.

### 4.1 Notes on tier 0

Because all prepares are sequential and happen before any coroutine exists,
this fails fast: zero CLIs launched, nothing to drain, no agent turn paid
for. That is strictly better than today's ordering.

### 4.2 Why the ladder, and why declared order

A fixed precedence is the only deterministic choice — "whichever finished
first" is a wall-clock input and is forbidden. Tier 1 outranks tier 2
because an infrastructure or schema failure is strictly worse-known than a
modelled `FAILED`. Tier 2 outranks tier 3 because `FAILED` is the more
actionable report. Within a tier, the first branch in **declared** order
wins, so `FinalAgent` is a function of the config, not of the machine's
mood.

### 4.3 Why NEED_INFO escalates rather than parks or passes through

The human machinery assumes exactly one parked position: `State.Phase` and
`State.WaitingSignal` are scalars, there is one `human-answer` channel, and
its payload (in `run.go`, in `cmd/signal` and in the UI's POST body) is a
bare string with no branch qualifier. Parking inside a branch means
answering "which branch is this answer for?", which means changing the
signal payload shape, which breaks `cmd/signal` and `internal/ui` together.
That is v2.

Given that v1 cannot park, the choice is *escalate* or *pass the question
to the join as data*. **v1 escalates.** `ESCALATED` already means "a human
was needed and could not be reached"; "a human was needed and v1 cannot ask
mid-fan-out" is the same family, and it makes the limitation observable
instead of papering over it with a question silently answered by another
model.

**The surprise this creates must be documented, loudly, because it cannot
be validated away:** a wildcard `{"from": "*", "on": "NEED_INFO", "to":
"human"}` edge — the canonical pattern every shipped example uses — does
**not** fire for a branch agent. Branch statuses are never edge-resolved.
Banning the wildcard edge alongside fan-out would kill the pattern, so
instead §6.3 requires a load-time **warning** (not an error) when a config
contains both.

### 4.4 Timeouts

There is no fan-out-level timeout and no new budget key in v1. Each branch
is bounded by the existing 30m `StartToCloseTimeout` + 1m
`HeartbeatTimeout` + `MaximumAttempts: 3` on `RunAgentActivity`, applied
per branch, independently and concurrently. A wedged branch surfaces as
tier 1 once that policy gives up. The whole fan-out is therefore bounded by
`max(branch durations) + the join`.

The honest cost of drain-never-cancel: a branch that fails in 10 seconds
still waits out a sibling's full 30-minute CLI call before the run ends.

### 4.5 Cost budget

The gate at the top of `loop()` is unchanged and is evaluated once per loop
iteration — i.e. before the fork and again after the join's turn, never
mid-fan-out. Overshoot of `budgets.cost_max_usd` therefore grows from **at
most one agent turn** to **at most N+1 agent turns** for a fan-out of width
N. Every drained branch is accounted, including one whose sibling already
failed. Document this in the cost-accounting section of
`docs/architecture.md`; do not add a mid-fan-out gate (that would need the
cancellation story v1 deliberately does not have).

**Amendment (post-implementation review).** "Once per loop iteration" leaves
the join turn ungated: the fold happens inside `runFanout`, and the block in
§3.1 `continue`s straight into the join's `runAgentWithRetries`. The gate is
therefore evaluated **once more after the barrier**, before `agent = edge.To`,
on the branches' folded cost. This is not the forbidden mid-fan-out gate — all
N branches have already drained, so no cancellation is involved — and it brings
the overshoot down from N+1 turns to N.

---

## 5. Worktree semantics

**Fork base.** `forkBase := r.lastBranch` is captured **once**, before the
first branch's `PrepareWorktree`. Every branch is prepared with
`BaseRef: forkBase`. This replaces recency chaining with a genuine common-base
fork for the duration of the fan-out — a star, not a chain. Chaining branch
*i* off branch *i-1* (today's rule) would serialise the very thing being
parallelised and make branch order semantically load-bearing.

**Sequential prepare.** The N `PrepareWorktree` activities run one at a
time, in declared order, in the parent coroutine, before any
`workflow.Go`. `internal/worktree.Prepare` holds no in-process lock and its
safety under concurrent same-repo `git worktree add` / `git worktree list
--porcelain` is unverified. Serialising costs N sub-second git calls and
removes the entire git-concurrency question from v1; the concurrency that
matters — the 30-minute CLI call — is fully preserved. Each branch's
resolved `Path` is passed into its coroutine as plain data; coroutines run
only `RunAgent` / `ValidateOutput` / `PublishArtifact`.

**`lastBranch` during the fan-out: unchanged.** Branch preparations
deliberately do not write `r.lastBranch` (this is why `prepareWorktree`
does not touch it). `r.lastBranch` stays `forkBase` throughout.

**The join's base: also `forkBase`**, not any branch. This is automatic —
the join runs through the ordinary sequential path, which prepares from
`r.lastBranch`, which is still `forkBase`. The join's HEAD is therefore the
fork point, which is exactly what makes `git diff HEAD..tbot/<short>/linter`
a clean per-branch delta from the join's own worktree.

**`lastBranch` after the join** is the join agent's branch, set by the
ordinary path (`r.lastBranch = prep.Branch`). Recency chaining resumes from
there. The full chain for the worked example is:

```
HEAD -> tbot/<short>/coder
          |-> tbot/<short>/linter    (forked from coder; chaining dead-end)
          |-> tbot/<short>/tester    (forked from coder; chaining dead-end)
          '-> tbot/<short>/reviewer  (forked from coder) -> ...
```

A loop back to `coder` then fast-forwards `tbot/<short>/coder` onto the
reviewer's branch via `Prepare`'s reuse path, exactly as today.

**The engine never merges.** `Prepare`'s reuse path is `git merge --ff-only`
and a diverged base is a hard error, so N branches cannot be fast-forwarded
into one. The join forks from the common base and is handed the N branch
**names** via `BranchResult.Branch`; if the branches' work must be
combined, the **join agent** does it inside its own worktree
(`git merge tbot/<short>/linter`, `git cherry-pick`, whatever its prompt
says). The engine offers refs, not integration policy.

**Consequence, stated plainly in the docs:** branch *commits* never reach
the join's worktree automatically. The join sees the source agent's code
plus every branch's **artifacts** (reports and diffs, already published out
of the disposable worktree by each branch's own `PublishArtifact`) plus
every branch's **branch name**. v1 therefore serves the idiom authors
actually reach for — lint / test / scan, i.e. *inspection producing
reports* — and does not serve parallel code generation. This is not
statically detectable, so it is documented, not validated.

**A branch agent that commits will break on its second visit.** On a second
fan-out round `Prepare`'s reuse path fast-forwards the branch onto the new
`forkBase`; a branch agent that committed work in round one has diverged,
and `--ff-only` is a hard error, failing the run at tier 0. That is
correct-by-design — never lose an agent's commits silently — but it means
"branch agents should be read-mostly inspectors" is a real constraint, not
a style preference. Say so in the docs and keep the shipped example's
branch prompts inspection-shaped.

**Amendment (post-implementation review).** That constraint is not survivable:
the worked example in §2.3 loops back through the join into the source, which
fans out again, so with a real harness a committing branch agent kills the
whole second round at tier 0 and discards the work every other agent did in it.
`--ff-only` is simply the wrong primitive for a fork — nothing ever merges a
branch's commits and the join forks from the base the branch did, so "prepare
me again from this base" means "be exactly this base". Branch prepares
therefore pass a new `ResetToBase` flag (`activities.PrepareWorktreeInput` →
`worktree.PrepareRequest`; additive, replay-safe, false everywhere else), and
`Prepare`'s reuse path runs `git reset --hard <BaseRef>` for them. The
sequential chain path is untouched and keeps the never-discard-commits
guarantee; the engine still never merges. The residual loss — a branch's
round-1 commits — is documented in `docs/architecture.md`, and the branch's
reportable output (published artifacts, plus the branch name in
`State.Branches`, which keeps only the latest round anyway) is produced per
round.

**Branches after the run.** Cleanup's rule is unchanged: `CleanupWorktrees`
removes worktree directories and **keeps branches**. A fan-out run leaves
N+1 branches per round instead of 1 per turn
(`tbot/x/coder`, `tbot/x/linter`, `tbot/x/tester`, `tbot/x/reviewer`). The
single existing `CleanupWorktrees` call already globs the whole
`.tbot/worktrees/<short-run-id>` directory, so **no change to
`internal/worktree` is required at all.** Branch names reach the caller
through `BranchResult.Branch` in `State.Branches` and
`RunResult.Branches`, so a branch's work is discoverable after its worktree
directory is gone.

---

## 6. State, RunResult and validation

### 6.1 Type and state changes

All additive. **No `json` tags anywhere** — `State` and `RunResult` marshal
with Go-cased keys on purpose, and adding tags would change the payload
encoding of already-recorded histories. Old histories decode every new
field as its zero value.

**One** new type, in `internal/activities` (which already imports
`config`), reused verbatim in `PromptParams`, `State` and `RunResult` — do
not mint a second near-identical type for the workflow side:

```go
// BranchResult is one fan-out branch's outcome. Status/Message/Artifacts
// come from the branch's validated envelope; Error is non-empty instead
// when the branch failed at the activity or validation level, in which
// case the join never ran.
type BranchResult struct {
	Agent     string
	Status    string
	Message   string
	Branch    string // git branch holding this branch's work; "" when worktrees are off
	Artifacts []config.ArtifactRef // already rewritten by PublishArtifact
	Error     string
}
```

`internal/activities/run_agent.go` — `PromptParams` gains `Branches
[]BranchResult` (see §3.5).

`internal/workflow/state.go` — `State` gains two fields:

```go
// ActiveAgents lists the branch agents running concurrently right now, in
// the fan-out edge's declared order. Empty except while a fan-out's
// branches are in flight, which is always for a config that uses none.
ActiveAgents []string

// Branches records the most recently completed fan-out's per-branch
// outcomes, in declared order. A later fan-out replaces it wholesale.
// Empty until one completes.
Branches []activities.BranchResult
```

**`CurrentAgent` stays at the fan-out's source agent** for the whole
parallel phase. It is not blanked and not set to a branch. Rationale: it
mirrors the existing asymmetry where the human-pause path leaves
`CurrentAgent` at the parked agent; it never goes empty, so a UI that
predates fan-out never sees an idle-looking run; and picking one branch out
of N would be an arbitrary answer where `ActiveAgents` is the honest one.

`snapshot()` must copy both new slices explicitly (`append([]string(nil),
...)`, `append([]activities.BranchResult(nil), ...)`), and must copy each
`Branches[i].Artifacts` slice too. `cp := *s` aliases slice backing arrays,
and a query racing the fold loop must not observe a half-written
`Branches` — the same hazard the two existing map copies already guard
against.

**`AgentState`: no change.** A branch agent is an ordinary key in
`State.Agents`, so `LastStatus` / `Invocations` / `ValidationRetries` /
`SessionID` already work per branch with zero new code, including session
resume on a second fan-out round.

`internal/workflow/run.go` — `RunResult` gains one field:

```go
// Branches mirrors State.Branches for the run's most recent fan-out, so a
// closed run's per-branch outcomes survive: the UI reads State only for
// running workflows and RunResult only for closed ones. Empty for runs
// that traversed no fan-out edge.
Branches []activities.BranchResult
```

Assign it at the **single** existing post-loop site in `Run` that already
sets `CostUSD`/`CostKnown` from `state` — one line, covering all four
terminal outcomes, and it cannot drift as returns are added:

```go
result.Branches = state.Branches
```

**`RunResult.Artifacts` keeps its meaning exactly**: the terminal
envelope's artifacts, never a merge of branch artifacts. Branch artifacts
are reachable through `Branches[i].Artifacts`.

**Deliberately not added:** no per-branch `Phase`, no per-branch
`WaitingSignal`, no per-branch loop counter, no `BranchStates` map. The
scope cuts in §7 make every one of them unreachable.

### 6.2 Layer-1 validation (`schemas/workflow-config.schema.json`)

Add one property to `edges.items.properties`; keep
`additionalProperties: false` intact and keep `to` in `required`:

```json
"fanout": {
  "type": "array",
  "minItems": 2,
  "maxItems": 8,
  "uniqueItems": true,
  "items": { "type": "string", "minLength": 1 }
}
```

`minItems: 2` — a width-1 fan-out is a plain edge written confusingly; one
way to say one thing. `maxItems: 8` — a deliberately arbitrary blast-radius
guard: each branch is a real CLI process holding a worker activity slot for
up to 30 minutes.

### 6.3 Layer-2 validation (`internal/config/validate.go`)

Each rule below needs a test on **both** sides (passing and failing), in
the existing table-driven style of `validate_test.go`. Collect the set of
all agents named in any edge's `Fanout` **first**, then apply the rules.

Rules that apply to a fan-out edge (`len(edge.Fanout) > 0`):

1. `edge[%d]: fanout: undefined agent %q` — every member must be a defined
   agent. Mirrors the existing `from`/`to` existence checks.
2. `edge[%d]: fanout: must not contain "human"` — rejected explicitly
   rather than falling through rule 1's message.
3. `edge[%d]: fanout: duplicate agent %q` — layer 1's `uniqueItems`
   already catches this for a JSON config; layer 2 repeats it so a
   struct-literal `Config` built in Go, which never sees layer 1, is
   caught too.
4. `edge[%d]: fanout: must have at least 2 agents, got %d` — likewise a
   layer-2 repeat of `minItems`.
5. `edge[%d]: fanout: must not contain the join target %q` — no self-join.
6. `edge[%d]: fanout: must not contain the from agent %q` — no self-fork.
7. `edge[%d]: fanout edges must not have to: "human"` — the join must be a
   real agent; a fan-out that immediately parks has no defined join
   envelope.
8. `edge[%d]: fanout edges must not set loop` — loop-budget accounting
   across a fan-out is a real design question with no v1 answer; refuse it
   at load time rather than guess. `r.loopsTaken` stays one global scalar
   with one writer.
9. `edge[%d]: fanout edges must not set signal` — a signal edge parks, and
   parking N-wide is exactly the hard case v1 forbids. `State.WaitingSignal`
   stays a scalar.

   (`wait` **is** legal on a fan-out edge; it sleeps once before the fork.)

Rules that apply to a **branch agent** B (any agent named in any `Fanout`):

10. **The leaf rule — the load-bearing one.**
    `edge[%d]: fanout: branch agent %q must not be the %s of an edge`
    (with `%s` one of `from` / `to`), plus
    `fanout: branch agent %q must not be the start agent`. Concretely: B is
    not `c.Start`; no edge has `To == B`; no edge with a non-wildcard
    `From` has `From == B`. A wildcard `From == "*"` is exempt.

    This single rule statically forbids nested fan-out, loop edges inside a
    branch, human pause inside a branch, signal pause inside a branch, and
    a branch reachable by two paths. Because of it, `resolveEdge` is never
    consulted for a branch agent and **no runtime check is needed
    anywhere**. It also makes "a branch's status is data, not routing"
    visible in the config: you cannot write an edge from `linter`, so you
    cannot believe one would fire.

11. `edge[%d]: fanout: agent %q also fans out from edge[%d]` — an agent may
    appear in **at most one** `fanout` list in the whole config. The
    concrete reason, not tidiness: the branch identity
    `tbot/<short-run-id>/<agent>` would otherwise be reused under two
    different fork bases, and `Prepare`'s `--ff-only` reuse path would hard
    error on the divergence.

Changes to the existing reachability checks:

12. `reachableAgents` must enqueue every `edge.Fanout` member in addition
    to `edge.To`, or every fan-out config trips the existing "unreachable
    agents" error. One extra inner loop.
13. `terminalReachable` must **skip** branch agents. Their statuses are
    never edge-resolved, so a leaf branch agent with no outgoing edges
    would otherwise satisfy "a terminal state is reachable" while
    terminating nothing, letting an otherwise-closed cycle validate. This
    is a correctness fix the leaf rule makes mandatory, not an
    optimisation.

Warning, not an error:

14. When a config contains **both** at least one fan-out edge and a
    wildcard `{"from": "*", "on": "NEED_INFO", "to": "human"}` edge, `Load`
    logs a warning (stderr via `log`, not an aggregated `Validate` error)
    saying the wildcard human edge does not govern fan-out branch agents
    and that a branch's `NEED_INFO` escalates the run instead. It must not
    fail the load: the worked example itself has both, and that combination
    is correct — it is just easy to misread. `Validate()`'s signature does
    not change; put the warning in `Load`.

### 6.4 UI (`internal/ui`)

Digestion stays server-side. `graph.go`'s `graphEdge` gains two booleans:

```go
Fanout bool `json:"fanout,omitempty"` // fork leg: source -> branch agent
Join   bool `json:"join,omitempty"`   // join leg: branch agent -> join agent
```

`buildGraph`: for an edge with `len(e.Fanout) > 0`, emit **no** direct
`From -> To` edge; instead, for each member `m` in declared order emit its
fork leg then its join leg:

```go
{From: e.From, On: e.On, To: m,      Fanout: true}
{From: m,      On: "",   To: e.To,   Join:   true}
```

The existing longest-path column layout then places `coder` / branches /
`reviewer` in columns 0 / 1 / 2 with no algorithm change. `index.html`
tints every agent in `ActiveAgents`, falling back to `CurrentAgent` when
`ActiveAgents` is empty, and renders `Branches` (from `State` for running
runs, from `RunResult` for closed ones) as a small table of agent / status
/ branch / message.

---

## 7. Scope cuts — v1 forbids

Every item here is either rejected at load time by §6.3 or is a documented
runtime limitation. Nothing in this list is a runtime check.

- **v1 forbids nested fan-out.** A branch agent cannot itself fan out
  (leaf rule).
- **v1 forbids a loop edge inside a branch**, and forbids `loop: true` on a
  fan-out edge itself. A loop-back *into* the fan-out source (the worked
  example's `reviewer BUG_DETECTED -> coder`) is an ordinary edge and is
  legal.
- **v1 forbids a human pause inside a branch.** A branch's `NEED_INFO`
  escalates the run (§4.3).
- **v1 forbids a signal pause inside a branch**, and forbids `signal` on a
  fan-out edge.
- **v1 forbids `to: "human"` on a fan-out edge.**
- **v1 forbids an agent being both a branch and a sequential node**, and
  forbids the same agent appearing in two `fanout` lists.
- **v1 forbids width < 2 and width > 8.**
- **v1 does not cancel siblings.** Drain always (§4).
- **v1 does not merge branch commits.** The engine hands the join branch
  names and artifacts; integration is the join agent's own work (§5).
- **v1 adds no new budget key.** No fan-out timeout, no per-branch cost cap.
- **v1 keeps `RunResult.Artifacts` meaning what it means today** — the
  terminal envelope's artifacts. Branch artifacts live in
  `Branches[i].Artifacts`.
- **v1 keeps only the most recent fan-out** in `State.Branches` /
  `RunResult.Branches`. A config that fans out twice keeps only the last
  round. Deliberate: the alternative is unbounded growth in a query
  payload.
- **v1 bounds nothing at the fleet level.** `maxItems: 8` bounds one edge;
  two concurrent runs each fanning out 8-wide can starve a
  default-configured worker, and the workflow will simply appear to hang.

Explicitly kept open for v2, and worth naming so nobody re-litigates them
now: parking the whole fan-out on a branch's `NEED_INFO` and routing the
answer back to the asking branch; an opt-in `"on_branch_failure": "join"`
edge key letting the join decide even when a branch returned `FAILED`; a
`MergeBranches` activity with a conflict story; worker-side concurrency
limits.

---

## 8. Not covered / unverified

**This feature is UNVERIFIED LIVE.** Until a dogfood run exercises a real
fan-out against a real harness and a real repository, `README.md` and
`docs/architecture.md` must describe it as **spec-implemented but
unverified**, in exactly those words, and list it under "Known gaps"
alongside session resume. Unit tests against the mock harness and Temporal's
`testsuite` do **not** promote any of it to verified.

Specifically unverified:

- Concurrent CLI processes against sibling worktrees of one repository.
  Neither `claude-code` nor `cursor` has ever been run concurrently by tbot,
  and both run fully unattended
  (`--dangerously-skip-permissions` / `--trust --force`).
- The star-fork git model under a real repository, and the join agent
  reading sibling branches with plain `git` from its own worktree.
- Concurrent filesystem writes in the artifacts directory. Git is
  serialised, but N `RunAgent` and N `PublishArtifact` activities write
  under `<ArtifactsDir>/<RunID>/` at once. Paths are
  `<agent>-<invocation>.*` so content collisions are impossible, but
  concurrent `os.MkdirAll` on the shared run directory is untested.
- Worker capacity under a wide fan-out.

Known behaviours that are *by design* but will surprise someone, and must
appear in the docs rather than be discovered:

- A wildcard `NEED_INFO -> human` edge does not fire for a branch agent
  (§4.3); the run escalates instead.
- A branch that fails in seconds still waits out its siblings (§4).
- `budgets.cost_max_usd` can overshoot by N+1 agent turns (§4.5).
- `terminalReachable` is not weakened by fan-out only because §6.3 rule 13
  makes it skip branch agents; without that fix it would be trivially
  satisfiable for any config containing a fan-out.
- A branch agent that *commits* loses those commits when the same fan-out
  edge is traversed again — see §5's amendment; as originally specified it
  hard-errored at tier 0 instead, killing the whole round.
- A join agent whose prompt template ignores `.Branches` silently ignores
  every branch. `Feedback` is populated with the deterministic fold so the
  default path still carries the content, but nothing validates that a join
  template mentions its branches.

---

## 9. Milestones

### Milestone A — config vocabulary and validation

Implement §2.1, §6.2 and §6.3 (rules 1–14). Add `examples/fanout.json`
exactly as in §2.3. Do **not** touch `internal/workflow`.

Acceptance criteria:

- `go test ./...` passes.
- New table-driven cases in `internal/config/validate_test.go` cover every
  rule in §6.3, both the passing and the failing side.
- `examples/fanout.json` loads and validates.
- `examples/critic-loop.json` and every other file in `examples/` loads
  unchanged, and `git diff` shows no change to them.
- `internal/workflow` is untouched.

### Milestone B — prerequisite refactor (no behavior change)

Implement §3.2 (a), (b) and (c) only. Add **no** new behavior and **no**
new feature tests.

Acceptance criteria:

- `go test ./...` passes with the existing suite unchanged — in particular
  `TestRun_WorktreeWiring`, `TestRun_WorktreePreparedOncePerAgentTurn`,
  `TestRun_LoopBackBaseRefFollowsMostRecentlyPrepared`,
  `TestRun_GetStateReportsCostMidRun` and the session tests.
- **Verify the coroutine-context assumption before anything else**: add one
  test that runs a trivial `workflow.Go` coroutine which executes an
  activity on a context derived from the coroutine's own ctx, capture the
  history, and assert `worker.WorkflowReplayer.ReplayWorkflowHistory`
  succeeds against SDK v1.47. If this fails, stop and report — the
  `workflow.WaitGroup` sketch in §3.3 depends on it, and the fallback is a
  `workflow.NewFuture` per branch settled from inside its coroutine with
  the result travelling in `slots[i]`.
- No `time.Now()`, no bare `go`, no I/O added to `internal/workflow`.

### Milestone C — interpreter support for fan-out edges

Requires B merged. Implement §3.1, §3.3, §3.5, §3.6, §4 and §6.1.

Acceptance criteria (tests in `internal/workflow`, in `run_test.go`'s
existing `testsuite` style — failing test first, in every case):

- `go test ./...` passes.
- A fan-out edge runs both branches and then the join, and the join's
  `PromptParams.Branches` is in **declared** order with `Feedback` equal to
  the §3.5 fold.
- **Declared order beats completion order**: with the mock scripted so
  branch[1] finishes before branch[0], `Branches`, the `Feedback` fold and
  `FinalAgent` are all unchanged.
- All branch worktrees are prepared with the **same** `BaseRef`, before any
  `RunAgent`, and the join's `PrepareWorktree` carries that same `BaseRef`;
  after the join, `lastBranch` is the join's branch.
- One test per failure tier 0–3 in §4, each additionally asserting that
  **every** sibling's `RunAgent` was called (draining) and that
  `RunResult.Branches` records all N.
- Costs fold in declared order and `TestRun_GetStateReportsCostMidRun`
  still passes.
- `GetState` during a fan-out reports `ActiveAgents` in declared order and
  `CurrentAgent` still equal to the fan-out source.
- **Session-resume regression test**: loop back into a join agent after a
  fan-out and assert the resumed turn's `followupMessage`-built prompt
  still contains the branch fold (this is what proves the dual-write in
  §3.5 works and that `followupMessage` needs no change).
- A replay test: run a fan-out under the test environment and assert
  `ReplayWorkflowHistory` succeeds.
- Every pre-existing test in `run_test.go` passes unchanged.
- No `time.Now()`, no bare `go`, no I/O, no map-iteration-order-dependent
  decision added to `internal/workflow`.

### Milestone D — examples, UI and docs

Requires C merged.

**`examples/fanout.mock.json`** — a mock script in the style of
`examples/critic-loop.mock.json`, driving one full fan-out / join cycle
plus a loop-back so the second round exercises session resume on the join:

```json
{
  "coder": [
    { "envelope": { "status": "COMPLETED", "message": "Implemented fizzbuzz in main.go" } },
    { "envelope": { "status": "COMPLETED", "message": "Fixed the multiples-of-15 case" } }
  ],
  "linter": [
    { "envelope": { "status": "TESTED", "message": "gofmt and go vet are clean" } },
    { "envelope": { "status": "TESTED", "message": "still clean after the fix" } }
  ],
  "tester": [
    { "envelope": { "status": "BUG_DETECTED", "message": "fizzbuzz(15) returned \"Fizz\", expected \"FizzBuzz\"" }, "delay_ms": 4000 },
    { "envelope": { "status": "TESTED", "message": "All 12 cases pass" } }
  ],
  "reviewer": [
    { "envelope": { "status": "BUG_DETECTED", "message": "linter is clean but the tester found a real defect; fix the multiples-of-15 case" } },
    { "envelope": { "status": "TESTED", "message": "both branches clean, approving" } }
  ]
}
```

The `delay_ms: 4000` on the tester's first step is not decoration: it makes
the linter finish first while the tester is still running, so a run of this
script that still reports `Branches` as `[linter, tester]` is a live
demonstration of declared-order-beats-completion-order. Note also that the
tester's first-round `BUG_DETECTED` is neither `FAILED` nor `NEED_INFO`, so
it reaches the join as data — the tier-4 path.

Trace: `coder`#0 COMPLETED → fork {`linter`#0 TESTED, `tester`#0
BUG_DETECTED} → join `reviewer`#0 BUG_DETECTED → loop edge → `coder`#1
COMPLETED → fork {`linter`#1, `tester`#1 both TESTED} → join `reviewer`#1
TESTED → no edge from `reviewer` on TESTED → terminal `COMPLETED`. One loop
of `critic_loop_max: 5` consumed.

Also add **`examples/prompts/linter.md`** and
**`examples/prompts/reviewer.md`** (do not modify `coder.md` or
`tester.md`; the `tester` branch reuses `tester.md` as-is). `linter.md`
follows `tester.md`'s shape — `{{.Task}}`, the envelope contract,
`{{if .Feedback}}`, `{{if .ValidationError}}`, `{{if .HumanAnswer}}` —
worded for a read-only lint pass. `reviewer.md` is the only template that
consumes the new field:

```
{{range .Branches}}
### {{.Agent}} — {{.Status}}{{if .Branch}} (branch `{{.Branch}}`){{end}}

{{.Message}}
{{end}}
```

with a line telling the reviewer it may inspect a branch with
`git diff HEAD..<branch>` from its own worktree.

Then implement §6.4 (UI) and update the docs:

- `docs/architecture.md`: a fan-out section covering §3–§5, the star-fork
  diagram, the amendment to the "`lastBranch` tracks recency, not graph
  structure" caveat (it is graph-correct across a fan-out and recency-based
  everywhere else), the N+1-turn cost overshoot in the cost-accounting
  section, and a "Known gaps" entry using the words **spec-implemented but
  unverified** / **UNVERIFIED LIVE**.
- `README.md`: mention fan-out edges and the new example, under the same
  verified/unverified distinction the rest of the file keeps.
- `Makefile`: a way to run the new example with the mock harness, mirroring
  the existing `worker-mock MOCK_SCRIPT=...` pattern.

Acceptance criteria:

- `go test ./...` passes.
- `examples/fanout.json` runs end to end against `examples/fanout.mock.json`
  and reaches `COMPLETED`, with `RunResult.Branches` reporting
  `[linter, tester]` in that order for the final round.
- `internal/ui` tests (if any) pass, and `buildGraph` has a test asserting
  the 2N fork/join legs in declared order and no direct source→join edge.
- The docs contain the literal phrase **UNVERIFIED LIVE** for this feature
  and do not claim any part of it is live-verified.
