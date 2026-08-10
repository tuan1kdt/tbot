# Workflow graph visualization in the embedded web UI

**Date:** 2026-08-10
**Status:** Approved design, pending implementation plan

## Goal

The run detail page in the embedded web UI (`internal/ui`) shows a state table
but no picture of the workflow. Add a graph panel that draws the config's
topology (agents, edges, the implicit `human` node, terminal statuses) with
the live run state overlaid: current agent highlighted, agent nodes tinted by
last status, loop edges labeled with traversal counts. The graph renders for
both running and closed runs.

## Decisions made during brainstorming

- **Live overlay**, not static topology only, and not full path history
  (which edges fired in order) — that would need an execution trace and is
  out of scope.
- **Running and closed runs** both get the graph.
- **Approach A: hand-rolled inline SVG**, no layout library, no Graphviz.
  Workflow configs are tiny (validation guarantees `start` reachability and
  termination; real configs have 2–6 agents), so a simple layered layout is
  sufficient. This keeps `index.html` a single dependency-free file.

## Data path

The full `config.Config` (agents + edges) is recoverable for any run —
running or closed — from the workflow's first history event:
`WorkflowExecutionStarted.Input` decodes to `workflow.RunInput{Config, Task,
RepoPath}`. No workflow code changes, so no Temporal determinism risk and no
change to recorded histories.

### Server (`internal/ui/server.go`)

- The `temporalAPI` interface grows one method matching `client.Client`:
  `GetWorkflowHistory(ctx, workflowID, runID string, isLongPoll bool,
  filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator`.
  The test fake grows the same method.
- `handleRunDetail` additionally fetches the first history event
  (`HISTORY_EVENT_FILTER_TYPE_ALL_EVENT`, first iteration only), decodes the
  input payload with the default data converter into `workflow.RunInput`, and
  digests `RunInput.Config` into a `graph` field on `runDetail`.
- Failure to fetch or decode degrades to `graphError` (same pattern as
  `stateError`); the rest of the detail response still renders.

### Graph JSON shape

Pre-digested server-side so the client does no config interpretation:

```json
{
  "nodes": [
    {"id": "coder",  "kind": "agent", "harness": "mock", "start": true},
    {"id": "tester", "kind": "agent", "harness": "mock"},
    {"id": "human",  "kind": "human"}
  ],
  "edges": [
    {"from": "coder",  "on": "COMPLETED",    "to": "tester"},
    {"from": "tester", "on": "BUG_DETECTED", "to": "coder", "loop": true},
    {"from": "*",      "on": "NEED_INFO",    "to": "human"},
    {"from": "pr",     "on": "COMPLETED",    "to": "merger", "signal": "pr-approved"},
    {"from": "pr",     "on": "COMPLETED",    "to": "merger", "wait": "2m"}
  ]
}
```

Digestion rules:

- One `agent` node per config agent, carrying its harness name; the `start`
  agent is flagged.
- A single `human` node is added iff any edge targets `"human"`.
- Wildcard edges (`from: "*"`) are kept as-is with `from: "*"`; the client
  renders one dashed edge from a wildcard marker rather than fanning out to
  every agent (avoids clutter, matches the config author's mental model).
- Edge `loop`, `wait`, `signal` attributes pass through when set.
- Terminal statuses are not pre-materialized as nodes or edges — which
  statuses are terminal is only knowable at runtime (terminal = the agent
  returned a status with no matching edge). The client draws a single
  generic "end" sink node with no incoming edges from topology alone; on a
  closed run it adds one edge `FinalAgent → end` labeled `FinalStatus`.

## Rendering (`internal/ui/index.html`)

A new "Graph" panel on the run detail view, above "Live state", rendered as
inline SVG built with `document.createElementNS`.

### Layout

- Layered left-to-right: BFS from the `start` node over non-loop edges
  assigns each agent a column; `human` and the implicit end node go in the
  rightmost column. Nodes in the same column stack vertically.
- Forward edges: cubic curves left→right, labeled with the `on` status (and
  `⏲ wait` / `⚡ signal` annotations when present).
- Loop edges (`loop: true` or any right→left edge): arc underneath the nodes.
- Wildcard edges: a small `*` marker node with a dashed edge to its target.
- The SVG uses a `viewBox` sized from the computed layout so it scales to the
  panel width.

### Live overlay (running runs, `state` present)

- Current agent (`state.CurrentAgent`): highlight ring, pulsing while
  `Phase === "running"`.
- Agent nodes tinted by `state.Agents[name].LastStatus` using the existing
  `ST` color vocabulary; agents never invoked stay idle-gray.
- `waiting_human` / `waiting_signal` phases: highlight the `human` node (or
  the signal-annotated edge) in the info color.
- Loop edges: label with `n` traversals from `state.Loops` (keys are
  `"from->to"`), plus `BudgetRemaining` shown as `n · budget left m`.

### Closed runs (`result` present)

Same topology, uncolored except: `result.FinalAgent` tinted by
`result.FinalStatus`, and the end node tinted by `result.Outcome`.

### No state at all

(`stateError`, e.g. worker down): draw the plain topology untinted.

## Error handling

- `graphError` renders in the existing `d-error` box; the graph panel hides.
- Unknown statuses fall back to the idle color (existing `pill` behavior).
- An empty/malformed `graph` (no nodes) hides the panel rather than drawing
  an empty SVG.

## Testing

- Server: table-driven test for history→graph digestion in
  `server_test.go` — normal config, wildcard edge, wait/signal edges,
  human node presence/absence, and a run whose input fails to decode
  (asserts `graphError` degradation, not a 5xx).
- Client: the layout JS stays untested, consistent with the existing UI
  (index.html has no JS tests today). Manual verification against
  `examples/critic-loop.json` on the mock harness
  (`make dev-server` / `make worker-mock` / `make run-example`), checking:
  live overlay while running, human-pause highlight with
  `examples/need-info.mock.json`, and the closed-run rendering.

## Out of scope

- Execution path history (ordered trace of fired edges).
- Graph editing or config authoring.
- Layout for large graphs (>~10 agents); the naive layered layout is
  accepted as sufficient for validated tbot configs.
