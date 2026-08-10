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
  config that writes the key must give it a positive value.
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
  `harness.Registry` and the artifacts dir root.
- **`internal/harness`** — the `Harness` interface (`Name`, `Run`) plus
  `RunProcess`, which runs a CLI in its own process group so a timeout or
  cancellation kills the whole subtree. The base package cannot import the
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
  "Cost accounting"). No dependencies beyond the stdlib; deliberately separate
  from `activities` so it stays reusable and unit-testable in isolation.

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
  human-answer/timeout race.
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
  `internal/workflow/run_test.go`.
- **Idempotent reuse with refresh-on-reuse**: `Prepare` is idempotent on
  *identity* — a repeat call for the same `(run, agent)` reuses the worktree
  and branch (matters for both activity retries and second turns in a critic
  loop). It is deliberately **not** idempotent on *content*: on reuse with a
  non-empty `BaseRef` it fast-forwards the branch onto that base
  (`git merge --ff-only`), erroring on divergence rather than merging or
  force-resetting. This was a deliberate late fix: pure identity-only reuse
  meant a critic loop's tester kept re-testing the code from its *first*
  turn — the coder's intervening fixes never reached the tester's worktree.
- **Cleanup keeps branches**: `CleanupWorktrees` (once per run, at every
  terminal outcome) removes worktree directories and prunes git metadata but
  never deletes branches — a run's branches *are* its `branch`-typed
  artifacts.

## Artifacts

Every agent invocation's raw harness output is unconditionally written to
`<ArtifactsDir>/<run-id>/<agent>-<invocation>.raw.json` (`writeRaw` in
`internal/activities/run_agent.go`; `ArtifactsDir` defaults to `artifacts/`
or `$TBOT_ARTIFACTS_DIR`). `PublishArtifact` adds a curated second tier: it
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

## The embedded web UI

`internal/ui` is a minimal observation-and-answer surface served from an
HTTP listener inside the worker process (`cmd/worker` starts it in a
goroutine on `$TBOT_UI_ADDR`, default `127.0.0.1:8484`). One embedded HTML
page (`//go:embed`, no external assets, no new dependencies) polls a small
JSON API every 2 s:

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
  that isn't a plain basename.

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
The `internal/ui` tests cover the JSON that reaches the page and nothing
beyond it: this repo has no JavaScript test runtime, so the cost line's
rendering is untested, and it has not been watched in a browser during a real
priced run either.

Verified live (2026-08-10, mock harness): run list, run detail for running
and completed runs, the `NEED_INFO` answer form resuming a paused run
end-to-end, and artifact listing/viewing. Not yet exercised through the UI:
`waiting_signal` edges (the form logic exists and is unit-tested; the pause
itself was only driven via `cmd/signal` in earlier dogfood runs) and
degraded mode with the worker down (unit-tested only, and inherently hard
to see — the UI dies with the worker that hosts it).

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
  direct child.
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
  is weaker still: the Go tests cover only the JSON served to the browser, and
  the page's JavaScript has no test runtime in this repo, so its rendering of
  that JSON is **untested** and has only been read, never executed against a
  priced run.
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
