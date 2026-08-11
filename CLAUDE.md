# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

tbot is a config-driven multi-agent orchestration engine on Temporal (Go). It interprets a declarative JSON workflow config (agents, typed response schemas, state-machine edges, budgets, human-in-the-loop signals) and coordinates AI coding agent CLIs as a durable Temporal workflow. Read [docs/architecture.md](docs/architecture.md) for the full design — it explains the layers, state machine, retry mechanisms, determinism rules, worktrees, and known gaps, and it is kept honest about what is verified vs. unverified. [docs/roadmap.md](docs/roadmap.md) records the mission, the settled design decisions (planner-generates-config, coding-across-repos scope, in-UI monitoring), and the M1–M5 milestone sequence — consult it before proposing directional changes.

## Commands

```sh
make test                # go test ./...
go test ./internal/workflow -run TestName   # single test
make dev-server          # temporal server start-dev (localhost:7233, UI :8233)
make worker-mock         # worker with scripted mock harness (examples/critic-loop.mock.json)
                         # every worker also serves the web UI at http://127.0.0.1:8484 (TBOT_UI_ADDR overrides)
make worker-mock MOCK_SCRIPT=examples/need-info.mock.json   # alternate mock script
make worker              # worker with only the real claude-code harness
make run-example         # starter: runs examples/critic-loop.json end to end
make signal WORKFLOW_ID=<id> ANSWER="..."   # answer a NEED_INFO pause
make clean-worktrees     # prune .tbot/worktrees
temporal workflow query -w <id> --type GetState   # live run state
```

The quickstart requires three terminals (dev-server, worker-mock, run-example) and only the `temporal` CLI — the mock harness needs no agent CLI or API key. Go 1.26.1+.

## Architecture (big picture)

Strict one-way import layering — nothing flows the other way:

- **`internal/config`** — bottom layer, imported by everyone. Owns `Config`/`Agent`/`Edge`/`Budgets` and the agent response `Envelope`. Two-pass validation: layer-1 JSON Schema, then layer-2 semantic checks in `Validate()` (edges reference real agents, `start` reachable, every reachable agent terminates).
- **`internal/workflow`** — the state machine interpreter (`Run`). Performs **no I/O**: every side effect is an activity invoked by name via the string constants `internal/activities` exports. Edge resolution is two-tier: exact `(agent, status)` beats wildcard `("*", status)`; no matching edge means the status is terminal (outcome `COMPLETED`, or `FAILED` if the status was `FAILED`). Edges to `"human"` park the run and race a `human-answer` signal against `need_info_timeout` (timeout → `ESCALATED`). An edge with `fanout` bypasses `resolveEdge` for its branch agents entirely: `N` agents run one turn each concurrently (`workflow.Go` + `workflow.WaitGroup`, draining always, never cancelling), then the `to` agent runs as an ordinary join through the unmodified edge resolution — spec-implemented, **UNVERIFIED LIVE** (see docs/architecture.md's "Fan-out and join edges").
- **`internal/activities`** — where side effects happen: runs harnesses, writes raw output, validates/extracts envelopes, manages worktrees, publishes artifacts. Workflow code never holds an `*Activities` value, only activity name strings. `RunAgent` also opens a live stdout sink per invocation (`<ArtifactsDir>/<run-id>/<agent>-<invocation>.stream.jsonl`) and digests the newest line into the activity's heartbeat details (`AgentHeartbeat`) — see "Live agent output" in docs/architecture.md. The sink holds the **full** transcript; the `.raw.json` beside it holds `extract.ResultLine` of it (the selected result line for a stream, the whole thing otherwise), so an agent-sized transcript is stored once, not twice.
- **`internal/harness`** — `Harness` interface plus `RunProcess` (runs CLIs in their own process group so cancellation kills the whole subtree, plus `cmd.WaitDelay` so a descendant that *escapes* that kill — forked at the instant it fired, or setsid'd — cannot wedge `cmd.Wait` forever on the stdout/stderr pipes it inherited; see the `waitDelay` comment, this was a reproducible hang). `RunRequest.Stream`/`ProcessSpec.Stream` is an optional `io.Writer` that receives stdout incrementally *in addition to* the full string `Run` returns (`io.MultiWriter` + a `nonFatalWriter` that never errors); a nil sink changes nothing. Adapters live in subpackages (`claudecode`, `cursor`, `codex`, `mock`); the base package cannot import them (cycle), so wiring lives in `harness.Default` + `cmd/worker`.
- **`internal/extract`** — stdlib-only envelope unwrapping (bare JSON, markdown-fenced, or wrapper objects like `claude`'s `result` string field). Accepts **two** stdout shapes: one JSON object, or NDJSON — in which case `Object`/`CostUSD`/`SessionID` all read the **last** line whose top-level `"type"` is `"result"`, falling back byte-for-byte to the old single-object scan when no line qualifies. That line scan runs on the **outermost input only**: `Object` never re-applies it while unwrapping a wrapper's `result` string, because that string is model-authored prose and an agent quoting a stream line in its answer would otherwise hijack the parse. `ResultLine` exposes the same selection so `RunAgent` can store one line instead of a whole transcript. Every entry point stays total over arbitrary bytes. Deliberately separate from `activities`.
- **`internal/worktree`** — per-agent git worktrees/branches: branch `tbot/<short-run-id>/<agent>`, worktree under `<repo>/.tbot/worktrees/`. Base-ref chaining: each agent branches from the previous agent's branch. `Prepare` is idempotent on identity but fast-forwards (`--ff-only`) onto the caller's `BaseRef` on reuse — a diverged branch is a hard error. Cleanup removes worktrees but **keeps branches** (they are the `branch`-typed artifacts).
- **`schemas/`** — JSON Schemas compiled into the binary via `go:embed`. `ValidateOutput` resolves an agent's `response_schema` by **base name only** against `schemas.ResponseSchemas` — adding a new role schema means adding the file *and* registering it in [schemas/embed.go](schemas/embed.go).
- **`internal/ui`** — the embedded web UI (run list, run detail, answer form, live output panel), served from an HTTP listener inside `cmd/worker`. The frontend source is `internal/ui/web/` (React 19 + TypeScript + Vite); built assets are committed to `internal/ui/web/dist/` and embedded via `//go:embed all:web/dist`, so `go build ./...` and `go test ./...` do not require Node. Dials nothing and reads no env itself: the worker hands it its Temporal client and artifacts dir. Talks to Temporal via visibility + the `GetState` query; only queries **running** workflows (closed runs show the Temporal status + `RunResult` instead). Imports `internal/activities` for the `AgentHeartbeat` type it decodes out of `DescribeWorkflowExecution`'s `PendingActivities[].HeartbeatDetails` — acyclic, `activities` never imports `ui`. The signal endpoint is unauthenticated — the default bind is loopback-only for that reason.
- **`cmd/worker`, `cmd/starter`, `cmd/signal`** — wiring binaries.

## Rules that will bite you if ignored

- **Determinism in `internal/workflow`**: no `time.Now()` (use `workflow.Now(ctx)`), no `go` goroutines (use `workflow.Selector`/coroutines), no I/O, no map-iteration-order-dependent decisions. Temporal recovers state by replaying history; divergence is a nondeterminism error or silent corruption.
- **Two distinct retry mechanisms**: validation-retry (workflow-level loop, feeds schema errors back to the same agent via `PromptParams.ValidationError`, bounded by `budgets.validation_retry_max`) vs. Temporal's activity `RetryPolicy` (`MaximumAttempts: 3`, infrastructure failures). The latter re-invokes the underlying CLI — a paid API call. Don't conflate them.
- **Worker and starter must share a filesystem**: `config.Load` (starter only) resolves `prompt_template` to an absolute path that the worker's `RunAgent` activity reads with `os.ReadFile`. `response_schema` is looser (base-name lookup against embedded schemas only). Sessions tighten this further: CLI session files live on the worker's disk, so resumed turns must land on the same worker (single-worker, in practice).
- **Real harnesses run fully unattended**: `claude-code` uses `--dangerously-skip-permissions`, `cursor` uses `--trust --force`. This is acceptable only because each invocation runs inside a disposable per-agent worktree — never point them at a shared checkout.
- **Artifact refs are untrusted agent output**: `PublishArtifact` skips (never fails on) refs that don't exist, escape the workdir, or have unknown types, recording them in `Skipped`. The same rule governs the `.stream.jsonl` sink files the UI tails: they are raw CLI stdout, served `text/plain` + `nosniff` and rendered via `textContent` only.
- **A stdout sink is observability, never control flow**: a `Stream` write must never fail or block `RunProcess` (an error returned to `os/exec` stops its copy goroutine draining the pipe, so the child wedges on a full pipe until the 30m `StartToCloseTimeout`), and a stream open/write failure must never fail the paid `RunAgent` activity (an activity error trips `MaximumAttempts: 3` and re-invokes the CLI). Hence both `harness.nonFatalWriter` and `activities.streamTap.Write` always return `(len(p), nil)` — that redundancy is deliberate, don't delete either as "already covered".

## Current harness status

- `mock`: scripted, registered only when `TBOT_MOCK_SCRIPT` is set (worker env var). Its wrapper is a real `{"type":"result","subtype":"success",...}` event, so a scripted stream ends the way a real claude stream does and exercises the same last-result-line selection.
- `claude-code`: real, invoked with `--output-format stream-json --verbose` (unconditionally — no config knob, no env var, not gated on whether a sink is attached; `--verbose` is mandatory with `-p` + `stream-json`). Its NDJSON shape is **verified live (2026-08-11)**: one JSON object per line, ending in a `{"type":"result",...}` line whose fields (`result`, `session_id`, `total_cost_usd`) match the old single-object shape exactly. Session resume implemented, **unverified live**.
- `cursor`: real, invoked with `--output-format stream-json` (unconditionally — no config knob, no env var, not gated on whether a sink is attached; no `--verbose`, no `--stream-partial-output`). NDJSON shape **verified live (2026-08-11, cursor-agent 2026.08.04-aaa8809)** for `cursor-grok-4.5-high` and `gpt-5.6-sol-high`: one JSON object per line, ending in a `{"type":"result",…}` whose `result` (string), `session_id`, and `usage` match the flat json wrapper (still no `total_cost_usd` — cost stays "not reported"). Evidence: `docs/design/cursor-stream/PROBE.md`. An end-to-end tbot run proving live `.stream.jsonl` growth was not part of that probe. Session resume implemented, **unverified live**. Flat-json shape remains historically verified (2026-08-10 dogfood, 2026.07.09-a3815c0).
- `codex`: registered stub — loads/validates in config, but `Run` always errors.

Per-agent model: an agent's optional `model` config key is passed to the CLI verbatim as `--model <value>` by both real adapters (`config.Agent.Model` → `RunAgentInput.Model` → `harness.RunRequest.Model` → argv; no env var, no state field, no workflow branch). Absent = flag omitted (the rest of the argv is whatever that harness uses today — for `cursor`, `--output-format stream-json`; the 2026-08-11 stream-json probe always included `--model`, so the no-model stream-json argv is unprobed); `mock`/`codex` ignore it. Model names are the CLIs' vocabulary and are deliberately not validated against a list. Argv position is unit-tested, **unverified live**. See docs/architecture.md's "Per-agent model".

Live agent output (the `.stream.jsonl` sink, the UI tail panel, the heartbeat status line) added **no config field and no env var**. See docs/architecture.md's "Live agent output" for what is live-verified (the claude-code and cursor NDJSON shapes) versus spec-implemented-but-unverified (the heartbeat → `DescribeWorkflowExecution` → status line path; end-to-end cursor `.stream.jsonl` growth through Temporal).

Env vars (worker): `TEMPORAL_ADDRESS` (also starter, default `localhost:7233`), `TBOT_MOCK_SCRIPT`, `TBOT_ARTIFACTS_DIR` (default `artifacts/`), `TBOT_UI_ADDR` (default `127.0.0.1:8484`; bind failure is logged, not fatal).

## Documentation discipline

README.md and docs/architecture.md distinguish live-verified behavior from spec-implemented-but-unverified behavior (see "Known gaps"). When changing harnesses or workflow semantics, keep that distinction accurate rather than promoting unverified claims.
