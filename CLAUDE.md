# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

tbot is a config-driven multi-agent orchestration engine on Temporal (Go). It interprets a declarative JSON workflow config (agents, typed response schemas, state-machine edges, budgets, human-in-the-loop signals) and coordinates AI coding agent CLIs as a durable Temporal workflow. Read [docs/architecture.md](docs/architecture.md) for the full design — it explains the layers, state machine, retry mechanisms, determinism rules, worktrees, and known gaps, and it is kept honest about what is verified vs. unverified.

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
- **`internal/activities`** — where side effects happen: runs harnesses, writes raw output, validates/extracts envelopes, manages worktrees, publishes artifacts. Workflow code never holds an `*Activities` value, only activity name strings.
- **`internal/harness`** — `Harness` interface plus `RunProcess` (runs CLIs in their own process group so cancellation kills the whole subtree). Adapters live in subpackages (`claudecode`, `cursor`, `codex`, `mock`); the base package cannot import them (cycle), so wiring lives in `harness.Default` + `cmd/worker`.
- **`internal/extract`** — stdlib-only envelope unwrapping (bare JSON, markdown-fenced, or wrapper objects like `claude`'s `result` string field). Deliberately separate from `activities`.
- **`internal/worktree`** — per-agent git worktrees/branches: branch `tbot/<short-run-id>/<agent>`, worktree under `<repo>/.tbot/worktrees/`. Base-ref chaining: each agent branches from the previous agent's branch. `Prepare` is idempotent on identity but fast-forwards (`--ff-only`) onto the caller's `BaseRef` on reuse — a diverged branch is a hard error. Cleanup removes worktrees but **keeps branches** (they are the `branch`-typed artifacts).
- **`schemas/`** — JSON Schemas compiled into the binary via `go:embed`. `ValidateOutput` resolves an agent's `response_schema` by **base name only** against `schemas.ResponseSchemas` — adding a new role schema means adding the file *and* registering it in [schemas/embed.go](schemas/embed.go).
- **`internal/ui`** — the embedded web UI (run list, run detail, answer form), served from an HTTP listener inside `cmd/worker`. Dials nothing and reads no env itself: the worker hands it its Temporal client and artifacts dir. Talks to Temporal via visibility + the `GetState` query; only queries **running** workflows (closed runs show the Temporal status + `RunResult` instead). The signal endpoint is unauthenticated — the default bind is loopback-only for that reason.
- **`cmd/worker`, `cmd/starter`, `cmd/signal`** — wiring binaries.

## Rules that will bite you if ignored

- **Determinism in `internal/workflow`**: no `time.Now()` (use `workflow.Now(ctx)`), no `go` goroutines (use `workflow.Selector`/coroutines), no I/O, no map-iteration-order-dependent decisions. Temporal recovers state by replaying history; divergence is a nondeterminism error or silent corruption.
- **Two distinct retry mechanisms**: validation-retry (workflow-level loop, feeds schema errors back to the same agent via `PromptParams.ValidationError`, bounded by `budgets.validation_retry_max`) vs. Temporal's activity `RetryPolicy` (`MaximumAttempts: 3`, infrastructure failures). The latter re-invokes the underlying CLI — a paid API call. Don't conflate them.
- **Worker and starter must share a filesystem**: `config.Load` (starter only) resolves `prompt_template` to an absolute path that the worker's `RunAgent` activity reads with `os.ReadFile`. `response_schema` is looser (base-name lookup against embedded schemas only). Sessions tighten this further: CLI session files live on the worker's disk, so resumed turns must land on the same worker (single-worker, in practice).
- **Real harnesses run fully unattended**: `claude-code` uses `--dangerously-skip-permissions`, `cursor` uses `--trust --force`. This is acceptable only because each invocation runs inside a disposable per-agent worktree — never point them at a shared checkout.
- **Artifact refs are untrusted agent output**: `PublishArtifact` skips (never fails on) refs that don't exist, escape the workdir, or have unknown types, recording them in `Skipped`.

## Current harness status

- `mock`: scripted, registered only when `TBOT_MOCK_SCRIPT` is set (worker env var).
- `claude-code`: real, output shape verified against a live `claude` invocation; session resume implemented, **unverified live**.
- `cursor`: real, output shape verified live (2026-08-10 dogfood run; flat wrapper with string `result` field, same extract path as claude-code); session resume implemented, **unverified live**.
- `codex`: registered stub — loads/validates in config, but `Run` always errors.

Env vars (worker): `TEMPORAL_ADDRESS` (also starter, default `localhost:7233`), `TBOT_MOCK_SCRIPT`, `TBOT_ARTIFACTS_DIR` (default `artifacts/`), `TBOT_UI_ADDR` (default `127.0.0.1:8484`; bind failure is logged, not fatal).

## Documentation discipline

README.md and docs/architecture.md distinguish live-verified behavior from spec-implemented-but-unverified behavior (see "Known gaps"). When changing harnesses or workflow semantics, keep that distinction accurate rather than promoting unverified claims.
