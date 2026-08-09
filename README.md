# tbot

Config-driven multi-agent orchestration engine on Temporal (Go).

tbot interprets a declarative JSON workflow config — agents with roles, typed
response schemas, state-machine edges, iteration budgets, human-in-the-loop
signals — and coordinates AI coding agents (Claude Code, Cursor) as a durable
Temporal workflow that survives crashes and resumes exactly where it left off.

## Prerequisites

- Go 1.26.1 or later.
- The `temporal` CLI on `PATH` (provides the dev server: `temporal server
  start-dev`). No Docker needed.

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

This returns the current agent, phase, per-agent invocation counts, and loop
counters — useful for watching the coder/tester critic loop progress before
it completes.

**Where artifacts land:** each agent invocation's raw output is written to
`artifacts/<temporal-run-id>/<agent>-<invocation>.raw.json` (the directory
name is the Temporal *run* ID printed by the starter, not the workflow ID).
For the example config that means four files once the run completes:
`coder-0.raw.json`, `tester-0.raw.json`, `coder-1.raw.json`,
`tester-1.raw.json`. `artifacts/` is gitignored.

## Crash-resume demo

This demonstrates the property that makes Temporal worth using: a worker that
crashes mid-run loses no completed work, and a freshly started worker resumes
the same run to completion.

`examples/critic-loop.mock.json` scripts the tester's second invocation with
a 15-second delay (`delay_ms: 15000`) specifically to give a human time to
kill the worker while that activity is in flight.

Steps actually performed for this task:

1. Start the dev server and the mock worker as in the quickstart.
2. Start a run with `make run-example` (or the equivalent `go run
   ./cmd/starter ...` invocation) and note the printed workflow ID.
3. Poll `artifacts/<run-id>/` until three `.raw.json` files exist
   (`coder-0`, `tester-0`, `coder-1`) — at that point the tester's second
   invocation has started and is inside its 15-second scripted delay.
4. Kill the worker process (`pkill -9 -f 'cmd/worker'` and the compiled
   `go run` binary under `go-build` caches) while that delay is still
   running.
5. `temporal workflow describe -w <id>` reports
   `WORKFLOW_EXECUTION_STATUS_RUNNING` with one pending activity
   (`RunAgent`, state `Started`) assigned to the now-dead worker's identity,
   and `temporal workflow query -w <id> --type GetState` fails with
   `no poller seen for task queue recently, worker may be down`.
6. Restart the worker (`make worker-mock`). Within seconds it picks up the
   pending activity task, the tester's second invocation completes, and the
   workflow finishes: `temporal workflow describe` reports
   `WORKFLOW_EXECUTION_STATUS_COMPLETED` with result outcome `COMPLETED`,
   final agent `tester`, final status `TESTED`.
7. `temporal workflow show -w <id>` shows the full event history has exactly
   8 `ActivityTaskScheduled`, 8 `ActivityTaskStarted`, and 8
   `ActivityTaskCompleted` events (2 activities per agent invocation —
   `RunAgent` and `ValidateOutput` — across 4 invocations). Every earlier
   activity (before the kill) has exactly one `ActivityTaskCompleted`; the
   activity that was in flight when the worker died also completed exactly
   once, resumed by the new worker rather than re-run from scratch. The four
   `artifacts/<run-id>/*.raw.json` files exist with no duplicates.

In the actual run performed for this task, the interrupted activity was
scheduled at `10:57:51Z`, the worker was killed moments later, and the
restarted worker picked the same pending activity back up at `10:58:56Z`
(no new `ActivityTaskScheduled` event was created — the existing scheduled
task was simply matched to the new poller), completing at `10:59:11Z`. The
workflow then finished normally.
