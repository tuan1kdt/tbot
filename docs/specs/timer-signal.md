# Spec: timer ("wait") and external-signal edges

This spec extends tbot's config vocabulary and workflow interpreter so a
workflow can (a) pause for a fixed duration before re-running an agent — a
poll loop — and (b) park until a named external Temporal signal arrives —
e.g. a GitHub webhook relayed via `temporal workflow signal`. Today the only
pause primitive is the hardcoded `human-answer` signal behind `to: "human"`
edges.

It is split into milestones sized so that **one milestone fits comfortably
in a single agent invocation** (there is a 30-minute activity timeout).
Implement ONLY the milestone named in your task. Do not start the next one.

## Milestone A — config vocabulary and validation

Add two optional fields to `config.Edge` (`internal/config/config.go`):

```go
Wait   string `json:"wait,omitempty"`   // Go duration, e.g. "2m"
Signal string `json:"signal,omitempty"` // Temporal signal name, e.g. "pr-approved"
```

And one optional field to `config.Budgets`:

```go
SignalTimeout string `json:"signal_timeout,omitempty"` // Go duration; required iff any edge has Signal
```

Layer-1 (`schemas/workflow-config.schema.json`): allow the new properties
(`wait`, `signal` on edge items; `signal_timeout` on budgets) as strings.
Keep `additionalProperties: false` intact.

Layer-2 (`internal/config/validate.go`), new rules, each with a test:

1. An edge may set `wait` or `signal`, not both.
2. `wait`, when set, must parse via `time.ParseDuration` and be > 0.
3. `signal`, when set, must be non-empty and must not collide with the
   reserved name `human-answer`.
4. An edge with `signal` set must not have `to: "human"`.
5. `budgets.signal_timeout` must be present, parseable, and > 0 if and only
   if at least one edge sets `signal`; if no edge sets `signal` it may be
   empty (but if non-empty must still parse and be > 0).

Acceptance criteria:

- `go test ./...` passes.
- New table-driven cases in `internal/config/validate_test.go` cover every
  rule above (both the passing and the failing side).
- A config file using neither new field (e.g. `examples/critic-loop.json`)
  still loads unchanged.

## Milestone B — interpreter support

In `internal/workflow` (determinism rules apply — see
`docs/architecture.md`):

1. **Wait edges**: when the resolved edge has `Wait` set, the interpreter
   calls `workflow.Sleep(ctx, wait)` before invoking `edge.To`. The sleep
   happens after the loop-budget check/increment (a wait edge with
   `loop: true` still consumes loop budget).
2. **Signal edges**: when the resolved edge has `Signal` set, the workflow
   parks: `State.Phase` becomes `"waiting_signal"`, and it races
   `workflow.GetSignalChannel(ctx, edge.Signal)` against a timer of
   `budgets.signal_timeout` using a `workflow.Selector` — mirror the
   existing `pauseForHuman` structure. If the signal wins, its string
   payload is threaded into the next agent's prompt via a new
   `PromptParams.SignalPayload` field (add `{{if .SignalPayload}}` support
   nowhere — templates opt in themselves), and the run proceeds to
   `edge.To`. If the timer wins, the run ends with outcome `ESCALATED`.
3. `GetState` must reflect the park: phase `"waiting_signal"` and the
   signal name being waited on (add a field to `State`).

Acceptance criteria:

- `go test ./...` passes.
- Tests in `internal/workflow` using Temporal's `testsuite` cover: a wait
  edge delays then proceeds (use the test environment's mock clock); a
  signal edge that receives the signal proceeds with the payload; a signal
  edge that times out ends `ESCALATED`.
- No `time.Now()`, no `go` goroutines, no I/O added to `internal/workflow`.

## Milestone C — CLI plumbing

Extend `cmd/signal` with an optional `-name` flag (default `human-answer`)
and a `-payload` flag (alias of today's `-answer`), so an external system —
or a human simulating a webhook — can deliver any named signal:

```
go run ./cmd/signal -w <workflow-id> -name pr-approved -payload '{"pr": 42}'
```

Update the `signal` target in the Makefile to pass `NAME` through when set.

Acceptance criteria: `go test ./...` passes; `cmd/signal` without `-name`
behaves exactly as before.
