# tbot architecture

tbot interprets a declarative JSON config as a state machine, and drives that
state machine forward by invoking AI coding agent CLIs as durable Temporal
workflow activities. This document explains how the pieces fit together, the
decisions behind the non-obvious parts, and where the honest gaps are. It
assumes you've read the README's quickstart; it doesn't repeat command
invocations, only the design behind them.

## Layers

tbot is built from four layers, each with a narrow job:

**`internal/config`** owns the workflow config's shape (`Config`, `Agent`,
`Edge`, `Budgets`) and the agent response `Envelope`. It validates a config
file in two passes: a layer-1 JSON Schema check (is this syntactically a
well-formed config?) and a layer-2 semantic check in `Validate()` (do the
edges reference real agents, is `start` reachable, does every reachable agent
eventually terminate, is `need_info_timeout` a valid positive duration?).
`config` imports nothing else internal to tbot — it's the vocabulary every
other layer speaks, so it has to sit at the bottom.

**`internal/workflow`** is the state machine interpreter. `Run` reads a
`Config`, decides which agent runs next and what to feed it, and returns once
one of four outcomes is reached. Critically, `workflow` performs **no I/O of
its own** — it never runs a CLI, opens a file, or reads the clock directly.
Every side effect is delegated to an activity, invoked by name (the
`RunAgentActivity`, `ValidateOutputActivity`, `PrepareWorktreeActivity`,
`CleanupWorktreesActivity`, and `PublishArtifactActivity` string constants
`internal/activities` exports). This is what lets Temporal replay a
workflow's history deterministically after a crash — see "Determinism
rules" below for why that's load-bearing, not just tidy.

**`internal/activities`** is where every side effect actually happens: it
invokes harnesses, writes raw output to disk, validates and extracts
envelopes, manages git worktrees, and copies artifacts. Its `Activities`
struct bundles the two things activities need across calls — a
`harness.Registry` and the artifacts directory root — and workflow code
never holds an `*Activities` value, only the name strings, which is what
keeps workflow free of the harness registry and filesystem paths.

**`internal/harness`** defines the `Harness` interface (`Name`, `Run`) and
the plumbing every real adapter shares (`RunProcess`, which runs a CLI in
its own process group so a timeout or cancellation can kill the whole
subtree, not just the direct child). Each concrete adapter —
`internal/harness/claudecode`, `internal/harness/cursor`,
`internal/harness/codex`, `internal/harness/mock` — lives in its own
subpackage and imports the base `harness` package for the interface. The
base package cannot import them back (that would be an import cycle), which
is why the one place that constructs the always-on trio —
`internal/harness/defaultset`'s `New` — is its own small package rather
than living inside `harness` itself: `harness.Default` is a generic,
adapter-agnostic "register these and collect their names" helper, and
`defaultset.New` is the one canonical call to it that both `cmd/worker`'s
real startup path and `defaultset`'s own `KnownHarnesses` coverage test
share, so the two can't drift into registering different sets. The mock
harness's registration stays in `cmd/worker` itself, conditioned on
`$TBOT_MOCK_SCRIPT`, because that env-var handling is worker-startup
policy, not part of the canonical construction.

**`internal/extract`** is its own package, separate from `activities`,
because it has a narrower and more stable job than "validate an agent's
output": it only unwraps whatever shape a CLI's stdout came in (a bare JSON
object, one fenced in a markdown code block, or a wrapper object like
`claude`'s with the real envelope buried in a string field) down to the
envelope object itself. That parsing logic has nothing to do with JSON
Schema, activities, or Temporal, and both `internal/activities` and, in
principle, a future harness adapter's own tests could use it directly — so
it has no dependencies beyond the standard library, keeping it reusable and
trivially unit-testable in isolation.

The rule of thumb across all of this: `config` is imported by everyone,
`harness` is imported by its adapters and by `activities`, `activities` is
imported by `workflow`, and `workflow` is imported by the `cmd/*` binaries
that wire a worker or starter together. Nothing flows the other way.

## The state machine

A `Run` starts at `Config.Start` and, on each turn, invokes that turn's
agent, validates its response, and looks up the `Edge` governing the
response's status.

**Edge resolution** (`internal/workflow/edges.go`) is a two-tier lookup: an
edge with an exact match on `(agent, status)` always wins over a wildcard
edge matching `("*", status)`. Layer-2 config validation guarantees no two
edges share the same `(From, On)` pair, so there's never a tie to break
within a tier, and no wildcard can ever shadow a status an agent explicitly
handles. If **no edge** — exact or wildcard — matches the emitted
`(agent, status)` pair, that status is terminal: the run ends right there,
with outcome `COMPLETED` unless the status was `FAILED`, in which case the
outcome is `FAILED` too.

**The five statuses** an envelope's `status` field can hold are
`COMPLETED`, `FAILED`, `NEED_INFO`, `TESTED`, and `BUG_DETECTED`
(`config.KnownStatuses`). They're agent-facing vocabulary, not
run-outcome vocabulary — a config is free to route any of them anywhere
(including back to the same agent, via a `loop: true` edge), or to leave
one of them with no edge at all, making it terminal for that agent.

**The four outcomes** a `Run` can end with are `COMPLETED`, `FAILED`,
`BUDGET_EXHAUSTED`, and `ESCALATED`:

- `COMPLETED` / `FAILED`: a terminal status was reached (no edge matched),
  as above — or a `loop: true` edge governed by `budgets.critic_loop_max`
  ran out of iterations mid-run, in which case the outcome is
  `BUDGET_EXHAUSTED` instead, carrying whatever status triggered the last
  traversal.
- `ESCALATED`: an edge routed to `"human"` (see below), and no
  `human-answer` signal arrived within `budgets.need_info_timeout`.

An edge whose `To` is `"human"` is special-cased in the interpreter, not
resolved like a normal agent transition: the workflow parks
(`State.Phase` becomes `"waiting_human"`), starts a Temporal timer for
`need_info_timeout`, and races it against the `human-answer` signal channel
with a `workflow.Selector`. If the signal wins, the same agent that emitted
the pausing status (never the wildcard edge's literal `"*"` `From`) is
re-invoked with the answer threaded through `PromptParams.HumanAnswer` — it
is not resumed mid-thought, since there is no "mid-thought" to resume; it's
a fresh CLI invocation with the answer added to its prompt. If the timer
wins, the run ends `ESCALATED`.

## The two retry mechanisms — don't confuse them

There are two mechanisms in tbot that both retry something, and they exist
for entirely different reasons:

**Validation-retry** (`runner.runAgentWithRetries`'s `for` loop, in workflow
code) re-invokes the *same agent* when its output fails
`ValidateOutput` — extraction failure or a JSON Schema violation — feeding
the validation errors back into the next prompt via
`PromptParams.ValidationError`, so the agent gets a chance to correct its
own mistake. It is bounded by `budgets.validation_retry_max`; exceeding it
ends the run `FAILED`. This is a plain workflow-level loop, entirely
deterministic and replay-safe, with no Temporal machinery behind it beyond
the ordinary activity calls it makes each iteration.

**Temporal's activity `RetryPolicy`** (`MaximumAttempts: 3`, attached via
`workflow.WithActivityOptions` to every activity call the workflow makes) is
infrastructure-level: it exists for transient failures like a worker crash
mid-activity, a gRPC blip talking to the harness process, or a momentary
disk hiccup — failures that have nothing to do with what the agent said.

The distinction matters because of what each one costs. Temporal's
`RetryPolicy` retrying a `RunAgent` activity **re-invokes the underlying
CLI** — `claude`, `cursor-agent`, whatever harness is configured — from
scratch. That is a paid API call, not a free retry. This is an accepted
cost of using Temporal's crash-recovery guarantees for a workflow that
happens to wrap paid CLIs, not an oversight; it's called out here so nobody
building on tbot is surprised by a bill for a "retry" they didn't
authorize semantically. In practice this should be rare — the retry only
fires on genuine activity failures (a worker dying mid-call, a
`context.Deadline` blowout), not on every invocation — but it's not zero,
and `MaximumAttempts: 3` bounds it rather than eliminating it.

## Determinism rules

Workflow code (`internal/workflow`) must be deterministic because Temporal
recovers a workflow's in-memory state after a crash not by snapshotting it,
but by **replaying its history**: re-executing the same workflow function
from the top, feeding it the recorded results of every activity, timer, and
signal it already saw, and trusting that the function will make the exact
same decisions it made the first time up to the point where it's caught up.
If the function's logic can diverge between the original run and a replay
given the same inputs, replay produces a different state than the one that
actually existed, and Temporal detects that as a nondeterminism error (or
worse, silently corrupts state if it doesn't detect it).

Concretely, that rules out, inside `internal/workflow`:

- **`time.Now()`** (or any wall-clock read) — replay must see the same
  "current time" it saw originally; use `workflow.Now(ctx)` instead where a
  workflow genuinely needs the time (none of tbot's interpreter code
  currently does).
- **Goroutines** started with the `go` keyword, or any other unmanaged
  concurrency — Temporal's own `workflow.Context`-based coroutines and
  `workflow.Selector` are the replay-safe substitute, used for the
  human-answer/timeout race.
- **I/O of any kind** — reading a file, invoking a CLI, hitting the
  network. All of that is an activity, which Temporal records the result
  of once and replays verbatim rather than re-executing.
- **Map-order dependence** — Go map iteration order is randomized per
  process, so a workflow decision that depended on it could differ between
  the original execution and a replay in a different process.
  `internal/workflow` never iterates `Config.Agents` or `Config.Edges` (both
  a map and a slice respectively) in a way whose *order* affects the
  decision made; `resolveEdge`'s "exact beats wildcard" tie-break is
  specifically written so scanning `cfg.Edges` in any order gives the same
  answer.

This is also why `workflow.Run` computes `shortRunID` once, from
`workflow.GetInfo(ctx).WorkflowExecution.RunID` — a value Temporal fixes at
workflow start and replays identically — rather than deriving anything
timing- or randomness-dependent per activity call.

## Worktrees and branches

When a run supplies `RunInput.RepoPath`, every agent turn gets its own git
worktree and branch, managed by `internal/worktree` and exposed to the
workflow as the `PrepareWorktree`/`CleanupWorktrees` activities.

**Naming**: an agent's branch is `tbot/<short-run-id>/<agent>`, and its
worktree lives at `<RepoPath>/.tbot/worktrees/<short-run-id>/<agent>`. Both
are keyed by `shortRunID` (the first 8 characters of the Temporal run ID),
computed once in workflow code and threaded through activity inputs as
plain data — never recomputed inside an activity, since a shorter ID is
just as replay-safe as the full one and easier to read in a path.

**The base-ref chain**: each agent's worktree is prepared with `BaseRef` set
to the *previous* agent's branch (`runner.lastBranch`), so a downstream
agent — a tester, say — sees the upstream agent's commits by starting its
own branch from them. The very first agent in a run has an empty `BaseRef`,
meaning its worktree starts from the repository's current `HEAD`.

**Caveat: `lastBranch` tracks recency, not graph structure.** `lastBranch`
is a single value on `runner`, overwritten by every `PrepareWorktree` call.
So a given agent's `BaseRef` is whichever agent was prepared *most
recently*, not necessarily that agent's predecessor in the config's edge
graph. For a strictly linear sequence of agents (including the shipped
two-agent coder→tester critic loop, where the loop-back always re-enters at
the agent that was just prepared) the two coincide at every step and
nothing is observably wrong. They can diverge once a run has three or more
agents, or a loop-back that skips an agent: the skipped agent's branch is
what a naive reading of "predecessor" would expect, but `lastBranch` instead
carries whatever the *last-prepared* agent was, which can be a different
node entirely. This is the design as shipped, not a bug to fix — see
`internal/workflow/run_test.go`'s
`TestRun_LoopBackBaseRefFollowsMostRecentlyPrepared`, which pins down the
current behavior for a tester→coder loop-back.

**Idempotent reuse with refresh-on-reuse**: `Prepare` is idempotent on
*identity* — a second call for the same `(run, agent)` reuses the same
worktree path and branch rather than recreating them, which matters both
for a Temporal activity retry (infrastructure-level, see above) and for an
agent's second turn in a critic loop. It is deliberately **not** idempotent
on *content*: when reusing an existing worktree and the caller's `BaseRef`
is non-empty, `Prepare` fast-forwards the agent's branch onto that
`BaseRef` (`git merge --ff-only`) before handing the worktree back, erroring
out rather than merging if the branch has diverged from it. This was a
deliberate late addition, not the original design: a pure identity-only
reuse (never touching the branch's content on a repeat visit) meant a
critic loop's tester kept re-testing the exact code it saw on its *first*
turn — the coder's fixes on the intervening turn never made it into the
tester's worktree, because reuse short-circuited before any refresh could
happen. Fast-forwarding on reuse fixes that; a genuinely diverged branch
(the agent made its own commits that conflict with the new base) is a hard
error rather than something `Prepare` silently discards or forces past.

**Cleanup keeps branches**: `CleanupWorktrees`, called once per run at every
terminal outcome, removes the worktree directories and prunes git's
worktree metadata, but never deletes the branches themselves. A run's
branches *are* its `branch`-typed artifacts (see below) — that's the whole
reason `PublishArtifact` can let them pass through unrewritten while `diff`
and `report` refs, which point at files inside the doomed worktree, have to
be copied out before cleanup happens.

## Artifacts

Every agent invocation's raw harness output is written to
`<ArtifactsDir>/<run-id>/<agent>-<invocation>.raw.json`
(`internal/activities/run_agent.go`'s `writeRaw`), where `ArtifactsDir`
defaults to `artifacts` (relative to the worker's working directory) or
`$TBOT_ARTIFACTS_DIR` when set (`activities.DefaultArtifactsDir`). That
layout is unconditional and existed before this task; what `PublishArtifact`
adds is a second, curated tier above it.

An agent's envelope can name `ArtifactRef`s of three types — `branch`,
`diff`, `report` — and only the latter two are files that live inside the
agent's worktree, which is disposable: `CleanupWorktrees` deletes it at the
end of the run. Left alone, a `diff` or `report` ref would point at a path
that no longer exists by the time anyone reads the final `RunResult`.
`PublishArtifact` runs once per agent turn, right after that turn's output
validates and before the workflow routes on its status, and:

- passes `branch` refs through untouched (nothing to rescue — the branch
  outlives cleanup by design, see above);
- copies each `diff`/`report` ref's file to
  `<ArtifactsDir>/<run-id>/<agent>-<basename>` and rewrites the ref to that
  new absolute path;
- leaves a ref that names a nonexistent file, that escapes the agent's
  workdir (a `..` traversal or an absolute path elsewhere — the ref text is
  agent output, and agent output is not trusted input), or whose `Type`
  tbot doesn't recognize, unchanged and records why in the activity
  result's `Skipped` list, rather than failing the whole run over one bad
  ref.

The workflow uses the *rewritten* artifacts from that point on, so the
`RunResult` a run finally returns — and everything the starter prints —
reflects files that will still exist after the worktrees are gone.

## Known constraints

**Absolute paths in payloads mean worker and starter must share a
filesystem.** `config.Load` (called only by the starter) resolves every
agent's `prompt_template` to an absolute path *on the machine running the
starter*, and that absolute path travels as workflow input all the way to
the worker's `RunAgent` activity, which opens it with a plain
`os.ReadFile`. If the worker runs on a different machine or container
without that same path mounted, the failure is an opaque activity error
with no explanation at the Temporal layer. (`response_schema` is looser —
the worker only ever uses its base name to look up an embedded schema, so
the file need not exist on the worker at all — but `prompt_template` is a
hard requirement today.)

**The heartbeat + process-group kill** exists to stop orphaned CLI
processes from surviving a killed worker. `RunAgent` records a heartbeat
every 30 seconds while its harness runs, paired with a 1-minute
`HeartbeatTimeout` on the workflow side, so Temporal notices a wedged
worker well before its `StartToCloseTimeout` would otherwise expire. On the
process side, `harness.RunProcess` starts every CLI in its own process
group (`Setpgid`), so a timeout or context cancellation can `SIGKILL` the
entire group — the CLI itself and anything it shelled out to — rather than
only the direct child, which would otherwise leave subprocesses running
after the parent is gone.

**The headless full-auto flags.** Both real harness adapters run their CLI
with every interactive approval prompt disabled, because there is no human
at a keyboard in a Temporal-driven run to click "allow": `claude-code` uses
`--dangerously-skip-permissions`; `cursor` uses `--trust --force` together
(`--trust` trusts the workspace without prompting, `--force` allows
commands unless explicitly denied). Both mean the agent can read, write,
and delete files and run arbitrary shell commands in its working directory
with zero per-action confirmation. That's only acceptable because the
working directory is always a disposable per-agent git worktree, never a
shared checkout or anything outside it — the same worktree isolation that
motivates keeping the actual repository's `HEAD` untouched by any agent's
mistakes.

## Known gaps

**Both real adapters' wrapper shapes are now verified live.**
`claude-code`'s was confirmed by a direct probe: the CLI's JSON output is a
flat object with no top-level `status` field, whose `result` field is a
plain, unfenced JSON string containing the agent's actual envelope —
exactly the shape `internal/extract`'s "no status key, but a string result
key: recurse" rule targets. `cursor`'s was originally implemented from
`cursor-agent --help` alone (the CLI was unauthenticated on the
development machine at the time) and carried an explicit UNVERIFIED label
until 2026-08-10, when dogfood run `tbot-1786294936857108000` invoked the
real, authenticated `cursor-agent` (2026.07.09-a3815c0) twice with zero
validation retries. The observed wrapper is structurally the same family
as `claude-code`'s: a flat object with no top-level `status` key (keys:
`type`, `subtype`, `is_error`, `result`, `session_id`, `request_id`,
`usage`, `duration_ms`, `duration_api_ms`) whose string `result` field
carried free-form progress prose followed by the JSON envelope — which
`extract` dug out without a retry. The adapter's test fixture
(`internal/harness/cursor/cursor_test.go`, `verifiedWrapperFixture`) now
mirrors that observed shape, prose prefix included. If a future
cursor-agent version changes the shape, the failure mode remains contained
rather than silent: `Run` hands back raw stdout unconditionally, so a
mismatch surfaces as an `extract`/`ValidateOutput` failure the workflow's
validation-retry loop reports back to the agent.

**`codex` is a stub.** `config.KnownHarnesses` lists it, so a config naming
`harness: "codex"` loads and validates cleanly, and `internal/harness/codex`
registers under that name at worker startup — but its `Run` always returns
an error naming the agent that selected it. There is no real Codex CLI
adapter yet.

**The crash-resume property, however, is not a gap — it was verified
live**, not just implemented against a spec: a worker was killed mid-`RunAgent`
activity, and after restarting, the run completed with the full event
history showing exactly one `ActivityTaskCompleted` per activity that had
already finished before the kill, plus one for the activity that was
in-flight at the time — resumed by the new worker, not re-run from scratch.
See the README's crash-resume demo for the exact reproduction.
