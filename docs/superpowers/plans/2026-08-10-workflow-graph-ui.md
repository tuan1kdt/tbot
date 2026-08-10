# Workflow Graph Visualization Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add a workflow graph panel to the run detail page of tbot's embedded web UI, drawing the config topology with live run state overlaid, for both running and closed runs.

**Architecture:** The server decodes the workflow's `RunInput.Config` from the first Temporal history event (`WorkflowExecutionStarted.Input`) and digests it into a `{nodes, edges}` JSON `graph` field on the existing `/api/runs/{id}` response. The client (single embedded `index.html`, vanilla JS, zero dependencies) lays the graph out itself with a simple layered algorithm and renders inline SVG, painting live state (`state`) or final result (`result`) on top client-side. Decode failures degrade to a `graphError` string, mirroring the existing `stateError` pattern.

**Tech Stack:** Go 1.26, Temporal Go SDK v1.47 (`client.Client.GetWorkflowHistory`, `converter.GetDefaultDataConverter`), vanilla JS + SVG via `document.createElementNS`.

**Spec:** `docs/superpowers/specs/2026-08-10-workflow-graph-ui-design.md` — read it first.

## Global Constraints

- `internal/ui` must not dial anything or read env itself; all deps come in through `NewServer`.
- **No new dependencies**: `index.html` stays one self-contained file (inline CSS/JS, no external assets); Go side uses only the already-imported Temporal SDK + stdlib.
- **No workflow code changes**: `internal/workflow` must not be touched (Temporal determinism; recorded histories).
- Every failure on the graph path degrades to `graphError` in the JSON — never a 5xx, never blanking the rest of the detail response.
- JSON contract: graph keys are lowercase (`id`, `kind`, `harness`, `start`, `from`, `on`, `to`, `loop`, `wait`, `signal`); `state`/`result` remain Go-cased (existing contract, do not touch).
- Tests run with `go test ./internal/ui/`. Commit after each green task.

## File structure

- **Create** `internal/ui/graph.go` — graph JSON types + `buildGraph` (pure `config.Config` → `graph` digestion, no I/O).
- **Create** `internal/ui/graph_test.go` — table-driven digestion tests.
- **Modify** `internal/ui/server.go` — `temporalAPI` grows `GetWorkflowHistory`; new `fetchGraph` helper; `runDetail` grows `Graph`/`GraphError`; `handleRunDetail` wires it in.
- **Modify** `internal/ui/server_test.go` — fake grows `GetWorkflowHistory` + a fake history iterator; new handler-level tests.
- **Modify** `internal/ui/index.html` — graph panel, SVG renderer, CSS.
- **Modify** `docs/architecture.md` + `README.md` — document the panel (Task 4).

---

### Task 1: Graph digestion (`buildGraph`)

**Files:**
- Create: `internal/ui/graph.go`
- Test: `internal/ui/graph_test.go`

**Interfaces:**
- Consumes: `config.Config` from `internal/config` (fields: `Start string`, `Agents map[string]config.Agent` with `Harness string`, `Edges []config.Edge` with `From/On/To string, Loop bool, Wait/Signal string`).
- Produces: `type graph struct { Nodes []graphNode; Edges []graphEdge }` and `func buildGraph(cfg config.Config) graph`, used by Task 2. `graphNode` fields: `ID, Kind, Harness string; Start bool`. `graphEdge` fields: `From, On, To string; Loop bool; Wait, Signal string`. All JSON-tagged lowercase, `omitempty` on `harness`, `start`, `loop`, `wait`, `signal`.

- [ ] **Step 1: Write the failing test**

Create `internal/ui/graph_test.go`:

```go
package ui

import (
	"reflect"
	"testing"

	"github.com/tuanla/tbot/internal/config"
)

func TestBuildGraph(t *testing.T) {
	tests := []struct {
		name string
		cfg  config.Config
		want graph
	}{
		{
			name: "critic loop with wildcard human edge",
			cfg: config.Config{
				Start: "coder",
				Agents: map[string]config.Agent{
					"coder":  {Harness: "mock"},
					"tester": {Harness: "mock"},
				},
				Edges: []config.Edge{
					{From: "coder", On: "COMPLETED", To: "tester"},
					{From: "tester", On: "BUG_DETECTED", To: "coder", Loop: true},
					{From: "*", On: "NEED_INFO", To: "human"},
				},
			},
			want: graph{
				// Agent nodes sorted by name, then the human node last.
				Nodes: []graphNode{
					{ID: "coder", Kind: "agent", Harness: "mock", Start: true},
					{ID: "tester", Kind: "agent", Harness: "mock"},
					{ID: "human", Kind: "human"},
				},
				Edges: []graphEdge{
					{From: "coder", On: "COMPLETED", To: "tester"},
					{From: "tester", On: "BUG_DETECTED", To: "coder", Loop: true},
					{From: "*", On: "NEED_INFO", To: "human"},
				},
			},
		},
		{
			name: "no human edges means no human node",
			cfg: config.Config{
				Start:  "solo",
				Agents: map[string]config.Agent{"solo": {Harness: "claude-code"}},
				Edges:  []config.Edge{},
			},
			want: graph{
				Nodes: []graphNode{{ID: "solo", Kind: "agent", Harness: "claude-code", Start: true}},
				Edges: []graphEdge{},
			},
		},
		{
			name: "wait and signal attributes pass through",
			cfg: config.Config{
				Start: "pr",
				Agents: map[string]config.Agent{
					"merger": {Harness: "mock"},
					"pr":     {Harness: "mock"},
				},
				Edges: []config.Edge{
					{From: "pr", On: "COMPLETED", To: "merger", Signal: "pr-approved"},
					{From: "merger", On: "RETRY", To: "pr", Wait: "2m"},
				},
			},
			want: graph{
				Nodes: []graphNode{
					{ID: "merger", Kind: "agent", Harness: "mock"},
					{ID: "pr", Kind: "agent", Harness: "mock", Start: true},
				},
				Edges: []graphEdge{
					{From: "pr", On: "COMPLETED", To: "merger", Signal: "pr-approved"},
					{From: "merger", On: "RETRY", To: "pr", Wait: "2m"},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildGraph(tt.cfg)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("buildGraph() =\n%+v\nwant\n%+v", got, tt.want)
			}
		})
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/ui/ -run TestBuildGraph -v`
Expected: FAIL to compile with `undefined: graph` / `undefined: buildGraph`.

- [ ] **Step 3: Write the implementation**

Create `internal/ui/graph.go`:

```go
package ui

import (
	"sort"

	"github.com/tuanla/tbot/internal/config"
)

// graphNode, graphEdge, and graph are the pre-digested workflow topology the
// client renders. Digestion happens server-side so the browser never
// interprets a raw config.
type graphNode struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"` // "agent" | "human"
	Harness string `json:"harness,omitempty"`
	Start   bool   `json:"start,omitempty"`
}

type graphEdge struct {
	From   string `json:"from"`
	On     string `json:"on"`
	To     string `json:"to"`
	Loop   bool   `json:"loop,omitempty"`
	Wait   string `json:"wait,omitempty"`
	Signal string `json:"signal,omitempty"`
}

type graph struct {
	Nodes []graphNode `json:"nodes"`
	Edges []graphEdge `json:"edges"`
}

// buildGraph digests a config into drawable topology. Agent nodes are sorted
// by name for a deterministic JSON contract; a single "human" node is added
// iff any edge targets "human". Wildcard edges keep from "*" — the client
// renders a marker rather than fanning out to every agent. Terminal statuses
// are not materialized: which statuses are terminal is only knowable at
// runtime (a status with no matching edge).
func buildGraph(cfg config.Config) graph {
	names := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		names = append(names, name)
	}
	sort.Strings(names)

	g := graph{
		Nodes: make([]graphNode, 0, len(names)+1),
		Edges: make([]graphEdge, 0, len(cfg.Edges)),
	}
	for _, name := range names {
		g.Nodes = append(g.Nodes, graphNode{
			ID:      name,
			Kind:    "agent",
			Harness: cfg.Agents[name].Harness,
			Start:   name == cfg.Start,
		})
	}

	human := false
	for _, e := range cfg.Edges {
		if e.To == "human" {
			human = true
		}
		g.Edges = append(g.Edges, graphEdge{
			From: e.From, On: e.On, To: e.To,
			Loop: e.Loop, Wait: e.Wait, Signal: e.Signal,
		})
	}
	if human {
		g.Nodes = append(g.Nodes, graphNode{ID: "human", Kind: "human"})
	}
	return g
}
```

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./internal/ui/ -run TestBuildGraph -v`
Expected: PASS (all three subtests).

- [ ] **Step 5: Commit**

```bash
git add internal/ui/graph.go internal/ui/graph_test.go
git commit -m "feat(ui): digest workflow config into drawable graph topology"
```

---

### Task 2: Fetch the graph from workflow history

**Files:**
- Modify: `internal/ui/server.go` (interface ~line 30, `runDetail` ~line 108, `handleRunDetail` ~line 141)
- Test: `internal/ui/server_test.go` (fake ~line 30)

**Interfaces:**
- Consumes: `buildGraph(cfg config.Config) graph` from Task 1; `workflow.RunInput{Config config.Config; Task, RepoPath string}` from `internal/workflow` (already imported).
- Produces: `runDetail` gains `Graph *graph \`json:"graph"\`` and `GraphError string \`json:"graphError,omitempty"\``, consumed by Task 3's JS as `d.graph` / `d.graphError`. `temporalAPI` gains `GetWorkflowHistory(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator` (matches `client.Client` structurally; `client.HistoryEventIterator` has `HasNext() bool` and `Next() (*historypb.HistoryEvent, error)`).

- [ ] **Step 1: Extend the fake and write the failing tests**

In `internal/ui/server_test.go`, add to imports: `historypb "go.temporal.io/api/history/v1"` and `"github.com/tuanla/tbot/internal/config"`.

Add a `historyFn` field to `fakeTemporal` (after `signalFn`):

```go
	historyFn  func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator
```

Add the method (after `SignalWorkflow`):

```go
func (f *fakeTemporal) GetWorkflowHistory(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
	if f.historyFn == nil {
		f.t.Fatal("unexpected GetWorkflowHistory call")
	}
	return f.historyFn(ctx, workflowID, runID, isLongPoll, filterType)
}
```

Add a fake iterator and two helpers (after `fakeWorkflowRun`):

```go
// fakeHistoryIterator plays back canned events, or fails the first Next.
type fakeHistoryIterator struct {
	events []*historypb.HistoryEvent
	err    error
	i      int
}

func (it *fakeHistoryIterator) HasNext() bool {
	return it.err != nil || it.i < len(it.events)
}

func (it *fakeHistoryIterator) Next() (*historypb.HistoryEvent, error) {
	if it.err != nil {
		return nil, it.err
	}
	e := it.events[it.i]
	it.i++
	return e, nil
}

// startedEvent builds a WorkflowExecutionStarted history event whose input
// payload encodes the given RunInput, exactly as ExecuteWorkflow records it.
func startedEvent(t *testing.T, in workflow.RunInput) *historypb.HistoryEvent {
	t.Helper()
	payloads, err := converter.GetDefaultDataConverter().ToPayloads(in)
	if err != nil {
		t.Fatalf("encode RunInput: %v", err)
	}
	return &historypb.HistoryEvent{
		EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
		Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{
			WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{Input: payloads},
		},
	}
}

func criticLoopConfig() config.Config {
	return config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock"},
			"tester": {Harness: "mock"},
		},
		Edges: []config.Edge{
			{From: "coder", On: "COMPLETED", To: "tester"},
			{From: "tester", On: "BUG_DETECTED", To: "coder", Loop: true},
			{From: "*", On: "NEED_INFO", To: "human"},
		},
	}
}
```

Add three tests at the end of the file:

```go
func TestRunDetail_RunningIncludesGraph(t *testing.T) {
	start := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, start, nil)), nil
		},
		queryFn: func(ctx context.Context, workflowID, runID, queryType string, args ...any) (converter.EncodedValue, error) {
			return fakeEncodedValue{state: workflow.State{Phase: "running", CurrentAgent: "coder"}}, nil
		},
		historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
			if isLongPoll {
				t.Error("isLongPoll = true, want false (single fetch, not tracking)")
			}
			if runID != "run-1" {
				t.Errorf("history runID = %q, want run-1 (pinned to the described run)", runID)
			}
			return &fakeHistoryIterator{events: []*historypb.HistoryEvent{
				startedEvent(t, workflow.RunInput{Config: criticLoopConfig(), Task: "demo"}),
			}}
		},
	}

	var resp struct {
		Graph *struct {
			Nodes []struct {
				ID      string `json:"id"`
				Kind    string `json:"kind"`
				Harness string `json:"harness"`
				Start   bool   `json:"start"`
			} `json:"nodes"`
			Edges []struct {
				From string `json:"from"`
				On   string `json:"on"`
				To   string `json:"to"`
				Loop bool   `json:"loop"`
			} `json:"edges"`
		} `json:"graph"`
		GraphError string `json:"graphError"`
	}
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if resp.GraphError != "" {
		t.Fatalf("graphError = %q, want empty", resp.GraphError)
	}
	if resp.Graph == nil {
		t.Fatalf("graph is null; body: %s", rec.Body.String())
	}
	if len(resp.Graph.Nodes) != 3 || len(resp.Graph.Edges) != 3 {
		t.Fatalf("graph = %d nodes / %d edges, want 3 / 3", len(resp.Graph.Nodes), len(resp.Graph.Edges))
	}
	if resp.Graph.Nodes[0].ID != "coder" || !resp.Graph.Nodes[0].Start || resp.Graph.Nodes[0].Harness != "mock" {
		t.Errorf("first node = %+v, want coder/start/mock", resp.Graph.Nodes[0])
	}
	if resp.Graph.Nodes[2].Kind != "human" {
		t.Errorf("last node kind = %q, want human", resp.Graph.Nodes[2].Kind)
	}
	if !resp.Graph.Edges[1].Loop {
		t.Error("tester->coder edge lost loop=true")
	}
}

func TestRunDetail_ClosedIncludesGraph(t *testing.T) {
	start := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	closed := start.Add(5 * time.Minute)
	fake := &fakeTemporal{
		t: t,
		describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
			return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_COMPLETED, start, &closed)), nil
		},
		getFn: func(ctx context.Context, workflowID, runID string) client.WorkflowRun {
			return fakeWorkflowRun{result: workflow.RunResult{Outcome: "COMPLETED", FinalAgent: "tester", FinalStatus: "TESTED"}}
		},
		historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
			return &fakeHistoryIterator{events: []*historypb.HistoryEvent{
				startedEvent(t, workflow.RunInput{Config: criticLoopConfig()}),
			}}
		},
	}

	var resp struct {
		Graph      json.RawMessage `json:"graph"`
		GraphError string          `json:"graphError"`
	}
	rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs/tbot-1", "", &resp)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	if resp.GraphError != "" || string(resp.Graph) == "null" {
		t.Errorf("closed run: graph=%s graphError=%q, want a graph and no error", resp.Graph, resp.GraphError)
	}
}

func TestRunDetail_GraphFailureDegrades(t *testing.T) {
	start := time.Date(2026, 8, 10, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		iter    *fakeHistoryIterator
		wantErr string
	}{
		{
			name:    "history fetch fails",
			iter:    &fakeHistoryIterator{err: errors.New("history unavailable")},
			wantErr: "history unavailable",
		},
		{
			name:    "first event is not WorkflowExecutionStarted",
			iter:    &fakeHistoryIterator{events: []*historypb.HistoryEvent{{EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED}}},
			wantErr: "not a WorkflowExecutionStarted event",
		},
		{
			name:    "empty history",
			iter:    &fakeHistoryIterator{},
			wantErr: "empty history",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakeTemporal{
				t: t,
				describeFn: func(ctx context.Context, workflowID, runID string) (*workflowservice.DescribeWorkflowExecutionResponse, error) {
					return describeResp(execInfo("tbot-1", "run-1", "Run", enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING, start, nil)), nil
				},
				queryFn: func(ctx context.Context, workflowID, runID, queryType string, args ...any) (converter.EncodedValue, error) {
					return fakeEncodedValue{state: workflow.State{Phase: "running"}}, nil
				},
				historyFn: func(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator {
					return tt.iter
				},
			}
			var resp struct {
				State      json.RawMessage `json:"state"`
				Graph      json.RawMessage `json:"graph"`
				GraphError string          `json:"graphError"`
			}
			rec := doJSON(t, NewServer(fake, t.TempDir()).Routes(), "GET", "/api/runs/tbot-1", "", &resp)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (graph failure must degrade, not 500); body: %s", rec.Code, rec.Body.String())
			}
			if string(resp.Graph) != "null" {
				t.Errorf("graph = %s, want null", resp.Graph)
			}
			if !strings.Contains(resp.GraphError, tt.wantErr) {
				t.Errorf("graphError = %q, want it to contain %q", resp.GraphError, tt.wantErr)
			}
			if string(resp.State) == "null" {
				t.Error("state was blanked by a graph failure; the two must degrade independently")
			}
		})
	}
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/ui/ -v`
Expected: the three new tests FAIL. The code still compiles (the fake having an extra method is fine before the interface requires it), but the handler never calls `GetWorkflowHistory` and the response has no `graph`/`graphError` fields, so `TestRunDetail_RunningIncludesGraph` fails with "graph is null", `TestRunDetail_ClosedIncludesGraph` with `graph=` empty, and `TestRunDetail_GraphFailureDegrades` because `graphError` is empty. All pre-existing tests still PASS.

- [ ] **Step 3: Implement the server side**

In `internal/ui/server.go`:

3a. Add `"fmt"` to the stdlib import group. (No new Temporal imports: `fetchGraph` never names the `*historypb.HistoryEvent` type — `event` is inferred from `iter.Next()`.)

3b. Add the method to `temporalAPI` (after `SignalWorkflow`):

```go
	GetWorkflowHistory(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator
```

3c. Extend `runDetail` (after the `Result`/`ResultError` fields):

```go
	Graph      *graph `json:"graph"`
	GraphError string `json:"graphError,omitempty"`
```

3d. Add the fetch helper (after `describe`):

```go
// fetchGraph recovers the run's config from its first history event —
// WorkflowExecutionStarted.Input decodes to workflow.RunInput — and digests
// it into drawable topology. Works for running and closed runs alike; the
// caller degrades any error to runDetail.GraphError.
func (s *Server) fetchGraph(ctx context.Context, workflowID, runID string) (*graph, error) {
	iter := s.tc.GetWorkflowHistory(ctx, workflowID, runID, false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	if !iter.HasNext() {
		return nil, errors.New("empty history")
	}
	event, err := iter.Next()
	if err != nil {
		return nil, fmt.Errorf("read first history event: %w", err)
	}
	attrs := event.GetWorkflowExecutionStartedEventAttributes()
	if attrs == nil {
		return nil, fmt.Errorf("first history event is %s, not a WorkflowExecutionStarted event", event.GetEventType())
	}
	var in workflow.RunInput
	if err := converter.GetDefaultDataConverter().FromPayloads(attrs.GetInput(), &in); err != nil {
		return nil, fmt.Errorf("decode workflow input: %w", err)
	}
	g := buildGraph(in.Config)
	return &g, nil
}
```

3e. Wire into `handleRunDetail`, immediately after the `running := ...` line and before the `if running {` block:

```go
	// The topology comes from the first history event for running and closed
	// runs alike; failure degrades to graphError, independent of state/result.
	if g, err := s.fetchGraph(ctx, workflowID, info.GetExecution().GetRunId()); err != nil {
		detail.GraphError = err.Error()
	} else {
		detail.Graph = g
	}
```

- [ ] **Step 4: Run the full package tests**

Run: `go test ./internal/ui/ -v`
Expected: PASS — the three new tests and every pre-existing test. If pre-existing detail tests now fail with `unexpected GetWorkflowHistory call`, add a permissive `historyFn` returning `&fakeHistoryIterator{events: []*historypb.HistoryEvent{startedEvent(t, workflow.RunInput{Config: criticLoopConfig()})}}` to those fakes (they exercise state/result/artifacts, not the graph): `TestRunDetail_RunningQueriesStateAndSkipsResult`, `TestRunDetail_QueryFailureDegrades`, `TestRunDetail_ClosedFetchesResultAndSkipsQuery`, `TestRunDetail_FailedRunSurfacesResultError`, `TestRunDetail_ListsArtifactsByRunID`, `TestRunDetail_MissingArtifactsDirIsEmptyList`.

Then run: `go test ./...`
Expected: PASS everywhere (nothing outside `internal/ui` changed).

- [ ] **Step 5: Commit**

```bash
git add internal/ui/server.go internal/ui/server_test.go
git commit -m "feat(ui): serve workflow graph decoded from first history event"
```

---

### Task 3: SVG graph panel in the UI

**Files:**
- Modify: `internal/ui/index.html`

**Interfaces:**
- Consumes: `d.graph` (`{nodes:[{id,kind,harness,start}], edges:[{from,on,to,loop,wait,signal}]}`), `d.graphError`, plus the existing `d.state` (Go-cased: `CurrentAgent`, `Phase`, `WaitingSignal`, `Agents[name].LastStatus`, `Loops["from->to"]`, `BudgetRemaining`) and `d.result` (`Outcome`, `FinalAgent`, `FinalStatus`).
- Produces: nothing consumed later; final task is verification.

No JS test harness exists for `index.html` (see spec: manual verification in Task 4). Implement in one pass, verify with `go build ./...` (embed still compiles) and Task 4's live run.

- [ ] **Step 1: Add CSS**

In the `<style>` block, after the `pre{...}` rule (line 51), add:

```css
#d-graph svg{display:block;width:100%;height:auto;max-height:420px}
.gedge{fill:none;stroke:var(--ink-3);stroke-width:1.2}
.gedge.dashed{stroke-dasharray:4 4}
.glabel{font-size:10px;fill:var(--ink-3)}
@keyframes gpulse{0%,100%{stroke-opacity:1}50%{stroke-opacity:.2}}
.gcurrent{animation:gpulse 1.6s ease-in-out infinite}
```

- [ ] **Step 2: Add the panel element**

In the detail view markup, insert directly above `<div class="panel" id="d-state" hidden></div>`:

```html
    <div class="panel" id="d-graph" hidden></div>
```

- [ ] **Step 3: Reset the panel on route change**

In `route()`, alongside the other `d-*` resets, add:

```js
      document.getElementById('d-graph').hidden = true;
```

- [ ] **Step 4: Add the renderer**

Insert the following two functions before `function renderDetail(d)`:

```js
  function svgEl(tag, attrs){
    var e = document.createElementNS('http://www.w3.org/2000/svg', tag);
    for (var k in attrs) e.setAttribute(k, attrs[k]);
    return e;
  }
  function stVar(text){ return 'var(--st-' + (ST[text] || 'idle') + ')'; }

  // renderGraph draws the topology as layered SVG: agents left-to-right by
  // longest path from start over non-loop edges, human + end sink in the
  // rightmost column, loop edges arcing underneath, wildcard edges from a
  // dashed "*" marker. state (running) or result (closed) tints it.
  function renderGraph(g, state, result){
    var NW = 130, NH = 44, CW = 200, RH = 78, M = 24;

    var byId = {};
    g.nodes.forEach(function(n){ byId[n.id] = n; });

    // Column assignment: longest path from start, relaxed to fixpoint.
    // Validated configs are tiny and acyclic on non-loop edges; the guard
    // only protects against a malformed config looping forever.
    var col = {};
    g.nodes.forEach(function(n){ if (n.start) col[n.id] = 0; });
    var fwd = g.edges.filter(function(e){
      return !e.loop && byId[e.from] && byId[e.to] && byId[e.to].kind === 'agent';
    });
    var changed = true, guard = 0;
    while (changed && guard++ < 100){
      changed = false;
      fwd.forEach(function(e){
        if (col[e.from] === undefined) return;
        var want = col[e.from] + 1;
        if (!(col[e.to] >= want)){ col[e.to] = want; changed = true; }
      });
    }
    var maxCol = 0;
    g.nodes.forEach(function(n){
      if (n.kind !== 'agent') return;
      if (col[n.id] === undefined) col[n.id] = 0;
      if (col[n.id] > maxCol) maxCol = col[n.id];
    });
    var lastCol = maxCol + 1;
    g.nodes.forEach(function(n){ if (n.kind === 'human') col[n.id] = lastCol; });
    col.__end = lastCol;
    var wild = g.edges.some(function(e){ return e.from === '*'; });
    if (wild) col.__wild = maxCol;

    // Stack nodes within each column.
    var order = g.nodes.map(function(n){ return n.id; }).concat(['__end']);
    if (wild) order.push('__wild');
    var rows = {}, pos = {};
    order.forEach(function(id){
      var c = col[id] || 0;
      var r = rows[c] || 0; rows[c] = r + 1;
      pos[id] = { x: M + c*CW, y: M + r*RH };
    });
    var deepest = 0;
    Object.keys(rows).forEach(function(c){ if (rows[c] > deepest) deepest = rows[c]; });
    var width = M*2 + lastCol*CW + NW;
    var hasLoop = g.edges.some(function(e){ return e.loop; });
    var height = M*2 + deepest*RH - (RH - NH) + (hasLoop ? 46 : 0);

    var root = svgEl('svg', { viewBox: '0 0 ' + width + ' ' + height });
    var defs = svgEl('defs', {});
    var marker = svgEl('marker', { id: 'garrow', viewBox: '0 0 10 10', refX: 9, refY: 5, markerWidth: 7, markerHeight: 7, orient: 'auto-start-reverse' });
    marker.appendChild(svgEl('path', { d: 'M0 0L10 5L0 10z', fill: 'var(--ink-3)' }));
    defs.appendChild(marker);
    root.appendChild(defs);

    function edgePath(a, b, loop){
      if (loop){
        var yl = height - M + 8;
        return 'M' + (a.x + NW/2) + ' ' + (a.y + NH) +
               ' C' + (a.x + NW/2) + ' ' + yl + ' ' + (b.x + NW/2) + ' ' + yl + ' ' +
               (b.x + NW/2) + ' ' + (b.y + NH);
      }
      var x1 = a.x + NW, y1 = a.y + NH/2, x2 = b.x, y2 = b.y + NH/2;
      var mx = (x1 + x2) / 2;
      return 'M' + x1 + ' ' + y1 + ' C' + mx + ' ' + y1 + ' ' + mx + ' ' + y2 + ' ' + x2 + ' ' + y2;
    }

    // Edges first, nodes on top. A closed run adds FinalAgent -> end.
    var loops = (state && state.Loops) || {};
    var drawEdges = g.edges.slice();
    if (result && result.FinalAgent && pos[result.FinalAgent])
      drawEdges.push({ from: result.FinalAgent, on: result.FinalStatus || '', to: '__end', final: true });

    drawEdges.forEach(function(e){
      var a = pos[e.from === '*' ? '__wild' : e.from];
      var b = pos[e.to];
      if (!a || !b) return;
      var p = svgEl('path', { d: edgePath(a, b, !!e.loop), 'class': 'gedge' + (e.from === '*' ? ' dashed' : ''), 'marker-end': 'url(#garrow)' });
      if (e.signal && state && state.Phase === 'waiting_signal' && state.WaitingSignal === e.signal)
        p.setAttribute('stroke', 'var(--st-info)');
      if (e.final) p.setAttribute('stroke', stVar(result.Outcome));
      root.appendChild(p);

      var parts = [e.on];
      if (e.wait) parts.push('wait ' + e.wait);
      if (e.signal) parts.push('sig ' + e.signal);
      if (e.loop && state){
        var n = loops[e.from + '->' + e.to] || 0;
        parts.push('×' + n + ' · ' + state.BudgetRemaining + ' left');
      }
      var lx, ly;
      if (e.loop){ lx = (a.x + b.x)/2 + NW/2; ly = height - M + 2; }
      else { lx = (a.x + NW + b.x)/2; ly = (a.y + b.y)/2 + NH/2 - 8; }
      var t = svgEl('text', { x: lx, y: ly, 'class': 'glabel', 'text-anchor': 'middle' });
      t.textContent = parts.join(' · ');
      root.appendChild(t);
    });

    g.nodes.forEach(function(n){
      var p = pos[n.id];
      var color = 'var(--st-idle)';
      if (n.kind === 'human'){
        if (state && state.Phase === 'waiting_human') color = 'var(--st-info)';
      } else if (state && state.Agents && state.Agents[n.id] && state.Agents[n.id].LastStatus){
        color = stVar(state.Agents[n.id].LastStatus);
      } else if (result && result.FinalAgent === n.id && result.FinalStatus){
        color = stVar(result.FinalStatus);
      }
      if (state && state.CurrentAgent === n.id){
        var ring = svgEl('rect', { x: p.x-4, y: p.y-4, width: NW+8, height: NH+8, rx: 7, fill: 'none', stroke: 'var(--gold)', 'stroke-width': 1.4 });
        if (state.Phase === 'running') ring.setAttribute('class', 'gcurrent');
        root.appendChild(ring);
      }
      root.appendChild(svgEl('rect', { x: p.x, y: p.y, width: NW, height: NH, rx: 4, fill: 'var(--sunk)', stroke: color, 'stroke-width': 1.4 }));
      var name = svgEl('text', { x: p.x + NW/2, y: p.y + 19, 'text-anchor': 'middle', fill: 'var(--ink)', 'font-size': 12 });
      name.textContent = n.id;
      root.appendChild(name);
      var sub = svgEl('text', { x: p.x + NW/2, y: p.y + 34, 'text-anchor': 'middle', 'class': 'glabel' });
      sub.textContent = n.kind === 'human' ? 'human' : n.harness + (n.start ? ' · start' : '');
      root.appendChild(sub);
    });

    var ep = pos.__end;
    root.appendChild(svgEl('circle', { cx: ep.x + NW/2, cy: ep.y + NH/2, r: 16, fill: 'var(--sunk)', stroke: result ? stVar(result.Outcome) : 'var(--st-idle)', 'stroke-width': 1.4 }));
    var endT = svgEl('text', { x: ep.x + NW/2, y: ep.y + NH/2 + 4, 'text-anchor': 'middle', 'class': 'glabel' });
    endT.textContent = 'end';
    root.appendChild(endT);

    if (wild){
      var wp = pos.__wild;
      root.appendChild(svgEl('circle', { cx: wp.x + NW/2, cy: wp.y + NH/2, r: 12, fill: 'var(--sunk)', stroke: 'var(--ink-3)', 'stroke-dasharray': '3 3' }));
      var wT = svgEl('text', { x: wp.x + NW/2, y: wp.y + NH/2 + 4, 'text-anchor': 'middle', fill: 'var(--ink-2)', 'font-size': 12 });
      wT.textContent = '*';
      root.appendChild(wT);
    }
    return root;
  }
```

Note the wildcard marker lands in column `maxCol` (the rightmost agent column) and stacks below whatever agents are there; its dashed edge then flows forward into `human`'s column. That's the intended "small marker near its target" behavior from the spec.

- [ ] **Step 5: Wire into renderDetail**

In `renderDetail(d)`:

5a. Extend the error-box loop to include the graph error:

```js
    [d.stateError, d.resultError, d.graphError].forEach(function(msg){
      if (msg) errBox.appendChild(el('div', 'err', msg));
    });
```

5b. Directly after the error-box block, before the "Live state" section, add:

```js
    // Graph topology with live/final tint. Redrawn every poll — cheap at
    // this size, and it keeps overlay state (current agent, loop counts)
    // trivially in sync.
    var gPanel = document.getElementById('d-graph');
    var showGraph = d.graph && d.graph.nodes && d.graph.nodes.length;
    gPanel.hidden = !showGraph;
    gPanel.textContent = '';
    if (showGraph){
      gPanel.appendChild(el('h2', null, 'Graph'));
      gPanel.appendChild(renderGraph(d.graph, d.state, d.result));
    }
```

- [ ] **Step 6: Verify it compiles and tests still pass**

Run: `go build ./... && go test ./internal/ui/`
Expected: build OK (embed recompiles), tests PASS. (Browser behavior is verified in Task 4.)

- [ ] **Step 7: Commit**

```bash
git add internal/ui/index.html
git commit -m "feat(ui): render workflow graph as inline SVG with live state overlay"
```

---

### Task 4: Live verification on the mock harness + docs

**Files:**
- Modify: `docs/architecture.md` (embedded web UI section, ~line 251)
- Modify: `README.md` (~line 144, "It also serves tbot's own web UI…")

**Interfaces:**
- Consumes: everything above, plus the repo's quickstart (`make dev-server`, `make worker-mock`, `make run-example`, `make signal`).
- Produces: verified-behavior documentation updates.

- [ ] **Step 1: Start the stack**

In three background shells from the repo root:

```bash
make dev-server
```

```bash
make worker-mock
```

Wait for the worker log line showing the UI listening on `127.0.0.1:8484`, then:

```bash
make run-example
```

- [ ] **Step 2: Verify the live overlay in a browser**

Open `http://127.0.0.1:8484`, click into the run. Check, while the run progresses:

1. A "Graph" panel appears above "Live state" with nodes `coder` (marked `mock · start`), `tester`, `human`, a dashed `*` marker, and an `end` circle.
2. The current agent has a gold ring (pulsing while phase is `running`).
3. Node borders tint by last status (e.g. `tester` turns the bug color after `BUG_DETECTED`); the `tester->coder` loop edge arcs underneath labeled `BUG_DETECTED · ×n · m left` with n/m matching the "Live state" table.
4. After the run closes: the graph still renders (closed-run data path), `tester → end` edge appears labeled with the final status, and the end circle tints by outcome.

- [ ] **Step 3: Verify the human-pause highlight**

Restart the worker with the need-info script and start a fresh run:

```bash
make worker-mock MOCK_SCRIPT=examples/need-info.mock.json
```

```bash
make run-example
```

When the run parks (`waiting_human`), verify the `human` node and the wildcard `NEED_INFO` edge render in the info color, then answer via the UI's form and watch the run resume on the graph. If anything renders wrong in steps 2–3, fix `index.html`, re-run `make worker-mock`, and re-verify before proceeding.

- [ ] **Step 4: Update the docs**

In `docs/architecture.md`, in the `GET /api/runs/{workflowID}` bullet of "The embedded web UI" (~line 260), extend the composition list: after "and a listing of `<ArtifactsDir>/<run-id>/` (keyed by Temporal **run ID**, not workflow ID)", append:

```markdown
  , and a `graph` field — the config topology (agents, edges, the implicit
  `human` node) digested from the run's first history event
  (`WorkflowExecutionStarted.Input` decodes to `RunInput.Config`), available
  for running **and** closed runs. The detail page draws it as inline SVG
  with live state overlaid (current agent, per-agent status tint, loop
  traversal counts); decode failures degrade to `graphError`, independent of
  `stateError`/`resultError`. Verified live against the mock harness.
```

In `README.md` (~line 144), extend the web UI sentence "a run list, …" to mention the graph, e.g. change it to include "a live workflow graph (agents, edges, loop counts)" alongside the existing feature list. Match the sentence's existing style.

- [ ] **Step 5: Full test suite, then commit**

Run: `go test ./...`
Expected: PASS.

```bash
git add docs/architecture.md README.md
git commit -m "docs: workflow graph panel in the web UI, verified on the mock harness"
```

Stop the background `make dev-server` / `make worker-mock` processes when done.
