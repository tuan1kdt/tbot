# tbot architecture

tbot interprets a declarative JSON config as a state machine, and drives it
forward by invoking AI coding agent CLIs as durable Temporal workflow
activities. This document explains how the pieces fit together, the decisions
behind the non-obvious parts, and where the honest gaps are. It assumes you've
read the README's quickstart.

## Layers

Strict one-way import layering — nothing flows the other way:

```mermaid
flowchart TD
    cmd["cmd/worker · cmd/starter · cmd/signal<br/><i>wiring binaries</i>"]
    ui["internal/ui<br/><i>embedded web UI, worker-hosted</i>"]
    wf["internal/workflow<br/><i>state machine interpreter — no I/O</i>"]
    act["internal/activities<br/><i>all side effects live here</i>"]
    hn["internal/harness<br/><i>Harness interface + RunProcess</i>"]
    ad["harness adapters<br/>claudecode · cursor · codex · mock"]
    ex["internal/extract<br/><i>envelope unwrapping, stdlib-only</i>"]
    wt["internal/worktree<br/><i>git worktrees & branches</i>"]
    cfg["internal/config<br/><i>Config · Agent · Edge · Budgets · Envelope</i>"]

    cmd --> ui
    cmd --> wf
    cmd --> ad
    ui --> wf
    ui --> act
    wf --> act
    act --> hn
    act --> ex
    act --> wt
    ad --> hn
    wf --> cfg
    act --> cfg
    hn --> cfg
```

- **`internal/config`** — the vocabulary every layer speaks, so it sits at the
  bottom and imports nothing internal. Validates a config in two passes:
  layer-1 JSON Schema (syntactic shape), then layer-2 semantic checks in
  `Validate()` (edges reference real agents, `start` is reachable, every
  reachable agent terminates, `need_info_timeout` is a valid positive
  duration, `cost_max_usd` is not negative). Optional keys express "disabled"
  by being absent: `cost_max_usd` has `exclusiveMinimum: 0` in layer 1, so a
  config that writes the key must give it a positive value, and an agent's
  optional `model` has `minLength: 1` for the same reason — absent means "let
  the CLI choose", `""` is a mistake. `model` is validated for *shape* only,
  never against a list of model names: those names are the CLIs' vocabulary
  and change without tbot changing (see "Per-agent model").
- **`internal/workflow`** — `Run` decides which agent runs next and what to
  feed it. It performs **no I/O of its own**: every side effect is an activity
  invoked by name via the string constants `internal/activities` exports
  (`RunAgentActivity`, `ValidateOutputActivity`, `PrepareWorktreeActivity`,
  `CleanupWorktreesActivity`, `PublishArtifactActivity`). Workflow code never
  holds an `*Activities` value — that's what keeps it free of the harness
  registry and filesystem paths, and what lets Temporal replay history
  deterministically (see "Determinism rules").
- **`internal/activities`** — invokes harnesses, writes raw output, validates
  and extracts envelopes, manages worktrees, copies artifacts. Its
  `Activities` struct bundles what activities need across calls: a
  `harness.Registry` and the artifacts dir root. `RunAgent` additionally
  opens the per-invocation stream sink and digests the newest stream line
  into the activity's heartbeat details (see "Live agent output").
- **`internal/harness`** — the `Harness` interface (`Name`, `Run`) plus
  `RunProcess`, which runs a CLI in its own process group so a timeout or
  cancellation kills the whole subtree. `RunRequest.Stream` and
  `ProcessSpec.Stream` are an optional `io.Writer` that receives the child's
  stdout incrementally, *in addition to* the complete string `Run` returns:
  `RunProcess` sets `cmd.Stdout = io.MultiWriter(&stdout, &nonFatalWriter{…})`
  when a sink is set, and a nil sink leaves the return value byte-identical.
  The base package cannot import the
  adapter subpackages (import cycle), so the canonical "register the
  always-on trio" call lives in `internal/harness/defaultset` — shared by
  `cmd/worker`'s startup and by `defaultset`'s own `KnownHarnesses` coverage
  test, so the two can't drift. Mock registration stays in `cmd/worker`,
  conditioned on `$TBOT_MOCK_SCRIPT` (worker-startup policy, not canonical
  construction).
- **`internal/extract`** — unwraps whatever shape a CLI's stdout came in
  (bare JSON, markdown-fenced, or a wrapper object with the envelope buried in
  a string field) down to the envelope object, and reads the wrapper-level
  telemetry that sits *outside* the envelope: `SessionID` and `CostUSD` (see
  "Cost accounting"). It accepts **two** stdout shapes and picks between them
  itself: one JSON object (compact or pretty), or NDJSON — one self-contained
  object per line — in which case all three entry points read the **last**
  line whose top-level `"type"` is `"result"`. When no line qualifies the
  behaviour is byte-for-byte what it was before NDJSON existed, and every
  entry point stays total over arbitrary bytes (a malformed stream yields an
  error or a "not reported" zero, never a panic). No dependencies beyond the
  stdlib; deliberately separate from `activities` so it stays reusable and
  unit-testable in isolation.
- **`internal/ui`** — imports `internal/activities` for one type,
  `AgentHeartbeat`, which it decodes out of `DescribeWorkflowExecution`'s
  `PendingActivities[].HeartbeatDetails`. The edge is one-way and acyclic:
  `activities` never imports `ui`.

## The state machine

A `Run` starts at `Config.Start`; each turn invokes the agent, validates its
response, and routes on the emitted status:

```mermaid
flowchart TD
    S([Config.Start]) --> PREP["PrepareWorktree<br/>(when RepoPath set)"]
    PREP --> RUN[RunAgent]
    RUN --> VAL{ValidateOutput}
    VAL -- "invalid, retries left" --> RETRY["re-invoke same agent with<br/>PromptParams.ValidationError"]
    RETRY --> RUN
    VAL -- "invalid, validation_retry_max hit" --> FAILED([FAILED])
    VAL -- valid --> PUB[PublishArtifact]
    PUB --> EDGE{"resolve edge<br/>(agent, status)"}
    EDGE -- "no edge matches" --> TERM{status == FAILED?}
    TERM -- yes --> FAILED
    TERM -- no --> DONE([COMPLETED])
    EDGE -- "loop edge, critic_loop_max exhausted" --> BUD([BUDGET_EXHAUSTED])
    EDGE -- "accounted cost ≥ cost_max_usd" --> BUD
    EDGE -- "To == next agent" --> PREP
    EDGE -- "To == #quot;human#quot;" --> HUMAN[park: phase = waiting_human]
    HUMAN -- "human-answer signal wins" --> ANSWER["re-invoke pausing agent with<br/>PromptParams.HumanAnswer"]
    ANSWER --> RUN
    HUMAN -- "need_info_timeout wins" --> ESC([ESCALATED])
```

**Edge resolution** (`internal/workflow/edges.go`) is a two-tier lookup: an
exact `(agent, status)` match always beats a wildcard `("*", status)` match.
Layer-2 validation guarantees no two edges share a `(From, On)` pair, so
there's never a tie within a tier, and no wildcard can shadow a status an
agent explicitly handles. No matching edge means the status is terminal.

**The five statuses** (`config.KnownStatuses`) — `COMPLETED`, `FAILED`,
`NEED_INFO`, `TESTED`, `BUG_DETECTED` — are agent-facing vocabulary, not
run-outcome vocabulary: a config may route any of them anywhere (including
back to the same agent via a `loop: true` edge) or leave one edge-less,
making it terminal for that agent.

**The four outcomes** are `COMPLETED`, `FAILED`, `BUDGET_EXHAUSTED`, and
`ESCALATED`, produced exactly as the diagram shows. There are still exactly
four — adding a cost budget deliberately reused `BUDGET_EXHAUSTED` rather
than minting a fifth, so the UI's status colour map and every existing
consumer kept working — but `BUDGET_EXHAUSTED` now has **two causes**, told
apart by `RunResult.Message`:

| Cause | `Message` | `Artifacts` |
|---|---|---|
| `critic_loop_max` exhausted on a `loop: true` edge | empty | dropped |
| accounted USD reached `budgets.cost_max_usd` | `cost budget exhausted: $… accounted >= budgets.cost_max_usd $…` | the last envelope's, carried through |

Either way the result carries whatever status the last turn emitted. The
inconsistency between the two rows is known and deliberate: the loop path was
left byte-identical because existing tests pin its behaviour down, while the
cost path keeps the artifacts of work that was already paid for.

**Both budget checks run only when an edge matched.** They sit after
`resolveEdge`, past the terminal-status return — a turn whose status is
terminal has no *next* turn to stop, and gating before that point would
relabel a run that had naturally finished as `BUDGET_EXHAUSTED` and throw
away its artifacts. For the cost budget this also means enforcement is
inherently post-hoc; see "Cost accounting".

**The human pause** is special-cased in the interpreter, not resolved like a
normal transition — a Temporal timer races the signal channel via
`workflow.Selector`:

```mermaid
sequenceDiagram
    participant A as agent
    participant W as workflow
    participant H as human (cmd/signal)
    A->>W: envelope status (e.g. NEED_INFO)
    W->>W: edge routes to "human" → phase = waiting_human
    par timer vs signal
        W->>W: start timer: need_info_timeout
    and
        H-->>W: human-answer signal
    end
    alt signal first
        W->>A: fresh CLI invocation, answer in PromptParams.HumanAnswer
    else timeout first
        W->>W: run ends ESCALATED
    end
```

The re-invoked agent is always the one that emitted the pausing status (never
the wildcard edge's literal `"*"` `From`). It is re-invoked as a fresh CLI
*process* either way, but what that process does with the answer depends on
whether the harness reports sessions (see "Per-agent sessions" below): for
session-reporting harnesses the process resumes the agent's existing CLI
session (`--resume <session_id>`) and receives the answer as a short
follow-up message, with the prompt template skipped — this is
UNVERIFIED LIVE for the two real harnesses, exercised only via the mock
harness so far. For session-less harnesses there is no session to resume, so
the old behavior holds: a fresh prompt render with the answer injected via
`PromptParams.HumanAnswer`.

## Fan-out and join edges

**Status: spec-implemented, UNVERIFIED LIVE.** See "Known gaps" before
trusting anything below against a real harness. `config.Edge` gained one
additive field, `Fanout []string`; `To` stays the required join agent, so a
fan-out with no join is syntactically inexpressible and `config.Validate`'s
duplicate-`(from, on)` rejection never had to be relaxed. `examples/fanout.json`
is the worked example:

```json
{ "from": "coder",    "on": "COMPLETED",    "fanout": ["linter", "tester"], "to": "reviewer" }
{ "from": "reviewer", "on": "BUG_DETECTED", "to": "coder", "loop": true }
```

```mermaid
flowchart TD
    C[coder: COMPLETED] --> L[linter — one turn]
    C --> T[tester — one turn]
    L --> B{{barrier: drain all,<br/>never cancel}}
    T --> B
    B --> R["reviewer (join)<br/>PromptParams.Branches = [linter, tester]<br/>(declared order, not completion order)"]
```

**Runtime shape.** `runner.loop()` recognizes `len(edge.Fanout) > 0` as a
distinct block, checked before the `edge.To == "human"` block: it prepares
every branch's worktree sequentially (see "worktree fork model" below), then
runs every branch agent for exactly one turn each on its own Temporal
coroutine (`workflow.Go`), and blocks on a `workflow.WaitGroup` until all `N`
have finished — the same replay-safe coroutine mechanism the determinism
rules already sanction for the human-answer/timeout race (see "Determinism
rules"). Nothing about *which* branch finishes first ever reaches a
decision: results live in a slice indexed by declared position, never a map,
and every fold (cost, the join's `Branches`, the severity ladder below) walks
that slice in **config-declared order**. A fan-out-free edge creates zero
coroutines and produces a byte-identical history to today's.

**One new type**, `activities.BranchResult` (`Agent`, `Status`, `Message`,
`Branch`, `Artifacts`, `Error`), is reused verbatim in three places: as
`PromptParams.Branches` (what the join reads), as `State.Branches` (what
`GetState` reports for the run's most recently completed fan-out — a second
fan-out replaces it wholesale, it does not accumulate), and as
`RunResult.Branches` (the same, surviving run closure). `State` also gains
`ActiveAgents`, the branch agents currently in flight in declared order;
`CurrentAgent` deliberately stays pinned to the fan-out's *source* agent for
the whole parallel phase (mirroring the existing human-pause asymmetry)
rather than naming one branch arbitrarily or going empty.

**The `Feedback`/`Branches` dual-write.** The join's `PromptParams` carry
both `Branches` (structured, for a template that iterates it, like
`examples/prompts/reviewer.md`'s `{{range .Branches}}`) and `Feedback` — a
plain-text fold of the same slice, `"[agent] status: message"` per branch
joined by blank lines. This is deliberate, not redundant: every prompt
template written before this feature only knows `{{.Feedback}}`, and
`activities.followupMessage` — the function that builds a session-resume
follow-up message — ignores the template entirely and builds from
`Feedback`/`HumanAnswer`/`SignalPayload`. Setting `Feedback` is what lets a
join agent revisited through a loop-back keep receiving its branches' content
on a resumed turn with no change to `followupMessage`. The flip side, stated
because nothing validates it: a template that renders **both** `{{.Feedback}}`
and `{{range .Branches}}` shows every branch's content twice, under two
headings, on its first (non-resumed) turn.

**Failure matrix.** After the barrier, `N` branch outcomes are reduced by a
fixed severity ladder — never by wall-clock arrival — scanning branches in
declared order within each tier:

| Tier | Condition | Siblings | Join runs? | Outcome |
|---|---|---|---|---|
| 0 | `PrepareWorktree` fails for a branch | not yet started (sequential prep, before any coroutine) | no | `FAILED`, that branch |
| 1 | A branch's activity errors, or its validation retries exhaust | drained | no | `FAILED`, that branch |
| 2 | A branch envelope has `status: "FAILED"` | drained | no | `FAILED`, `fan-out branch %q failed: <message>` |
| 3 | A branch envelope has `status: "NEED_INFO"` | drained | no | `ESCALATED`, `fan-out branch %q needs information and v1 cannot pause inside a branch: <question>` |
| 4 | Every branch produced a valid envelope, neither `FAILED` nor `NEED_INFO` | — | **yes** | decided by the join's own status through ordinary edge resolution |

In tiers 1–3 the join never runs, but `State.Branches`/`RunResult.Branches`
still record all `N` outcomes (siblings' statuses and published artifacts
included) — a failed fan-out is not a black hole. Tier 1 outranks tier 2
because an infrastructure/schema failure is worse-known than a modelled
`FAILED`; tier 2 outranks tier 3 because `FAILED` is more actionable.

**Governing rule: v1 drains, never cancels.** No sibling coroutine is ever
cancelled once started — cancellation would need a per-branch
`workflow.WithCancel`, propagation into `RunProcess`'s process-group kill,
and a cancellation-vs-error distinction the runner does not have, and a
cancelled agent would leave a half-written worktree and a half-finished CLI
session with no cleanup story. The honest cost: a branch that fails in 10
seconds still waits out a sibling's full 30-minute call, since each branch
independently carries the existing 30m `StartToCloseTimeout` + 1m
`HeartbeatTimeout` + `MaximumAttempts: 3` — there is no fan-out-level timeout
and no new budget key in v1. The whole fan-out is bounded by
`max(branch durations) + the join`. See "Cost accounting" for the
`cost_max_usd` consequence of this.

**Why `NEED_INFO` escalates rather than parks.** The human-pause machinery
assumes exactly one parked position (`State.Phase`/`WaitingSignal` are
scalars, one `human-answer` channel, a bare-string payload with no branch
qualifier), so v1 cannot park *inside* a branch without redesigning that
machinery (`cmd/signal` and `internal/ui` together). Given that, a branch's
`NEED_INFO` escalates the whole run rather than silently passing the question
to the join as data to answer with another model. The surprising
consequence, worth repeating because it cannot be validated away: the
wildcard `{"from": "*", "on": "NEED_INFO", "to": "human"}` edge every shipped
example uses does **not** govern a branch agent — branch statuses are never
edge-resolved (see the leaf rule below) — so `Load` logs a warning (not an
error) whenever a config has both a fan-out edge and that wildcard edge.

**What v1 forbids** (rejected by `config.Validate` at load time, not a
runtime check): nested fan-out (a branch agent cannot itself fan out — the
"leaf rule": a branch agent must not be `Config.Start`, the `To` of any edge,
or the non-wildcard `From` of any edge); `loop: true` on a fan-out edge or
inside a branch; `signal` on a fan-out edge or inside a branch; `to: "human"`
on a fan-out edge; `from: "*"` on a fan-out edge, and `to` equal to `from`;
an agent that is both a branch and a sequential node, or
that appears in two `fanout` lists; a fan-out width outside `[2, 8]`. None of
this is enforced at runtime because the leaf rule alone makes `resolveEdge`
statically unreachable for any branch agent. `wait` **is** legal on a
fan-out edge — it sleeps once, before the fork, not per branch. v1 also does
not cancel siblings, does not merge branch commits, adds no fan-out budget
key, and bounds nothing at the worker-fleet level: two concurrent 8-wide
fan-outs can starve a default-configured worker.

**Why `from: "*"` and `to == from` are refused.** Traversing a fan-out edge
consumes no budget — `loopsTaken`/`critic_loop_max` is only charged by the
`edge.Loop` branch of `loop()`, and `loop: true` is itself forbidden on a
fan-out edge, so a fan-out edge that its own downstream agent can re-resolve
is an unbounded cycle of `N+1` **paid** agent turns per lap that nothing in
tbot can stop (`budgets.cost_max_usd` only notices for a harness that reports
cost, and only post-hoc). Exactly two shapes make such a cycle expressible in
a single edge: a wildcard `from`, which `resolveEdge`'s wildcard tier matches
for *every* agent including the join (`{"from": "*", "on": "COMPLETED",
"fanout": [...], "to": "reviewer"}` re-forks on the reviewer's own
`COMPLETED`, and neither the "must not contain the from agent" rule nor the
leaf rule catches it — both are vacuous or exempt for `"*"`); and `to` equal
to `from`, where the join *is* the source. Both are load-time errors. A
*longer* cycle — fan out to a join, then ordinary edges back to the source, as
`examples/fanout.json` does — is bounded the ordinary way: the author marks
the return edge `loop: true` and it consumes `critic_loop_max`. That escape
hatch is unavailable inside one edge, which is why these two shapes are
refused instead of budgeted.

**Worktree fork model.** `forkBase := r.lastBranch` is captured **once**,
before the first branch's `PrepareWorktree` — every branch is prepared with
that same `BaseRef`, a star rather than a chain, so branch order is never
semantically load-bearing. The `N` `PrepareWorktree` activities still run
strictly one at a time, in declared order, in the parent coroutine, before
any `workflow.Go` — `internal/worktree.Prepare`'s safety under concurrent
same-repo `git worktree add` is unverified, so v1 sidesteps the question
entirely rather than answer it; only the long `RunAgent`/`ValidateOutput`/
`PublishArtifact` calls run concurrently. Branch preparation deliberately
does not write `r.lastBranch`, so it stays `forkBase` throughout the fan-out,
which means **the join's base is `forkBase` too**, automatically, through
the ordinary sequential path — the join's `HEAD` is the fork point, so
`git diff HEAD..tbot/<short>/linter` from the join's own worktree is a clean
per-branch delta. `lastBranch` only advances to the join's own branch after
the join runs, and recency chaining resumes from there:

```mermaid
flowchart LR
    HEAD --> C["tbot/&lt;short&gt;/coder"]
    C -->|"forkBase (re-pointed each round)"| L["tbot/&lt;short&gt;/linter<br/>(chaining dead-end)"]
    C -->|"forkBase (re-pointed each round)"| T["tbot/&lt;short&gt;/tester<br/>(chaining dead-end)"]
    C -->|forkBase| R["tbot/&lt;short&gt;/reviewer (join)"]
    R -.->|loop back: ff-only reuse| C
```

The engine never merges: `Prepare`'s reuse path is `git merge --ff-only`,
which cannot fast-forward `N` branches into one, so branch *commits* never
reach the join's worktree automatically. The join sees the source agent's
code, every branch's published `Artifacts`, and every branch's `Branch` name
— if the branches' work must be combined, the join agent does it itself
(`git diff`/`git merge`/`git cherry-pick` against a branch name it was
handed). This is why v1 serves the idiom authors actually reach for —
lint/test/scan, i.e. inspection producing reports — and not parallel code
generation: it is documented, not validated.

**A second traversal of the same fan-out edge re-points each branch, it does
not fast-forward it.** The shipped example loops back through the join into the
source, which fans out again, and by then `forkBase` has moved past whatever
the branch committed in round 1. A branch is a *fork*, not a chain link —
nothing ever merges its commits and the join forks from the same base it did —
so "prepare me again from this base" means "be exactly this base": branch
prepares pass `ResetToBase`, and `Prepare`'s reuse path runs
`git reset --hard <forkBase>` **plus `git clean -fd`** for them instead of
`git merge --ff-only`. The clean matters because reset alone keeps untracked
files, and a branch agent's typical output — the shipped branch prompts are
read-mostly inspectors that write a report file — is usually uncommitted:
without it, a round-2 agent that failed to regenerate its report would
silently republish round 1's content as this round's artifact. Gitignored
files are the one deliberate carve-out (`-fd`, not `-fdx`): the repo has
declared them disposable local state, and nuking build caches every round
buys nothing. The same re-point applies when the worktree *directory* is gone
but the branch survived (an activity retry after a partial removal,
`make clean-worktrees` mid-run): reattaching is reuse of the branch, so a
fork is never resurrected at its stale round-1 tip. The chain path is
untouched and keeps the never-discard-commits guarantee (a diverged base is
still a hard error there). The cost of all this is that a branch agent's
round-1 commits *and* uncommitted files are discarded on its round-2 visit;
the alternative was the guaranteed hard `--ff-only` failure at tier 0 that
used to kill the entire second round, and a branch's reportable output
(published artifacts, and the branch name in `State.Branches`, which keeps
only the most recent round anyway) is produced per round. Branch agents are
still best written as read-mostly inspectors — the shipped branch prompts are
— but a branch that does commit no longer detonates the run. `CleanupWorktrees` needed no
change at all: it already globs the whole `.tbot/worktrees/<short-run-id>/`
directory regardless of how many branches it holds, and it still keeps every
branch — a fan-out round leaves `N+1` branches behind, all of them the run's
`branch`-typed artifacts.

## Per-agent sessions

- Each agent converses in one CLI session per run: the first invocation
  creates it, every later invocation resumes it (`--resume <session_id>`)
  with a short hardcoded follow-up message built in the `RunAgent` activity
  (`followupMessage` in `internal/activities/run_agent.go`) instead of
  re-rendering the prompt template — `ValidationError` wins if set, then
  `HumanAnswer`, then `Feedback`/`SignalPayload`; the original task is never
  repeated.
- Session mode self-activates when the harness's raw output carries a
  top-level `session_id`; harnesses that report none keep the original
  stateless behavior (fresh invocation every turn). There is no config knob
  for this.
- The ID flows only as activity data, never recomputed: `extract.SessionID`
  → `RunAgentOutput.SessionID` → `State.Agents[agent].SessionID` → the next
  `RunAgentInput.SessionID` for that agent. This is deterministic under
  replay like everything else in `internal/workflow`. The workflow always
  adopts the latest non-empty reported ID.
- Resume only works because `PrepareWorktree` already keeps each agent's
  workdir path stable across every turn within a run — CLI sessions are
  scoped to the directory they were created in, so an unstable workdir
  would silently break resume. That property existed before sessions did;
  it's now load-bearing.

## Per-agent model

- An agent's optional `model` config key names the model its harness should
  run. It is per agent, not per run, so a workflow can spend on the agent that
  writes code and economize on the agent that reviews it.
- The value flows as data, nothing else: `config.Agent.Model` →
  `RunAgentInput.Model` → `harness.RunRequest.Model` → the adapter's argv. No
  new activity, no new state field, no env var, and nothing in
  `internal/workflow` branches on it.
- Both real adapters spell it `--model <value>`, appended after their always-on
  flags and composing with `--resume` rather than replacing it (`claude -p …
  --model opus --resume <id>`, `cursor-agent -p … --model gpt-5 --resume <id>
  <prompt>`). Empty leaves the flag off the argv entirely: the rest of each
  adapter's argv is whatever that harness uses today. For `cursor` that is
  `--output-format stream-json` (flipped 2026-08-11); the stream-json shape
  was probed always *with* `--model` (see docs/design/cursor-stream/PROBE.md),
  so the no-model stream-json argv variant is unprobed — only the omission of
  the flag itself is unit-tested.
- The value is passed through verbatim and deliberately unvalidated against
  any model list. Model names belong to the CLIs (`claude --help`,
  `cursor-agent models`) and change on their release cadence, not tbot's; an
  unknown name fails at the CLI with the CLI's own error, which a
  `RunAgent` activity failure surfaces.
- `mock` and the `codex` stub ignore the field, exactly as they ignore an
  empty one.
- **Unverified live**: the argv position is unit-tested for both real adapters
  against a fake binary that records its arguments, but no dogfood run has
  driven a config-selected model through a real CLI. The cost consequence of
  choosing a bigger model is visible through the existing cost accounting only
  for `claude-code` (see "Cost accounting").

## The two retry mechanisms — don't confuse them

| | Validation-retry | Temporal `RetryPolicy` |
|---|---|---|
| Lives in | workflow code (`runner.runAgentWithRetries` loop) | activity options (`MaximumAttempts: 3`) |
| Triggers on | extraction failure or JSON Schema violation in the agent's output | infrastructure failures: worker crash mid-activity, gRPC blip, disk hiccup |
| Feedback | schema errors fed back to the same agent via `PromptParams.ValidationError` | none — blind re-execution |
| Bound | `budgets.validation_retry_max`; exceeding it ends the run `FAILED` | 3 attempts |
| Cost | each retry is a fresh agent invocation (for session-reporting harnesses this resumes the same CLI session, with the error delivered as a follow-up message instead of a fresh prompt render — see "Per-agent sessions") | **re-invokes the underlying CLI — a paid API call** |

The cost row is the reason this section exists: Temporal retrying a
`RunAgent` activity re-runs `claude`/`cursor-agent` from scratch. That is an
accepted cost of Temporal's crash-recovery guarantees applied to a workflow
that wraps paid CLIs — rare in practice (it only fires on genuine activity
failures, not per invocation), but not zero.

The two mechanisms also differ in whether their spend is *visible*.
Validation retries are ordinary invocations, so every one of them is
accounted (the accumulator sits inside the validation-retry loop). Temporal
activity retries are not: only the successful attempt's stdout becomes the
recorded `RunAgentOutput`, so up to two paid attempts per invocation are
never seen by the accumulator. Accounted cost therefore
structurally understates real spend, and no amount of parsing fixes that —
the failed attempts' output was never recorded.

## Cost accounting

`claude-code` reports a USD figure for each invocation on its output wrapper;
`cursor`, the `codex` stub and `mock` report none. tbot sums what is reported,
exposes it, and can stop a run that has spent too much. It is not a pricing
engine: there is no price table, no token→dollar conversion, no per-model
breakdown, no token budget, and no new activity. Token counts are deliberately
not accounted at all — nothing could enforce them (the buckets do not mean the
same thing across harnesses: `claude-code`'s `input_tokens` was 8–30 on real
runs, counting uncached prompt tokens only, while `cursor`'s `inputTokens` was
54,921–101,024 for the whole prompt volume), so recording them would have been
four numbers per agent that no decision reads.

**Status: spec-implemented, UNVERIFIED LIVE.** The wrapper shape the number is
read from is verified against real recorded output in this repo's `artifacts/`
directory; everything built on top of it is covered by unit and `testsuite`
tests only, and USD cost covers `claude-code` and nothing else. Read the
accounting entries under "Known gaps" before trusting a number this produces.

**Where the number comes from.** `extract.CostUSD` reads the top-level
`total_cost_usd` of the *outermost* balanced JSON object in the raw CLI output
— the same provenance as `extract.SessionID`, and deliberately not
`extract.Object`, which unwraps the wrapper and returns the envelope, the one
object that never carries telemetry. Cost is something the CLI process reports
around the model's answer, not a field the model authored, and reading only the
outer object is what stops an agent from inventing its own cost inside the
envelope.

**On an NDJSON stream** (`claude-code` and `cursor`, see "Live agent output")
the outermost object is not the first thing in the output — the first line is
a progress event (`system/…`) with no cost field at all. `CostUSD` therefore
selects the **last** `{"type":"result",…}` line and reads that event's
`total_cost_usd`, which is cumulative for the invocation. Cursor's result
line has no `total_cost_usd` (only `usage`), so cost stays UNKNOWN — same as
its old flat wrapper. A stream truncated before its result event (a killed
CLI, a crashed worker) yields `(0, false)`: cost UNKNOWN, never a fabricated
`$0`. This is the case worth naming explicitly because its failure mode is
silent — a scan that landed on the first line would return "no cost reported"
for every claude-code invocation, and cost accounting plus
`budgets.cost_max_usd` would stop working while appearing to work.
`TestCostUSD`'s NDJSON row is the regression test for exactly that.

`extract.SessionID` reads the same line for the same reason. Under
`--output-format json` it happened to be correct by accident — every claude
stream event carries `session_id`, so even a first-line scan found one — but
reading the result event is now the deliberate contract, which keeps resume
correct if an early event ever carries a different or empty id.

It never returns an error: a missing, wrongly typed or unparseable cost yields
`(0, false)`, because a CLI changing its telemetry keys must not be able to
fail the paid `RunAgent` activity or trip its `MaximumAttempts: 3` retry — the
same tolerance philosophy as `PublishArtifact`'s `Skipped`.

**"Unknown" is not "zero".** The `bool` beside every cost exists because "the
harness reported nothing" and "the harness reported zero" are different facts,
and only one of them may be shown to a user, or compared against a budget, as a
number. An absent cost is never read as a real `$0.00` — that would make the
cost budget silently unenforceable while appearing to work. A plain
`float64`+`bool` pair rather than a `*float64` keeps workflow code free of nil
checks (a nil dereference in workflow code is a panic Temporal retries forever)
and makes the JSON payload self-describing (`"CostKnown": false`) rather than an
ambiguous `null` the UI would have to tell apart from absent.

**Accumulation** happens in `runner.runAgentWithRetries`, in the same block
that already adopts `out.SessionID` right after the `RunAgent` activity's
`.Get` — the canonical "consume an activity result as plain data" point.
Temporal records that payload once and replays it verbatim, and the
accumulation is plain arithmetic, so the running sum replays identically. It
runs for **every** invocation, validation retries included, into `State.CostUSD`
(with `State.CostKnown`); an invocation that reported no cost contributes
nothing and leaves `CostKnown` alone. There is no per-agent breakdown and no
count of the unpriced invocations: the cap reads the run total, and no other
decision reads a cost at all.

**Enforcement** is `budgets.cost_max_usd`, checked in `runner.loop` after
`resolveEdge` matched an edge (see "The state machine"). It fires only on cost
a harness actually reported:

```go
if limit := r.in.Config.Budgets.CostMaxUSD; limit > 0 && r.state.CostKnown && r.state.CostUSD >= limit {
```

The `CostKnown` guard is arithmetically redundant — an unknown cost sums as 0
— and kept because it states the rule. Consequences, stated rather than
buried:

- Cost is known only *after* the CLI has been paid for, so the budget stops
  the next turn, never the current one. The gate sits outside the
  validation-retry loop, so a single agent turn can overshoot by up to
  `validation_retry_max + 1` invocations. Deliberate: one exit path, and
  `validation_retry_max` is already small.
- **`cursor` runs are not cost-capped at all**, nor are `codex` or `mock`
  runs. A mixed run is capped only over its `claude-code` turns. See "Known
  gaps".
- **A fan-out edge widens the overshoot from one agent turn to `N`.** The gate
  is evaluated wherever a next paid turn is about to start: after an agent's
  turn resolves an edge, and again **after the fan-out's barrier**, on the
  branches' folded cost, before the join runs. So a fan-out that blows the cap
  is not billed for its join. It is still not gated *mid*-fan-out — that would
  need the cancellation story v1 deliberately does not have (see "Fan-out and
  join edges") — so the `N` branches, all of which were already running
  concurrently and are never cancelled, are accounted in full regardless of
  whether a sibling already failed. An `N`-wide fan-out therefore overshoots
  `cost_max_usd` by up to `N` agent turns instead of the sequential path's one
  (`validation_retry_max + 1` invocations). One attribution quirk follows from
  the post-barrier firing: `FinalAgent`/`FinalStatus`/`Artifacts` on the
  `BUDGET_EXHAUSTED` result name the fan-out *source* — the last edge-resolved
  turn — even though the spend that crossed the cap was the branches'. A
  branch is not an edge-resolved turn and picking one of `N` would be
  arbitrary; the branches' own statuses and artifacts are not lost, they are
  in `RunResult.Branches`.

**Exposure** is two fields and no more: `State.CostUSD` and `State.CostKnown`
in the `GetState` query for a running run, and the same pair on `RunResult` for
a closed one. The duplication is the point — the UI reads `State` only for
running workflows and `RunResult` only for closed ones, so anything missing
from the result vanishes the moment a run finishes. The configured cap is
deliberately *not* echoed back on either: it is already in the config the
caller passed in, and the `BUDGET_EXHAUSTED` message names both the accounted
cost and the limit. Both fields are add-only and untagged, so histories
recorded before the feature replay with zeroes and `CostKnown` false — a
pre-feature run's accounted cost is legitimately unknown. The UI's JSON API
serves them verbatim (no new server code was needed), and the run-detail page
renders one cost line from them — the same function for the live panel and the
closed-run panel, so the two cannot drift. Unknown renders as `unknown`, never
as `0`. The starter's end-of-run summary does **not** print it.

## Determinism rules

Temporal recovers a workflow's state after a crash by **replaying its
history**: re-executing the workflow function from the top, feeding it the
recorded results of every activity, timer, and signal, and trusting it makes
the same decisions it made the first time. Divergence is a nondeterminism
error — or silent state corruption if undetected. Inside `internal/workflow`
that rules out:

- **`time.Now()`** or any wall-clock read — use `workflow.Now(ctx)` if a
  workflow ever genuinely needs time (none of tbot's interpreter code does).
- **`go` goroutines** or any unmanaged concurrency — the replay-safe
  substitutes are Temporal coroutines and `workflow.Selector`, used for the
  human-answer/timeout race, and `workflow.Go` paired with
  `workflow.WaitGroup`, used to drain a fan-out edge's branches (see
  "Fan-out and join edges"). Both are cooperatively scheduled by the SDK —
  one coroutine runs at a time, yielding only at await points — so they
  never introduce the races real goroutines would.
- **I/O of any kind** — files, CLIs, network. All of it is an activity, whose
  result Temporal records once and replays verbatim.
- **Map-order dependence** — Go map iteration order is randomized per
  process. `resolveEdge`'s "exact beats wildcard" tie-break is written so
  scanning `cfg.Edges` in any order gives the same answer.

This is also why `workflow.Run` computes `shortRunID` once from
`workflow.GetInfo(ctx).WorkflowExecution.RunID` — fixed at workflow start and
replayed identically — rather than deriving anything timing- or
randomness-dependent per activity call.

## Worktrees and branches

When a run supplies `RunInput.RepoPath`, every agent turn gets its own git
worktree and branch (`internal/worktree`, exposed as the
`PrepareWorktree`/`CleanupWorktrees` activities).

```mermaid
flowchart LR
    HEAD["repo HEAD"] -->|"BaseRef = #quot;#quot; (first agent)"| C["branch tbot/&lt;short-run-id&gt;/coder<br/>worktree .tbot/worktrees/&lt;short-run-id&gt;/coder"]
    C -->|"BaseRef = coder's branch"| T["branch tbot/&lt;short-run-id&gt;/tester<br/>worktree .tbot/worktrees/&lt;short-run-id&gt;/tester"]
    T -.->|"loop back: reuse + git merge --ff-only onto tester's branch"| C
```

- **Naming** is keyed by `shortRunID` — the first 8 chars of the Temporal run
  ID, computed once in workflow code and threaded through activity inputs as
  plain data, never recomputed inside an activity.
- **The base-ref chain**: each agent branches from the *previous* agent's
  branch (`runner.lastBranch`), so a downstream tester sees the upstream
  coder's commits. The first agent has an empty `BaseRef` (starts from
  `HEAD`).
- **Caveat: `lastBranch` tracks recency, not graph structure.** It's a single
  value overwritten by every `PrepareWorktree` call, so an agent's `BaseRef`
  is whichever agent was prepared *most recently* — not necessarily its
  predecessor in the config's edge graph. For strictly linear sequences
  (including the shipped coder→tester critic loop) the two coincide; they can
  diverge with three or more agents or a loop-back that skips an agent. This
  is the design as shipped, not a bug — pinned down by
  `TestRun_LoopBackBaseRefFollowsMostRecentlyPrepared` in
  `internal/workflow/run_test.go`. **Fan-out edges are the one place this
  caveat does not apply**: every branch and the join are deliberately
  prepared from the *same* captured `forkBase` (a star, not a chain), which
  is graph-correct by construction rather than an accident of recency — see
  "Fan-out and join edges". Recency chaining is otherwise unchanged and
  resumes as soon as the join's own turn sets `lastBranch` again.
- **Idempotent reuse with refresh-on-reuse**: `Prepare` is idempotent on
  *identity* — a repeat call for the same `(run, agent)` reuses the worktree
  and branch (matters for both activity retries and second turns in a critic
  loop). It is deliberately **not** idempotent on *content*: on reuse with a
  non-empty `BaseRef` it fast-forwards the branch onto that base
  (`git merge --ff-only`), erroring on divergence rather than merging or
  force-resetting. This was a deliberate late fix: pure identity-only reuse
  meant a critic loop's tester kept re-testing the code from its *first*
  turn — the coder's intervening fixes never reached the tester's worktree.
  The single exception is `PrepareRequest.ResetToBase`, set only by a fan-out's
  branch prepares: for a fork (as opposed to a chain link) reuse re-points the
  branch at `BaseRef` with `git reset --hard` plus `git clean -fd`, because a
  fork's own commits can never be fast-forwarded onto a base that advanced
  past them — and reset alone would keep the untracked report files a branch
  agent typically leaves behind. It applies on reattach too (worktree
  directory gone, branch kept), so a fork never resurrects at a stale tip —
  see "Fan-out and join edges".
- **Cleanup keeps branches**: `CleanupWorktrees` (once per run, at every
  terminal outcome) removes worktree directories and prunes git metadata but
  never deletes branches — a run's branches *are* its `branch`-typed
  artifacts.

## Artifacts

Every agent invocation's harness output is unconditionally written to
`<ArtifactsDir>/<run-id>/<agent>-<invocation>.raw.json` (`writeRaw` in
`internal/activities/run_agent.go`; `ArtifactsDir` defaults to `artifacts/`
or `$TBOT_ARTIFACTS_DIR`). Beside it, the same invocation's stdout is written
*incrementally* and *in full* to
`<ArtifactsDir>/<run-id>/<agent>-<invocation>.stream.jsonl` — visible while
the CLI is still running rather than only after it exits. See "Live agent
output" for why the two files coexist and what the UI does with the second
one.

**The two files are not copies of each other.** `.raw.json` holds
`extract.ResultLine(stdout)`: for an NDJSON stream that is the selected
`"type":"result"` line and nothing else; for any other shape (a single JSON
object, prose, a truncated stream with no result event) it is stdout
unchanged. The reason is size. `--output-format stream-json --verbose` makes
stdout the whole event log — every `tool_use` input and every `tool_result`
body, i.e. the contents of the files the agent read and wrote — which is
bounded only by what the agent chose to do. That transcript exists exactly
once, on the sink; storing it a second time in `.raw.json` would double an
agent-chosen number of megabytes on disk and make `ValidateOutput`'s
`os.ReadFile` pull the larger copy back into memory whole. Every consumer of
`.raw.json` (`ValidateOutput`, the session id, the cost) only ever reads the
result line anyway. `PublishArtifact` adds a curated second tier: it
runs once per agent turn, after validation and before routing, because `diff`
and `report` refs point at files inside the agent's worktree — which
`CleanupWorktrees` deletes at the end of the run.

```mermaid
flowchart TD
    R["ArtifactRef from envelope<br/><i>(untrusted agent output)</i>"] --> T{type?}
    T -- branch --> P["pass through untouched<br/>(branch outlives cleanup)"]
    T -- "diff / report" --> C{"file exists AND<br/>inside agent workdir?"}
    C -- yes --> CP["copy to ArtifactsDir/&lt;run-id&gt;/&lt;agent&gt;-&lt;basename&gt;<br/>rewrite ref to new absolute path"]
    C -- "no (missing, ../ traversal, absolute path elsewhere)" --> SK["leave unchanged,<br/>record reason in Skipped"]
    T -- unknown --> SK
```

Skipping never fails the run over one bad ref. The workflow uses the
*rewritten* artifacts from that point on, so the final `RunResult` — and
everything the starter prints — reflects files that still exist after the
worktrees are gone.

## Live agent output

Before this, the UI was blind for the whole of an agent turn. Three layers
each buffered independently: the CLIs were invoked with `--output-format
json` so they printed one object at exit, `RunProcess` collected stdout into
a `bytes.Buffer` and returned only after `cmd.Wait`, and `RunAgent` wrote its
raw artifact only after the harness succeeded. With a 30-minute
`StartToCloseTimeout` that is up to half an hour of a run-detail page showing
nothing but "running".

Two independent mechanisms fix it, at two very different granularities.

**Phase 1 — the stream file (the transcript).** `claude-code` is invoked with
`--output-format stream-json --verbose`, unconditionally: one argv means one
output shape, so the raw file, `internal/extract` and every test see the same
bytes whether or not a browser happens to be watching. `RunProcess` fans
stdout into an `io.MultiWriter` — the existing buffer plus the sink — and
`RunAgent` points that sink at
`<ArtifactsDir>/<run-id>/<agent>-<invocation>.stream.jsonl`. Incremental
delivery costs nothing extra: because `cmd.Stdout` is not an `*os.File`,
`os/exec` was already allocating a pipe and running a copy goroutine; the
only reason nothing was visible was that the destination was memory.
`cmd.Wait` joins that goroutine, so every byte reaches the sink before
`RunProcess` returns, including on the timeout path.

- **The shape is VERIFIED LIVE (2026-08-11 probe).** stdout is NDJSON, one
  self-contained JSON object per line: `system/hook_started`,
  `system/hook_response`, `system/init`, `assistant`, `rate_limit_event`,
  `system/post_turn_summary`, then a final `{"type":"result",…}` line whose
  fields (`result`, `session_id`, `total_cost_usd`) are identical to the
  single object `--output-format json` used to print. That final line is what
  `internal/extract` selects; the fixtures in
  `internal/extract/extract_test.go` are the one place the shape is written
  down.
- **`cursor` streams NDJSON.** Invoked with `--output-format stream-json`
  (no `--verbose`, no `--stream-partial-output`), unconditionally. Shape
  **VERIFIED LIVE (2026-08-11 probe, cursor-agent 2026.08.04-aaa8809)** for
  both `cursor-grok-4.5-high` and `gpt-5.6-sol-high`: NDJSON ending in one
  `{"type":"result",…}` whose string `result`, `session_id`, and `usage`
  match the flat json wrapper (still no `total_cost_usd`). Evidence:
  `docs/design/cursor-stream/PROBE.md`. An end-to-end tbot run that proves
  the `.stream.jsonl` file grows while the agent works was **not** done in
  that probe — only the CLI stdout shape is claimed here. `codex` is a stub
  and `mock` emits whatever its script's `chunks` say.
- **The sink is opened `O_TRUNC`, and that is the answer to activity
  retries.** Temporal's `MaximumAttempts: 3` re-runs the same
  run-id/agent/invocation onto the same filename; appending would splice two
  attempts' NDJSON into one file — two result lines, a tail showing the dead
  attempt's ending, and a transcript no longer matching the `.raw.json` beside
  it (which `writeRaw` already overwrites). Truncating keeps the pair
  consistent. The consequence, which the UI poller has to handle, is that a
  stream file can **shrink**.
- **A partial stream file from a failed attempt is kept on purpose** — it is
  exactly what a human debugging that failure wants to read.
- **Stream files are unrotated and uncapped.** A long `claude-code` invocation
  can emit megabytes per invocation, and nobody has measured how many — the
  2026-08-11 probe was a trivial "say ok" prompt, so the volume of a real
  coding turn is inferred from the format, not observed. `writeRaw` stores
  only the selected result line so the transcript is not written twice (see
  "Artifacts"), but the transcript itself is still held whole in memory by
  `RunProcess` and still lands unrotated in `artifacts/`: see "Known gaps".

**Phase 2 — the heartbeat status line (a pointer, not a transcript).** While
the harness runs, `RunAgent`'s heartbeat carries a small details payload,
`activities.AgentHeartbeat{Agent, Line, Events, ElapsedSec}`. `Line` is the
newest stream line digested to one short string (`Edit(src/foo.go)`,
`Bash(go test ./...)`, `system/init`), capped at 120 bytes inside the tap
rather than by any caller, and sanitized — it is model-authored, untrusted
text that ends up in Temporal mutable state, a browser DOM node and a log
line.

- **`Agent` must be carried in the payload**, never derived by the reader from
  Temporal's `PendingActivityInfo`: the `ActivityId` is a sequence number and
  the `ActivityType` is just `"RunAgent"`, so with a fan-out in flight there
  is no other way to attribute N identical pending activities to branches.
- **It is ~48s-granular, by design.** `RunAgent` records a heartbeat every
  30s, but Temporal's activity task handler throttles heartbeats to ~80% of
  the `HeartbeatTimeout` (1m, `internal/workflow/run.go`), so the server sees
  roughly one every 48 seconds. Over-ticking is free and keeps the payload
  fresh; it does not make this a stream. Read every field as "as of the last
  heartbeat that got through". The stream file is the stream; this is the
  glance you get without opening it.
- **Payload size is the constraint that shapes the whole design.** Details are
  re-sent on every heartbeat and returned on every
  `DescribeWorkflowExecution`, so this carries scalars and never the
  transcript, the last assistant message, or any accumulated text.

**Neither mechanism may fail a run.** A sink write must never fail or block
`RunProcess` — an error returned to `os/exec` stops its copy goroutine
draining the pipe, so the child wedges on a full pipe until the 30-minute
timeout — hence `harness.nonFatalWriter`, which always reports a full,
successful write. Independently, a stream open or write failure must never
fail the `RunAgent` activity: an activity error trips `MaximumAttempts: 3`
and re-invokes a paid CLI, so a full disk would triple the bill for a run
that was working. `openStream` failure is logged and the turn proceeds with
no sink at all. The two never-failing writers are deliberately redundant:
one belongs to *any* sink, the other to the file.

**Nothing about this is configurable.** No new config field, no per-agent
`stream` flag, no env var, and no change to `internal/workflow` — the
`GetState` query, `State`, `RunResult` and the activity options are all
byte-identical to before. Streaming is simply always on for `claude-code`.

**Status.** The claude-code NDJSON shape is live-verified (above). The
Phase 2 path end to end — `RecordHeartbeat(details)` →
`DescribeWorkflowExecution` → `PendingActivities[].HeartbeatDetails` →
decoded `AgentHeartbeat` → the status line — is **spec-implemented,
UNVERIFIED LIVE**: it is exercised only by fakes in
`internal/ui/server_test.go` and by the Temporal test environment in
`internal/activities/run_agent_test.go`. The existence of a working tail
panel does not mean the status line has been watched against a real worker.

## The embedded web UI

`internal/ui` is a minimal observation-and-answer surface served from an
HTTP listener inside the worker process (`cmd/worker` starts it in a
goroutine on `$TBOT_UI_ADDR`, default `127.0.0.1:8484`). The frontend source
is a React 19 + TypeScript + Vite project under `internal/ui/web/`; its
built output `internal/ui/web/dist/` is committed and embedded with
`//go:embed all:web/dist`, so `go build ./...` and `go test ./...` work on a
fresh checkout with no Node toolchain. Runtime still loads no external CDN
assets — IBM Plex Mono/Sans ship as vendored woff2 (via
`@fontsource/ibm-plex-mono`/`@fontsource/ibm-plex-sans`, latin subset,
hand-written `@font-face` rules in `src/fonts.css` rather than each
package's own stylesheet, to avoid bundling the woff v1 fallback nothing
current fetches) and land under Vite's default `dist/assets/`, so the
existing `GET /assets/` route serves them with no server change. `src/`
follows the brief's target shape: `components/` (one file per panel —
`TopBar`, `RunHeader`, `RunList`, `Graph`, `LiveState`, `LiveOutput`, `Rail`,
`AnswerForm`, `BranchTable`, `ArtifactList`, `ResultPanel`, `Pill`) and
`styles/` (`tokens.css`, `chrome.css`, `graph.css`, `panels.css`,
`tables.css`, `liveoutput.css`) alongside `lib/` and `api/`; `App.tsx` is
now composition and the 2 s poll only. The graph's layout math
(`lib/graphLayout.ts` — column/row assignment, back-edge detection,
fan-out/join group labels, chip de-collision, loop-arc lanes, the
result-decorated end-node edge) is deliberately pure and state-free so it
never re-lays-out on a poll tick; `decorateGraph` is the separate,
poll-aware half that tints nodes/edges/chips from `state`/`result` without
touching geometry. The SPA keeps hash routing (`#/run/<id>`), and polls a
small JSON API every 2 s:

- `GET /api/runs` — Temporal visibility listing, filtered to the `Run`
  workflow type in Go and sorted by start time.
- `GET /api/runs/{workflowID}` — composes `DescribeWorkflowExecution`, the
  `GetState` query (**running workflows only** — closed runs skip the query,
  which would force a history replay, and return the `RunResult` instead),
  and a listing of `<ArtifactsDir>/<run-id>/` (keyed by Temporal **run ID**,
  not workflow ID), and a `graph` field — the config topology (agents,
  edges, the implicit `human` node) digested from the run's first history
  event
  (`WorkflowExecutionStarted.Input` decodes to `RunInput.Config`), available
  for running **and** closed runs. The detail page draws it as inline SVG
  with live state overlaid (current agent, per-agent status tint, loop
  traversal counts); decode failures degrade to `graphError`, independent of
  `stateError`/`resultError`. Verified live against the mock harness.
- `POST /api/runs/{workflowID}/signal` — the browser equivalent of
  `cmd/signal`: payload travels as a plain string, name defaults to
  `human-answer`. The detail page shows the answer form whenever
  `State.Phase` is `waiting_human` or `waiting_signal` (using
  `State.WaitingSignal` as the signal name in the latter case).
- `GET /api/runs/{workflowID}/artifacts/{name}` — serves an artifact file
  as `text/plain; nosniff` (agent output is untrusted), rejecting any name
  that isn't a plain basename. It is served with `http.ServeContent`, so it
  has always honoured HTTP `Range` — which is what the live output panel
  tails, rather than a bespoke streaming endpoint. It also sets
  `Cache-Control: no-store`: a stream file grows in place under a stable URL
  and `ServeContent` is called with a zero modtime, so the response carries
  neither `Last-Modified` nor `ETag`, and without `no-store` a browser may
  heuristically cache the first 200 and pin the panel to a stale prefix
  forever.

**The live output panel** (run detail) tails
`<agent>-<invocation>.stream.jsonl` through that endpoint: a first
`Range: bytes=-65536` suffix request, then `Range: bytes=<offset>-` per poll,
driven by the page's existing 2-second interval — no second timer, no SSE, no
WebSocket. Three response codes carry the protocol, and getting them wrong is
how this feature would look broken while working:

- **416 is the steady state, not an error.** "No new bytes since `offset`" is
  by far the most common answer, and it must be handled before any generic
  error path and must never touch the connection banner, or a perfectly
  healthy run flashes "unreachable" every two seconds. Its
  `Content-Range: bytes */T` also carries the current size, which is how the
  panel notices a file that **shrank** (an activity retry re-opened the sink
  `O_TRUNC`) and rewinds its offset to 0.
- **200 on `Range: bytes=0-` against a zero-length file** — `net/http` bypasses
  the no-overlap error for an empty file, and that is exactly the "sink opened,
  the CLI has not written yet" window.
- **404** — the sink file does not exist yet.

Only the **selected** tab is tailed, one artifact fetch per poll, because the
artifact handler calls `DescribeWorkflowExecution` per request: a wide fan-out
must not multiply the page's Temporal load by its width. Each line is digested
in the browser into a `tag`/`text` pair (tool name and its one allowlisted
input field — never `JSON.stringify(input)`, which is how a status row becomes
a 40KB row) and reaches the DOM only through `textContent`. That digester and
the Go one behind the heartbeat are separate on purpose and must not be merged:
different allowlists, different caps, different consumers.

**The status line** (one row per in-flight agent in the live-state panel) rides
on the `DescribeWorkflowExecution` the detail page already makes — no extra
Temporal round trip and no new method on the UI's `temporalAPI` interface. The
handler filters `PendingActivities` to `activities.RunAgentActivity` and
decodes each one's `HeartbeatDetails` with the SDK's default data converter
into an `activities.AgentHeartbeat`. It degrades independently of
state/result/graph: a pending activity that has not heartbeated yet becomes an
entry with an empty line (the converter is deliberately not called on empty
payloads, which would yield a zero struct indistinguishable from a real one),
and an undecodable payload sets `activitiesError` and still returns 200. The
`~48s` update cadence is normal (see "Live agent output"); the page only flags
staleness past 90 seconds.

Design constraints worth knowing: the UI lives inside the worker, so no
worker means no UI (without a worker nothing runs anyway) and it always
reads the exact `ArtifactsDir` the activities write — no path drift. The
signal endpoint is unauthenticated, which is why the default bind is
loopback-only; a bind failure (say, a second worker) is logged and the
worker continues without the UI. `state`/`result` in the JSON are the
`workflow.State`/`RunResult` structs marshaled verbatim (Go-cased keys) —
adding json tags to those types would change Temporal's payload encoding
for already-recorded histories.

Because `state`/`result` are marshaled verbatim, the cost fields added by
"Cost accounting" reach the browser with no new server code. The detail page
reads them off the Go-cased keys, rendering `unknown` — never `0`, never
`undefined` — whenever `CostKnown` is false or the run predates the fields.
The `internal/ui` Go tests cover the JSON that reaches the page. The web app
also has Vitest unit coverage for the digest, tail, normalize, and
graph-layout modules, plus a jsdom render-test layer (`vite.config.ts`'s
`test.environment: "jsdom"`, `@testing-library/react`) that mounts the real
`App` component against raw wire-shaped fixtures (Go casing, Go nulls) for
four states — running-with-fan-out, waiting_human, closed-failed,
closed-completed — through the same `fetch` boundary production uses, so
`normalize.ts` actually runs. Those tests assert the key panels exist, that
agent-authored strings (including one deliberately HTML-shaped string) land
as plain DOM text nodes rather than parsed markup, and that the answer
draft/selected tab survive a simulated poll tick. This is real coverage of
render logic and has caught real bugs (a missing required prop on `TopBar`,
caught by `tsc -b` during this same pass) — but jsdom is not a browser: no
layout, no paint, no real fonts, no CSS cascade beyond what jsdom computes.
The UI was matched to the design mockups by code review and by these jsdom
render tests; nobody in this project has opened it in a browser, and cost
text has not been watched in a real browser during a real priced run either.

Verified live (2026-08-10, mock harness): run list, run detail for running
and completed runs, the `NEED_INFO` answer form resuming a paused run
end-to-end, and artifact listing/viewing. Not yet exercised through the UI:
`waiting_signal` edges (the form logic exists and is unit-tested; the pause
itself was only driven via `cmd/signal` in earlier dogfood runs);
degraded mode with the worker down (unit-tested only, and inherently hard
to see — the UI dies with the worker that hosts it); and everything added by
"Live agent output" — the tail panel and the heartbeat status line are
covered by Go tests over the JSON and the `Range` responses served to the
browser plus Vitest unit tests for the digest/tail logic, but no browser
integration test has been run against a real worker. The 2026-08-11/12
visual-parity pass (fonts, graph layout, fan-out/join labels, loop chips,
per-tab pulsing, table/panel styling) is in the same position: matched to
the mockups by code review and jsdom render tests, not by a human looking
at a rendered page.

## Known constraints

- **Worker and starter must share a filesystem.** `config.Load` (starter
  only) resolves each agent's `prompt_template` to an absolute path *on the
  starter's machine*; that path travels as workflow input to the worker's
  `RunAgent` activity, which opens it with plain `os.ReadFile`. On a
  different machine without the path mounted, the failure is an opaque
  activity error. (`response_schema` is looser — the worker only uses its
  base name to look up an embedded schema.)
- **Heartbeat + process-group kill.** `RunAgent` heartbeats every 30 s while
  its harness runs, paired with a 1-minute `HeartbeatTimeout`, so Temporal
  notices a wedged worker well before `StartToCloseTimeout`. On the process
  side, `harness.RunProcess` starts every CLI in its own process group
  (`Setpgid`) so cancellation can `SIGKILL` the whole subtree, not just the
  direct child. That kill is not airtight — it cannot reach a process that
  joined the group after the signal fired, nor one that called `setsid` — and
  an escapee still holds the stdout/stderr pipes it inherited, which `cmd.Wait`
  waits on for EOF. `cmd.WaitDelay` (5s, see `waitDelay` in
  `internal/harness/executil.go`) is what keeps that from becoming an activity
  stuck until `StartToCloseTimeout`: after the child exits, Wait gives the
  pipes at most that long, then closes them and returns. This was a real,
  reproducible hang, not a hypothetical — `TestRunProcess_TimeoutWithStream
  StillKillsGroup` reproduced it about half the time under `go test -race`.
- **Headless full-auto flags.** Both real adapters disable every interactive
  approval prompt — `claude-code` via `--dangerously-skip-permissions`,
  `cursor` via `--trust --force` — because no human is at a keyboard in a
  Temporal-driven run. The agent can therefore read, write, delete, and run
  arbitrary shell commands with zero per-action confirmation. That's only
  acceptable because the working directory is always a disposable per-agent
  worktree, never a shared checkout.

## Known gaps

- **Both real adapters' wrapper shapes are verified live.** `claude-code`:
  confirmed by direct probe — a flat JSON object with no top-level `status`
  field whose `result` field is a plain JSON string containing the envelope,
  exactly what `internal/extract`'s "no status key, but a string result key:
  recurse" rule targets. `cursor`: originally implemented from
  `cursor-agent --help` alone and labeled UNVERIFIED until 2026-08-10, when
  dogfood run `tbot-1786294936857108000` invoked the real, authenticated
  `cursor-agent` (2026.07.09-a3815c0) twice with zero validation retries —
  same wrapper family as `claude-code` (flat object, no top-level `status`,
  string `result` carrying prose followed by the JSON envelope, which
  `extract` dug out without a retry). The adapter's test fixture
  (`verifiedWrapperFixture` in `internal/harness/cursor/cursor_test.go`)
  mirrors the observed shape, prose prefix included. A future shape change
  fails contained, not silently: `Run` hands back raw stdout
  unconditionally, so a mismatch surfaces as an `extract`/`ValidateOutput`
  failure that the validation-retry loop reports back to the agent.
- **`claude-code`'s NDJSON stream shape is verified live** (2026-08-11 probe:
  `claude -p … --output-format stream-json --verbose`), including that its
  final `{"type":"result",…}` line carries the same `result`/`session_id`/
  `total_cost_usd` fields the old single-object shape did. That probe is the
  sole evidence; it has not been re-run since, and a CLI upgrade that changed
  the event vocabulary would surface as `extract`/`ValidateOutput` failures
  routed back through the validation-retry loop, or — for the digesters — as
  blander status lines, never as a crash.
- **The heartbeat status line is spec-implemented and UNVERIFIED LIVE.** The
  whole path — `RecordHeartbeat` details → `DescribeWorkflowExecution` →
  `PendingActivities[].HeartbeatDetails` → decoded `AgentHeartbeat` → the
  rendered row — is exercised only by fakes in `internal/ui/server_test.go`
  and by Temporal's test environment in
  `internal/activities/run_agent_test.go`. No browser has watched it against
  a real worker. Specific unknowns: the actual observed cadence (the ~48s
  figure is Temporal's documented ~80%-of-`HeartbeatTimeout` throttle, not a
  measurement), whether a real `claude-code` transcript's digests read
  usefully, and what a fan-out's N concurrent pending activities look like on
  the page. The tail panel below it is the mechanism that *is* demoable
  without a real CLI (`make worker-mock`); the status line is not, because
  the mock harness finishes long before a heartbeat is throttled through.
- **The `cursor` stream-json stdout shape is verified; an end-to-end tbot
  streaming run is not.** The 2026-08-11 probe
  (`docs/design/cursor-stream/PROBE.md`, cursor-agent 2026.08.04-aaa8809)
  showed NDJSON + one terminal result line for grok and gpt-5.6-sol models,
  and the adapter now uses `--output-format stream-json`. What remains
  unverified live through Temporal is that `<agent>-<invocation>.stream.jsonl`
  grows while a cursor agent works and that `.raw.json` holds only the
  selected result line. `--stream-partial-output` was probed and deliberately
  left off the argv (duplicate assistant lines; not needed for incremental
  delivery).
- **Stream volume is unmeasured, and unbounded in memory.** `--output-format
  stream-json --verbose` makes `claude-code`'s stdout the full event
  transcript, including every `tool_use` input and every `tool_result` body,
  so its size is set by what the agent chose to do rather than by the size of
  its final answer. Nobody has measured a real coding turn: the 2026-08-11
  probe printed "ok". Two consequences. On disk, `<agent>-<invocation>
  .stream.jsonl` is unrotated, uncapped and never expired (`artifacts/` has no
  retention policy); `writeRaw` stores only the selected result line, so the
  transcript is written once rather than twice, but once is still unbounded.
  In memory, `harness.RunProcess` still buffers the whole of stdout in a
  `bytes.Buffer` with no ceiling and `RunAgent` holds the result as a string,
  so a very long turn is resident in the worker twice over. Capping the buffer
  was considered and rejected for now: a truncated head would corrupt the
  single-object shapes `mock` (and any harness still on `--output-format
  json`) produce, and would also break extract's NDJSON selection if a
  stream were cut mid-line. The honest next step is to measure a real turn
  and record the number here.
- **`codex` is a stub.** It loads and validates in config
  (`config.KnownHarnesses` lists it) and registers at worker startup, but
  its `Run` always returns an error naming the agent that selected it.
- **Crash-resume is not a gap — it was verified live**: a worker was killed
  mid-`RunAgent`, and after restart the run completed with exactly one
  `ActivityTaskCompleted` per already-finished activity plus one for the
  in-flight activity — resumed by the new worker, not re-run. See the
  README's crash-resume demo for the reproduction.
- **Session resume is spec-implemented but unverified for both real
  harnesses**, until a live dogfood run exercises a `NEED_INFO` or
  critic-loop turn. The wrapper's top-level `session_id` presence is
  verified for both `claude-code` and `cursor`; what `--resume` actually
  does at runtime is not — and for `cursor`, only the flag's *spelling* was
  confirmed (via `cursor-agent --help`), not its behavior, doubly
  unverified.
- **Session files live on the worker's disk.** Resume assumes the CLI's
  session state is still there when the follow-up turn runs — effectively
  single-worker (or a shared CLI state directory across workers). A
  resumed turn that lands on a different worker fails loudly.
- **A Temporal activity retry can deliver the same follow-up message twice
  into a session** (the CLI sees it once per attempt, not once per
  logical turn). Accepted trade-off — `MaximumAttempts: 3` is kept as-is.
- **No fallback when a session vanishes mid-run**: the harness errors, the
  activity errors, Temporal retries three times, and the run ends `FAILED`.
- **Session context grows over a long critic loop**, raising per-turn cost
  as the conversation accumulates. `budgets.cost_max_usd` now bounds the
  resulting spend directly — but only over harnesses that report a cost, so
  for a `cursor` run the bound is still only the indirect one,
  `critic_loop_max`.
- **USD cost comes only from `claude-code`.** It reports `total_cost_usd` on
  its wrapper; `cursor` reports no cost field of any kind in the JSON output
  shape tbot invokes. This was checked, not assumed: across this repo's `artifacts/`
  directory, all 6 real `claude-code` invocations carry a top-level
  `total_cost_usd` (observed $0.81–$1.98 per invocation), and all 4 real
  `cursor` invocations have no occurrence of the substring "cost" anywhere in
  the output. **A cost budget therefore does
  not constrain a `cursor`-only run at all** — `cost_max_usd` can never fire
  on it, and the run proceeds to completion regardless of spend. `codex` and
  `mock` report nothing either. A mixed run is capped only over its
  `claude-code` turns, and **nothing at runtime says how much of the run the
  figure covers** — `CostKnown` distinguishes "something was reported" from
  "nothing was", but there is no count of the invocations that reported
  nothing, so the config's harness list is the only place to read the hole
  off. The deliberate alternative — a per-harness price table — was rejected
  because it would make the budget *look* like it covered `cursor` using
  numbers tbot invented from prices that go stale silently.
- **Token counts are not accounted at all.** Both real harnesses report them,
  but nothing could enforce them — the buckets are not comparable across
  harnesses (`claude-code`'s `input_tokens` was 8–30 on real runs, counting
  uncached prompt tokens only, while `cursor`'s `inputTokens` was
  54,921–101,024 for the whole prompt volume) — so they are deliberately not
  parsed, stored or displayed. "How many tokens did this run use?" is a
  question tbot cannot answer; read the raw artifacts for that.
- **Cost accounting and the `cost_max_usd` gate are spec-implemented and
  UNVERIFIED LIVE.** What *is* verified against real recorded output is the
  wrapper shape the number is parsed from — the extract-layer fixtures are
  trimmed copies of the `artifacts/` files described above, both the compact
  and the pretty-printed `claude-code` variants. Everything downstream —
  accumulation, the gate, the query/result fields — is covered by
  unit and Temporal `testsuite` tests only: no live run has ever been made with
  `cost_max_usd` set, so a real capped `claude-code` run is unobserved, and the
  `cursor` path has no cost field to verify at all. The `mock` harness reports
  no cost (its `{result, session_id}` wrapper was left alone on purpose), so
  there is no `make worker-mock` end-to-end demo of the cost budget either;
  adding an optional cost to the mock script's `Step` is the follow-up that
  would make live-ish verification possible. The run-detail page's cost line
  is weaker still: Go tests cover the JSON served to the browser, and Vitest's
  jsdom render tests assert the rendered cost string (both the "cost unknown"
  and the " accounted" cases) against hand-built fixtures — real coverage of
  the rendering logic, but still no browser-level assertion and no execution
  against a real priced run.
- **Accounted cost understates real spend.** Only the successful attempt's
  stdout becomes the recorded `RunAgentOutput`, so the spend of the up-to-two
  failed attempts of a Temporal activity retry never reaches the accumulator.
  Structural, not fixable inside the current design. See "The two retry
  mechanisms".
- **A CLI renaming `total_cost_usd` silently disables the cap.** Under the
  "unreadable telemetry reports nothing" rule the run keeps going with cost
  unknown, and the only visible signal is a run that reports `CostKnown` false
  where it used to report a figure.
- **`claude-code`'s `modelUsage` map is ignored**, so there is no per-model
  breakdown. Its per-model `costUSD` values sum exactly to the top-level
  `total_cost_usd` on every observed artifact, making it redundant — but that
  equality is verified only at n=1 model, and a multi-model `modelUsage` is
  entirely unobserved here.
- **The accounted cost is a float sum.** `State.CostUSD` accumulates
  `float64` values, so a sum of decimal costs is not exactly representable
  (0.6 + 0.6 marshals as `1.2000000000000002`). The budget message formats to
  4 decimal places; any other consumer should format rather than print it
  raw.
- **Fan-out/join edges (`edges[].fanout`) are spec-implemented but
  UNVERIFIED LIVE.** Everything about them — the concurrent branches, the
  barrier, the severity ladder, the star-fork worktree model, the
  `Feedback`/`Branches` dual-write — is covered only by unit tests and
  Temporal's `testsuite` against the mock harness; no dogfood run has ever
  driven this feature against a real harness or a real repository. Specific
  unknowns: whether two real CLI processes (`claude-code`/`cursor`, both run
  fully unattended via `--dangerously-skip-permissions`/`--trust --force`)
  behave correctly run concurrently against sibling worktrees of the same
  repo; whether `internal/worktree.Prepare`'s underlying `git` calls are
  actually safe the way sequential prep assumes even without concurrent
  `git worktree add` (untested, not just unverified concurrently); whether
  concurrent `RunAgent`/`PublishArtifact` activities writing under the same
  `<ArtifactsDir>/<run-id>/` directory (distinct filenames, so no content
  collision, but concurrent `os.MkdirAll` on the shared directory is
  untested); and worker capacity under a wide fan-out. By design, and worth
  knowing before it surprises someone in a real run: a branch's `NEED_INFO`
  escalates the run rather than pausing, and a wildcard `NEED_INFO ->
  "human"` edge does not fire for a branch agent at all; a branch that fails
  in seconds still waits out its siblings' full timeout (drain, never
  cancel); `budgets.cost_max_usd` can overshoot by up to `N` agent turns (the
  branches, which are never cancelled — the join is gated after the barrier);
  and a branch agent that commits loses those commits — along with its
  uncommitted, untracked files — when the same fan-out edge is traversed
  again, because a second round re-points each branch at the advanced
  `forkBase` (`git reset --hard` plus `git clean -fd`) rather than failing
  the round on an impossible fast-forward. v1 also forbids, at load time rather than at
  runtime: nesting a fan-out inside a branch, a loop or signal edge on or
  inside a branch, `to: "human"` on a fan-out edge, `from: "*"` or `to ==
  from` on a fan-out edge (either would be a single-edge cycle of `N+1` paid
  turns per lap that no budget can bound), an agent that is both a
  branch and a sequential node or that fans out from two edges, and a
  fan-out width outside `[2, 8]`. It adds no fan-out timeout, no per-branch
  cost cap, and does not merge branch commits — the join agent must do that
  itself, from the branch names and artifacts the engine hands it.
