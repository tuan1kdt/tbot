# tbot

Config-driven multi-agent orchestration engine on Temporal (Go).

tbot interprets a declarative JSON workflow config — agents with roles, typed
response schemas, state-machine edges, iteration budgets, human-in-the-loop
signals — and coordinates AI coding agents as a durable Temporal workflow
that survives crashes and resumes exactly where it left off. See
[`docs/architecture.md`](docs/architecture.md) for the full design: the
layers, the state machine, the two retry mechanisms, determinism rules,
worktrees, and artifacts.

**What works today:** the config loader and its two-layer validation; the
workflow interpreter (state machine, validation-retry, critic-loop and
need-info budgets, `GetState` query); the `mock` harness (scripted, no CLI
or API key needed) and both real harnesses — **`claude-code`**, whose output
shape was confirmed against live `claude` invocations (the single-object
`--output-format json` shape, and on 2026-08-11 the NDJSON
`--output-format stream-json --verbose` shape it is invoked with today), and
**`cursor`**, invoked today with `--output-format stream-json` whose NDJSON
shape was confirmed live on 2026-08-11 (`cursor-agent` 2026.08.04-aaa8809;
see `docs/design/cursor-stream/PROBE.md`); the older flat `--output-format
json` wrapper remains historically verified by the 2026-08-10 dogfood run
(zero validation retries — see "Known gaps" for that wrapper's key set);
per-agent git worktrees with branch-chaining and cleanup;
`PublishArtifact`, which copies an agent's `diff`/`report` artifacts out of
its worktree before cleanup so they survive the run;
worker/starter/signal CLIs; a minimal web UI embedded in the worker
(run list, run detail with live `GetState`, artifacts, a live output panel
that tails the running agent's stdout, and an answer form for paused runs —
live-verified end-to-end against the mock harness, except the per-agent
heartbeat status line, see "Live agent output" below); and a
live-verified crash-resume property (a killed worker resumes a run with no
duplicated work) plus a live-verified `NEED_INFO` human-in-the-loop
pause/resume/escalate cycle.

**What doesn't (yet):** the **`codex`** harness is a registered stub only:
`config.KnownHarnesses` lists it and a config naming it loads fine, but
running it always returns "not implemented". Cost accounting and the
`budgets.cost_max_usd` cap (see "Budgets" below) are implemented and
unit-tested but **never exercised against a live CLI**, they cover USD cost
for `claude-code` only, and the starter's end-of-run summary does not print
the figure — it is visible in the `GetState` query, the final `RunResult`, and
the web UI's run-detail page. **Fan-out/join edges** (`edges[].fanout`, see
the dedicated section below) are implemented and unit-tested against the mock
harness and Temporal's `testsuite` but **never exercised with two real CLIs
running concurrently** — spec-implemented, UNVERIFIED LIVE.

## Prerequisites

- Go 1.26.1 or later.
- The `temporal` CLI on `PATH` (provides the dev server: `temporal server
  start-dev`). No Docker needed.

## Constraint: worker and starter must share a filesystem

`config.Load` (called only by the starter) resolves each agent's
`prompt_template` and `response_schema` to **absolute paths on the machine
running the starter**, and stores those absolute paths in the `Config` value
passed as workflow input. This constraint applies fully to `prompt_template`,
but only partly to `response_schema` — the two are handled differently once
they reach the worker:

- `prompt_template`: the worker's `RunAgent` activity opens that exact
  absolute path with `os.ReadFile` (`internal/activities/run_agent.go`,
  `renderPrompt`) to render the prompt. This file **must exist at that same
  absolute path on the worker's machine**.
- `response_schema`: the worker's `ValidateOutput` activity never reads the
  resolved path from disk. It takes only `filepath.Base` of it (e.g.
  `"coder.json"`) and looks that name up in the schemas compiled into the
  worker binary (`internal/activities/validate_output.go`, `resolveSchema`).
  The file need not exist on the worker at all — only its base name has to
  match one of the embedded response schemas.

So in practice the hard requirement is on prompt templates: the worker and
starter must run on the same machine, or on machines that mount an identical
filesystem layout at the prompt template paths (e.g. a shared volume mounted
at the same mount point). Splitting them across unrelated hosts or
containers — the starter resolving
`/Users/alice/tbot/examples/prompts/coder.md` and a worker container that has
no such path — fails with an opaque activity error such as `read prompt
template ...: no such file or directory`, with nothing at the Temporal layer
to explain why. The quickstart and crash-resume demo below both run the
worker and starter from the same repo checkout, which satisfies this
constraint trivially; keep that setup (or an equivalent shared filesystem for
prompt templates) until a later task addresses distributing config files
independently of the filesystem.

## Environment variables

Both `cmd/worker` and `cmd/starter` read `$TEMPORAL_ADDRESS` (default
`localhost:7233`) to dial the Temporal server. In addition:

- `TBOT_MOCK_SCRIPT` (worker only): path to a mock harness script (see
  `examples/critic-loop.mock.json`). When set, the worker loads it and
  registers the `mock` harness *in addition to* the default set below; a
  set-but-unloadable path is a fatal startup error. When unset, only the
  default set registers.

  The worker always registers three harnesses unconditionally
  (`internal/harness/defaultset`), independent of any runtime
  configuration: `claude-code` and `cursor` (the two real, CLI-backed
  adapters) plus `codex`, which is a registered stub — a config naming it
  loads fine, but running it always returns "not implemented". None of the
  three need configuration to register; a missing `claude` or `cursor-agent`
  binary on `PATH` only surfaces as an activity error the first time a run
  actually invokes it.
- `TBOT_ARTIFACTS_DIR` (worker only): root directory for raw agent output.
  Defaults to `artifacts` (relative to the worker's working directory).
- `TBOT_UI_ADDR` (worker only): listen address for the embedded web UI.
  Defaults to `127.0.0.1:8484` — loopback-only on purpose, because the UI's
  signal endpoint is unauthenticated. If the address can't be bound (e.g. a
  second worker is already serving it), the worker logs the error and keeps
  running without the UI.

### The real harnesses run fully unattended

Both real harness adapters invoke their CLI with every interactive
tool-use approval prompt disabled, because headless orchestration under
Temporal has no human at a keyboard to click "allow" for a workflow
activity:

- `claude-code` (`internal/harness/claudecode`) invokes `claude` with
  `--dangerously-skip-permissions`.
- `cursor` (`internal/harness/cursor`) invokes `cursor-agent` with
  `--trust --force` together — `--trust` trusts the workspace without
  prompting, `--force` allows commands unless explicitly denied.

Either way, it means an invocation can read, write, and delete files and
run arbitrary shell commands inside its worktree with no per-action
confirmation. That is only acceptable because each agent invocation runs
inside its own disposable per-agent git worktree (from Task 8), never a
shared checkout or anything outside it.

### Choosing a model per agent (optional)

An agent may name the model its harness should run:

```json
"agents": {
  "coder":  {"harness": "claude-code", "prompt_template": "prompts/coder.md",  "response_schema": "coder.json", "model": "opus"},
  "tester": {"harness": "cursor",      "prompt_template": "prompts/tester.md", "response_schema": "tester.json"}
}
```

`model` is optional and per agent, so one workflow can put an expensive model
on the agent that writes code and a cheaper one on the agent that reviews it.
The value is passed to the CLI verbatim as `--model <value>` — it is the
**CLI's** vocabulary, not tbot's (`claude --model opus` /
`cursor-agent --model gpt-5`; `claude --help` and `cursor-agent models` list
what each accepts). tbot does not validate the name against a list: those
names change without tbot changing, and an unknown one fails at the CLI with
the CLI's own error.

Omitting the key — the shape of every config written before this field
existed — leaves the flag off the argv entirely, so the CLI picks its own
default, exactly as every run did before. An explicit `"model": ""` is a
config error, not a way to spell "the default".

Harnesses with no model concept ignore it: `mock` is scripted, and `codex` is
a stub that never runs. **Unverified live:** the flag's argv position is
unit-tested for both real adapters, but no dogfood run has yet driven a
config-selected model through a real CLI.

## Budgets

A config's `budgets` block bounds how long a run may go on, how many times it
may retry, and how much it may spend. Every key is validated twice before a
workflow starts (layer-1 JSON Schema, then `config.Validate`):

| Key | Type | Required? | What it bounds |
|---|---|---|---|
| `critic_loop_max` | integer | yes | traversals of `loop: true` edges; exhausting it ends the run `BUDGET_EXHAUSTED` |
| `validation_retry_max` | integer | yes | re-invocations of one agent after an unusable/invalid response; exceeding it ends the run `FAILED` |
| `need_info_timeout` | Go duration | yes | how long a run parked on `"human"` waits for an answer before ending `ESCALATED` |
| `signal_timeout` | Go duration | required if an edge sets `signal` | how long a run parked on an external signal waits before ending `ESCALATED` |
| `cost_max_usd` | number, must be > 0 when written | no | accounted USD spend; reaching it ends the run `BUDGET_EXHAUSTED` |

### `budgets.cost_max_usd`

Set it to stop a run that has cost too much:

```json
"budgets": {
  "critic_loop_max": 3,
  "validation_retry_max": 2,
  "need_info_timeout": "30m",
  "cost_max_usd": 5.0
}
```

Omit the key to disable the cap. Writing `"cost_max_usd": 0` is rejected by
the schema — "disabled" is expressed by leaving the key out, not by writing a
zero that would read as a $0 limit. No shipped example config sets it.

**Accounted cost is only what a harness itself reported.** tbot reads the USD
figure a CLI prints on its own output wrapper (`total_cost_usd`) — for
`claude-code`'s NDJSON output (see "Live agent output"), the one on the final
`{"type":"result",…}` line, which is cumulative for that invocation. It never
converts tokens to dollars, has no price table, and has no per-model breakdown
— so a harness that reports no cost contributes nothing to the total, and an
absent cost is never read as a real `$0.00`. An invocation whose stream was
cut short before its result line (a killed CLI, a crashed worker) reports
cost *unknown*, never a fabricated `$0`.

That has a consequence worth stating plainly, because it decides whether this
budget protects you at all:

- **`claude-code` reports a USD cost** (`total_cost_usd` on its output
  wrapper), so its turns are capped.
- **`cursor` reports no cost field of any kind.** A cursor-only run with
  `cost_max_usd` set **runs to completion regardless of spend** — the cap
  cannot fire. The same is true of `codex` and `mock`.
- **A mixed run is capped only over its `claude-code` turns.** A
  coder=`cursor` / tester=`claude-code` config trips the budget on the
  tester's spend alone; the coder's spend is invisible to it.

Nothing at runtime tells you *how much* of a mixed run's spend went
unaccounted: tbot reports the total it knows about and whether anything was
reported at all (`CostKnown`), not a per-invocation tally of what wasn't. Read
the list of harnesses in the config to know how much of the run the figure can
possibly cover.

**Enforcement is post-hoc.** Cost is only known after a CLI has already been
paid for, so the cap stops the *next* agent turn, never the one in flight.
Because the check sits outside the validation-retry loop, a single agent turn
can overshoot by up to `validation_retry_max + 1` invocations. Accounted cost
also understates real spend structurally: when Temporal retries a `RunAgent`
activity (`MaximumAttempts: 3`, infrastructure failures only), only the
successful attempt's output is recorded, so the failed attempts are paid for
and unaccounted.

**`BUDGET_EXHAUSTED` now has two causes** — `critic_loop_max` and
`cost_max_usd`. They are told apart by `RunResult.Message`: the cost path
fills it in (`cost budget exhausted: $… accounted >= budgets.cost_max_usd
$…`) and carries the last envelope's artifacts; the loop path leaves the
message empty.

### Token counts are not tracked

Both real harnesses report token counts; tbot deliberately ignores them. The
buckets are not comparable between harnesses — on real recorded runs
`claude-code`'s `input_tokens` counted only uncached prompt tokens (8–30) while
`cursor`'s `inputTokens` counted the whole prompt volume (54,921–101,024) — so
there is no token budget, and no honest single number to display. "How many
tokens did this run use?" is a question tbot does not answer; read the raw
artifacts for that.

The `mock` harness reports no cost either, so a `make worker-mock` run
legitimately shows cost as *unknown* — not as zero — and there is no mock demo
of the cost cap.

### Where to see the number

- `temporal workflow query -w <id> --type GetState` while the run is open:
  `CostUSD` and `CostKnown`.
- The final `RunResult` (what the starter blocks on) carries the same two on
  every outcome — that is what keeps the figure from vanishing when a run
  closes. The starter prints the outcome and message but **not** the cost.
- The web UI's run-detail page: one cost line in the live-state panel and the
  same line in the closed-run result panel. A cost no harness reported shows
  as `unknown`, never `0`.

### What is verified, and what isn't

- **Verified against real recorded output:** the wrapper shape the figure is
  read from. Across this repo's own `artifacts/` directory, all 6 real
  `claude-code` invocations carry a top-level `total_cost_usd` ($0.81–$1.98
  each), and all 4 real `cursor` invocations have — confirmed by byte-level
  grep — no occurrence of "cost" anywhere in the output. The parser's test
  fixtures are trimmed copies of two of those files (prose in `result`
  shortened, every cost key verbatim), covering both the compact and the
  pretty-printed `claude-code` layout.
- **Not verified live:** everything downstream of that — accumulation, the
  `cost_max_usd` gate, the query/result fields, the UI row. All of it is
  covered by unit and Temporal `testsuite` tests only. No live run has ever
  been made with a cost budget set, so the numbers a real capped
  `claude-code` run produces are unobserved, and the cursor path has no cost
  field to verify in the first place.
- **Not tested at all:** the browser-side rendering of the cost line. The Go
  tests cover the JSON the page is served; the page's own JavaScript has no
  test runtime here, so what it draws from that JSON has only ever been
  checked by reading it.

## Quickstart

The example run uses the scripted mock harness, so no real agent CLI or API
key is required. In three terminals, from the repo root:

**Terminal 1 — start the Temporal dev server:**

```
make dev-server
```

This starts a local Temporal server on `localhost:7233` (UI at
`http://localhost:8233`), persisting state to `.temporal/dev.db` (gitignored).

**Terminal 2 — start the worker, wired to the scripted mock harness:**

```
make worker-mock
```

This registers the `mock` harness (loaded from
`examples/critic-loop.mock.json`), the workflow interpreter, and the
`RunAgent`/`ValidateOutput` activities, then serves the `tbot` task queue.
It also serves tbot's own web UI at `http://127.0.0.1:8484` — a run list,
per-run detail (live state, result, artifacts, a live workflow graph with
agents, edges, and loop counts, and a live output panel tailing the running
agent's stdout — see "Live agent output"), and an answer box for runs paused
on `NEED_INFO` or an external signal.

**Terminal 3 — run the example workflow:**

```
make run-example
```

This loads `examples/critic-loop.json`, starts a workflow run, prints the
workflow ID/run ID and a ready-to-paste query command, then blocks until the
run completes and prints the result. A successful run prints outcome
`COMPLETED`, final agent `tester`, final status `TESTED`, and exits 0; any
other outcome exits non-zero.

**While the run is in flight**, paste the command the starter printed to
inspect live state:

```
temporal workflow query -w <printed-workflow-id> --type GetState
```

This returns the current agent, phase, per-agent invocation counts, loop
counters, and the run's accounted spend (`CostUSD`, `CostKnown` — see
"Budgets") — useful for watching the coder/tester critic loop progress before
it completes. Under the mock harness the cost is 0 with `CostKnown` false,
which means *unknown*, not zero.

**Where artifacts land:** each agent invocation's raw output is written to
`artifacts/<temporal-run-id>/<agent>-<invocation>.raw.json` (the directory
name is the Temporal *run* ID printed by the starter, not the workflow ID).
For the example config that means four files once the run completes:
`coder-0.raw.json`, `tester-0.raw.json`, `coder-1.raw.json`,
`tester-1.raw.json`. Beside each of them is a
`<agent>-<invocation>.stream.jsonl` holding that invocation's **full** stdout,
written *while* the agent runs rather than after it finishes — that is what
the UI's live output panel tails (see "Live agent output"). The `.raw.json`
beside it holds only the final `"type":"result"` line of that stream (the
whole file, unchanged, for harnesses that print a single object), so a long
transcript is stored once rather than twice. `artifacts/` is gitignored.

If an agent's envelope names `diff` or `report` artifacts (files inside its
worktree), the `PublishArtifact` activity copies them into
`artifacts/<run-id>/<agent>-<basename>` and rewrites their refs to that path
before the run's worktrees are cleaned up — see "Artifacts" in
[`docs/architecture.md`](docs/architecture.md) for exactly what gets
rewritten, skipped, and why. `branch` artifacts need no such rescue: cleanup
deliberately keeps a run's branches.

## Live agent output

An agent turn can take half an hour (`StartToCloseTimeout` is 30 minutes).
The run-detail page used to show nothing at all for that whole time. Two
things now fill the gap, and they are worth telling apart because they update
at wildly different rates.

**The live output panel** is the transcript. Every agent invocation's stdout
is written incrementally to
`artifacts/<run-id>/<agent>-<invocation>.stream.jsonl`, and the run-detail
page tails that file (through the ordinary artifact endpoint, using HTTP
`Range` requests on the existing 2-second poll — no new endpoint, no
WebSocket). Each line is digested to one row: `Read(main.go)`,
`Bash(go test ./...)`, a snippet of what the model said, the final
`result · $0.1794`. One tab per agent currently running; a "raw" link opens
the untouched file. The panel is hidden entirely when a run has no stream
files, so nothing about older runs looks different.

**The status line** is a pointer, not a transcript: one row per in-flight
agent in the live-state panel, reading e.g. `agent · coder    Edit(src/foo.go)
· 41 events · 73s`. It rides on the activity's Temporal heartbeat, and
Temporal throttles heartbeats to roughly 80% of the 1-minute
`HeartbeatTimeout` — so it refreshes about **every 48 seconds by design**.
That is a status line, not a stream; the panel above is where the detail is.
The page only flags a gap as `(stale)` after 90 seconds, because ~48 is
normal.

**No new configuration.** This added no config field, no per-agent `stream`
flag, and no environment variable — do not go looking for a knob to turn it
on. `claude-code` is simply always invoked with `--output-format stream-json
--verbose` now; `cursor` with `--output-format stream-json` (no `--verbose`,
no `--stream-partial-output`).

**Try it with no CLI and no API cost:** `make worker-mock` plus
`make run-example`. `examples/critic-loop.mock.json` scripts each step's
`chunks` (realistic `system/init`, `tool_use` and assistant-text lines) with
a `chunk_delay_ms` between them, and the mock's final wrapper line is a real
`"type":"result"` event — so the stream file is written a line at a time,
ending the way a real `claude-code` stream ends, which is what the panel is
designed to render incrementally. (Designed to: see below for what has and
has not actually been watched.)

### What is verified, and what isn't

- **Live-verified (2026-08-11 probe):** the `claude-code` stream shape itself.
  `claude -p … --output-format stream-json --verbose` emits NDJSON, one JSON
  object per line, ending in a `{"type":"result",…}` line carrying the same
  `result`, `session_id` and `total_cost_usd` fields the old single-object
  output did. That final line is what tbot parses for the envelope, the
  session ID and the accounted cost.
- **Spec-implemented, UNVERIFIED LIVE:** the heartbeat status line, end to
  end. Heartbeat details → `DescribeWorkflowExecution` → the rendered row is
  exercised only by Go tests with fake Temporal responses. No browser has
  watched it against a real worker, and the ~48s cadence is Temporal's
  documented throttle rather than something measured here.
- **Half-verified: the live output panel itself.** Its *server* side is
  covered by Go tests — the stream file's path and contents, and the `Range`
  responses (206, the degenerate 206 an empty file returns, 416, 404) the
  browser polls for. Its *browser* side is not: this repo has no JavaScript
  test runtime, so the tailing, the line digest and the rows it draws have
  only ever been read, never executed, and no browser has been pointed at a
  running worker to watch a panel fill in. Within that digest, the event
  shapes the 2026-08-11 probe observed (`system`, assistant text,
  `rate_limit_event`, `result`) are live-verified; the `tool_use` and
  `tool_result` rendering is a defensive guess that degrades to a blank row
  if wrong.
- **Live-verified (2026-08-11 probe):** the `cursor` stream-json stdout
  shape (`cursor-agent` 2026.08.04-aaa8809). NDJSON for both
  `cursor-grok-4.5-high` and `gpt-5.6-sol-high`, one terminal
  `{"type":"result",…}` matching the flat json wrapper (`result` string,
  `session_id`, `usage`; still no `total_cost_usd`). Evidence:
  `docs/design/cursor-stream/PROBE.md`. An end-to-end tbot run proving
  `.stream.jsonl` grows mid-turn was not part of that probe.
- **Worth knowing:** stream files are unrotated and uncapped, so a long
  `claude-code` turn can leave megabytes per invocation in `artifacts/` — how
  many megabytes is *unmeasured*, since the probe that verified the shape
  printed one word. Cursor's trivial `OK` probes were 849–1588 bytes.

## Human-in-the-loop (NEED_INFO)

An agent that needs clarification from a human asks for it the same way it
reports any other result: it returns an envelope with `status: "NEED_INFO"`
and the question in `message`. `examples/critic-loop.json` already has a
wildcard edge for this — `{"from": "*", "on": "NEED_INFO", "to": "human"}` —
so any agent emitting `NEED_INFO` parks the run, with no config change
needed.

**How the run behaves:** once the edge routes to `"human"`, the workflow
pauses. `temporal workflow query -w <id> --type GetState` reports
`"Phase": "waiting_human"` and `"CurrentAgent"` set to the agent that asked.
The question itself isn't in `GetState` — it's in that agent's raw artifact
file, `artifacts/<run-id>/<agent>-<invocation>.raw.json`.

**How to answer:**

```
make signal WORKFLOW_ID=<id> ANSWER="start at 1"
```

or the raw form:

```
go run ./cmd/signal -w <id> -answer "start at 1"
```

Both deliver the answer via the `workflow.HumanAnswerSignal` ("human-answer")
signal.

**What happens next:** the agent that asked gets a fresh CLI invocation (its
next `-<invocation>.raw.json`) either way, but what that invocation does
depends on the harness. If the harness reports sessions, the invocation
resumes the agent's existing CLI session (`--resume <session_id>`) with the
answer delivered as a short follow-up message and the prompt template
skipped — unverified live for the real harnesses (`claude-code`, `cursor`),
exercised only via the mock harness so far. If the harness reports no
session, it's a fresh prompt render with the answer injected via
`Params.HumanAnswer`, as before. Either way, that invocation's envelope
routes normally from there.

**The timeout:** if no answer arrives within `budgets.need_info_timeout`
(`30m` in `examples/critic-loop.json`) the run ends with outcome
`ESCALATED`.

### Reproducing it

`examples/need-info.mock.json` scripts the coder to emit `NEED_INFO` on its
first invocation, then `COMPLETED` on its second (post-answer) invocation.

1. Start the dev server as in the quickstart: `make dev-server`.
2. Start the worker against the NEED_INFO mock script instead of the default:
   `make worker-mock MOCK_SCRIPT=examples/need-info.mock.json`.
3. Start a run: `make run-example`, and note the printed workflow ID. The run
   will not complete — it parks.
4. Confirm the park: `temporal workflow query -w <id> --type GetState` shows
   `"Phase": "waiting_human"` and `"CurrentAgent": "coder"`.
5. Answer it: `make signal WORKFLOW_ID=<id> ANSWER="start at 1"`.
6. The run completes: outcome `COMPLETED`, final agent `tester`, final status
   `TESTED`. `artifacts/<run-id>/coder-1.raw.json` exists alongside
   `coder-0.raw.json` — the coder's second invocation, carrying the answer.

## Fan-out / join edges

**Status: spec-implemented, UNVERIFIED LIVE** — see
[`docs/architecture.md`](docs/architecture.md)'s "Known gaps" before relying
on this. It has run only under the mock harness and Temporal's `testsuite`;
no dogfood run has ever driven two real CLIs concurrently.

An edge may carry a `fanout` list instead of going straight to `to`:

```json
{ "from": "coder", "on": "COMPLETED", "fanout": ["linter", "tester"], "to": "reviewer" }
```

When `coder` reaches `COMPLETED`, `linter` and `tester` each run one turn
concurrently (from a common worktree base, never chained off each other);
once *both* finish, `reviewer` runs as the join, with both results in its
prompt in the order they were declared in `fanout` — never completion order.
Branch agents are forks, not links in the base-ref chain: nothing merges their
commits back, and each new traversal of the same fan-out edge re-points their
worktrees at the advanced common base, discarding commits a branch made in an
earlier round. Write branch agents as read-mostly inspectors (lint, test,
scan) and let the join do any integration.
`examples/fanout.json` (agents) and `examples/fanout.mock.json` (scripted
branch outcomes, including a loop-back that revisits the join) are a
runnable worked example:

```
make worker-mock MOCK_SCRIPT=examples/fanout.mock.json
go run ./cmd/starter -config examples/fanout.json -task "Implement a FizzBuzz CLI and make the tests pass"
```

(`make run-example` is hardcoded to `examples/critic-loop.json`; there is no
`make` target for an arbitrary config yet, hence the direct `go run`.)

v1 **drains, never cancels**: every branch runs to its own completion even
after a sibling has already failed, and a branch that fails in 10 seconds
still waits out a sibling's full 30-minute call. A branch's own `FAILED` or
`NEED_INFO` status ends the run (`FAILED` / `ESCALATED` respectively) without
ever running the join — notably, the wildcard `{"from": "*", "on":
"NEED_INFO", "to": "human"}` edge every shipped example uses does **not**
fire for a branch agent, because branch statuses are never edge-resolved.
`budgets.cost_max_usd` can therefore overshoot by up to N agent turns for an
N-wide fan-out — the branches are never cancelled, but the budget is
re-checked after the barrier, so a fan-out that blows the cap is not billed
for its join too (see "Budgets" above). Validation rejects a config that
nests a fan-out inside a branch, pauses on human/signal inside a branch, or
reuses a branch agent as an ordinary node. A fan-out edge also may not use
`"from": "*"` or set `to` to its own `from`: a fan-out traversal consumes no
loop budget and `loop: true` is forbidden on it, so either shape would be a
single edge that re-forks forever, N+1 paid agent turns per lap. Route the
cycle through the join instead (`{"from": "reviewer", "on": "BUG_DETECTED",
"to": "coder", "loop": true}`, as `examples/fanout.json` does) and
`critic_loop_max` bounds it. See docs/architecture.md's
"Fan-out and join edges" section for the full failure matrix and the
worktree fork model.

## Crash-resume demo

This demonstrates the property that makes Temporal worth using: a worker that
crashes mid-run loses no completed work, and a freshly started worker resumes
the same run to completion.

`examples/critic-loop.mock.json` scripts the tester's second invocation with
a 15-second delay (`delay_ms: 15000`) specifically to give a human time to
kill the worker while that activity is in flight.

### Reproducing it by hand

A human at a keyboard has an easy 15-second window to work with — this is
the primary, recommended way to run the demo:

1. Start the dev server and the mock worker as in the quickstart.
2. Start a run with `make run-example` (or the equivalent `go run
   ./cmd/starter ...` invocation) and note the printed workflow ID.
3. Watch `artifacts/<run-id>/` (`ls artifacts/<run-id>/` or `watch -n0.2 ls
   artifacts/<run-id>/`) until three `.raw.json` files exist (`coder-0`,
   `tester-0`, `coder-1`). At that instant the tester's second invocation has
   just started and is inside its 15-second scripted delay — that is the
   window.
4. In the worker's terminal, immediately press Ctrl-C once (or, from another
   terminal, `pkill -f 'cmd/worker'` to also catch the `go run`-compiled
   child process under `go-build` caches) to kill it before the 15 seconds
   elapse. Either works: the worker's default `WorkerStopTimeout` is `0`, so
   the process exits without waiting for the in-flight activity, abandoning
   it exactly as a hard crash would.

### Reproducing it reliably (scripted)

The two-step "watch, then separately type the kill command" flow above is
easy for a human but was too slow the first two times we scripted it here:
by the time a separate tool call issued the kill, the 15-second delay had
already elapsed and the run had already completed end-to-end, so no crash
was actually induced. What worked was combining detection and kill into one
non-interactive shell loop with no round trip in between, and killing by
process pattern (`pkill -f`) rather than by a captured PID (an earlier
attempt to `kill -9 $PID1 $PID2` from a variable failed silently under zsh,
which — unlike bash — does not word-split an unquoted multi-word variable).
This is the exact script used for the run documented below. It replaces
steps 2-4 above in full — it starts the run itself (step 2), so run it
_instead of_ (not in addition to) manually starting one, or you will launch
a second, independent workflow:

```sh
LOG=/tmp/tbot-starter.log
go run ./cmd/starter -config examples/critic-loop.json \
  -task "Implement a FizzBuzz CLI and make the tests pass" > "$LOG" 2>&1 &

# Wait for the workflow ID and run ID to appear in the starter's output.
until WFID=$(grep -oE 'id=tbot-[0-9]+' "$LOG" | cut -d= -f2) && [ -n "$WFID" ] \
   && RUNID=$(grep -oE 'run_id=[0-9a-f-]+' "$LOG" | cut -d= -f2) && [ -n "$RUNID" ]; do
  sleep 0.05
done
echo "workflow id: $WFID   run id: $RUNID"
DIR="artifacts/$RUNID"

# Poll tightly; kill the instant the third artifact appears, in the same loop.
until [ "$(ls "$DIR" 2>/dev/null | grep -c raw.json)" -ge 3 ]; do
  sleep 0.02
done
pkill -9 -f 'cmd/worker'
pkill -9 -f 'go-build.*/worker$'
echo "killed worker for workflow $WFID (run $RUNID)"
```

`$WFID` is the value the "What to look for" commands below need for `-w
<id>` — Temporal's `-w`/`--workflow-id` flag takes the workflow ID
(`tbot-<nanoseconds>`), not the run ID (`$RUNID`, a UUID); the two are
different identifiers and only the workflow ID is accepted there.

### What to look for

Whichever way you triggered the kill, the aftermath is the same:

1. `temporal workflow describe -w <id>` reports
   `WORKFLOW_EXECUTION_STATUS_RUNNING` with one pending activity
   (`RunAgent`, state `Started`) assigned to the now-dead worker's identity,
   and `temporal workflow query -w <id> --type GetState` fails with
   `no poller seen for task queue recently, worker may be down`.
2. Restart the worker (`make worker-mock`). Within seconds it picks up the
   pending activity task, the tester's second invocation completes, and the
   workflow finishes: `temporal workflow describe` reports
   `WORKFLOW_EXECUTION_STATUS_COMPLETED` with result outcome `COMPLETED`,
   final agent `tester`, final status `TESTED`.
3. `temporal workflow show -w <id>` shows the full event history has
   exactly one `ActivityTaskScheduled`, one `ActivityTaskStarted`, and one
   `ActivityTaskCompleted` for every activity that ran — that invariant,
   not any particular total, is the property crash-resume actually
   guarantees. (The total scales with however many activities run per
   agent invocation, which drifts as activities are added; today that's
   three — `RunAgent`, `ValidateOutput`, `PublishArtifact` — so 12 of each
   across the 4 invocations in this example run. Don't hardcode a count
   when checking your own run.) The activity that was in flight when the
   worker died also completed exactly once, resumed by the new worker
   rather than re-run from scratch. The four `artifacts/<run-id>/*.raw.json`
   files exist with no duplicates.

In the actual run performed for this task, the interrupted activity was
scheduled at `10:57:51Z`, the worker was killed moments later, and the
restarted worker picked the same pending activity back up at `10:58:56Z`
(no new `ActivityTaskScheduled` event was created — the existing scheduled
task was simply matched to the new poller), completing at `10:59:11Z`. The
workflow then finished normally.
