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
  duration).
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
- **`internal/extract`** — only unwraps whatever shape a CLI's stdout came in
  (bare JSON, markdown-fenced, or a wrapper object with the envelope buried in
  a string field) down to the envelope object. No dependencies beyond the
  stdlib; deliberately separate from `activities` so it stays reusable and
  unit-testable in isolation.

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
`ESCALATED`, produced exactly as the diagram shows. `BUDGET_EXHAUSTED`
carries whatever status triggered the last loop traversal.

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
  as the conversation accumulates. Bounded only indirectly, by
  `critic_loop_max`.
