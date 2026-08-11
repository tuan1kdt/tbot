// RAW WIRE-SHAPED fixtures for GET /api/runs/{id} (internal/ui/server.go's
// handleRunDetail). Every value below is exactly what the Go server would
// marshal onto the wire for that scenario: Go-cased keys for State/RunResult
// (they marshal verbatim off internal/workflow.State / .RunResult — no json
// tags, see server.go's runDetail doc comment), Go nil slices/maps as JSON
// `null`, and lowerCamel keys everywhere the server owns its own struct
// (runSummary, artifactFile, activityStatus, graph/graphNode/graphEdge).
//
// These are deliberately NOT pre-normalized and NOT hand-cleaned. They must
// be fed through the app's real fetch boundary (whatever calls
// normalizeDetail on the parsed JSON) so normalizeDetail's null-coalescing
// is actually exercised by anything that consumes these fixtures — a
// fixture that already looks like normalizeDetail's output would test
// nothing (see commit 001bc8f, the blank-page-crash fix this guards).
//
// The GraphEdge.fanout wire field is a BOOLEAN (internal/ui/graph.go's
// graphEdge.Fanout, json tag "fanout,omitempty"), not the string[] that
// src/api/types.ts currently (mis)declares. A sibling task fixes that type;
// until then these fixtures use the local Raw* types below instead of the
// GraphEdge/RunDetail types in api/types.ts, so they stay correct against
// the true wire shape regardless of when that fix lands.

type RawArtifactRef = { type: string; ref: string };

type RawBranchResult = {
  Agent: string;
  Status: string;
  Message: string;
  Branch: string;
  Artifacts: RawArtifactRef[] | null;
  Error: string;
};

type RawAgentState = {
  LastStatus: string;
  Invocations: number;
  ValidationRetries: number;
  SessionID: string;
};

type RawState = {
  CurrentAgent: string;
  Phase: string;
  WaitingSignal: string;
  Agents: Record<string, RawAgentState> | null;
  Loops: Record<string, number> | null;
  BudgetRemaining: number;
  Outcome: string;
  CostUSD: number;
  CostKnown: boolean;
  ActiveAgents: string[] | null;
  Branches: RawBranchResult[] | null;
};

type RawRunResult = {
  Outcome: string;
  FinalAgent: string;
  FinalStatus: string;
  Message: string;
  Artifacts: RawArtifactRef[] | null;
  CostUSD: number;
  CostKnown: boolean;
  Branches: RawBranchResult[] | null;
};

type RawGraphNode = {
  id: string;
  kind: "agent" | "human";
  harness?: string;
  start?: boolean;
};

type RawGraphEdge = {
  from: string;
  on: string;
  to: string;
  loop?: boolean;
  wait?: string;
  signal?: string;
  fanout?: boolean;
  join?: boolean;
};

type RawGraph = {
  nodes: RawGraphNode[];
  edges: RawGraphEdge[];
};

type RawArtifactFile = { name: string; size: number; modTime: string };

type RawActivityStatus = {
  agent: string;
  line: string;
  events: number;
  elapsedSec: number;
  attempt: number;
  lastHeartbeat: string;
};

export type RawRunDetail = {
  workflowId: string;
  runId: string;
  status: string;
  startTime: string;
  closeTime: string | null;
  state: RawState | null;
  stateError?: string;
  result: RawRunResult | null;
  resultError?: string;
  artifacts: RawArtifactFile[];
  graph: RawGraph | null;
  graphError?: string;
  activities: RawActivityStatus[];
  activitiesError?: string;
};

// fanoutGraph is buildGraph's digestion of examples/fanout.json, transcribed
// field-for-field from FACTS item 15 / internal/ui/graph.go's buildGraph:
// agents sorted coder, linter, reviewer, tester (config.Config.Agents keys,
// alphabetical), then the "human" node appended last because the config has
// an edge targeting "human". Edges in declared-expansion order: the
// coder->{linter,tester} fan-out becomes a fork leg (fanout:true, carries
// On) immediately followed by a join leg (join:true, On is the zero value
// "" — graphEdge.On has no `omitempty` tag, so the key is always present)
// for each branch member in declared order, then the plain reviewer->coder
// loop edge, then the "*"->human wildcard edge.
const fanoutGraph: RawGraph = {
  nodes: [
    { id: "coder", kind: "agent", harness: "mock", start: true },
    { id: "linter", kind: "agent", harness: "mock" },
    { id: "reviewer", kind: "agent", harness: "mock" },
    { id: "tester", kind: "agent", harness: "mock" },
    { id: "human", kind: "human" },
  ],
  edges: [
    { from: "coder", on: "COMPLETED", to: "linter", fanout: true },
    { from: "linter", on: "", to: "reviewer", join: true },
    { from: "coder", on: "COMPLETED", to: "tester", fanout: true },
    { from: "tester", on: "", to: "reviewer", join: true },
    { from: "reviewer", on: "BUG_DETECTED", to: "coder", loop: true },
    { from: "*", on: "NEED_INFO", to: "human" },
  ],
};

// runningFanout: phase "running", both fan-out branches (linter, tester) in
// flight at once. Exercises: Loops populated, attempt > 1, a stale
// lastHeartbeat, and state.Branches as a Go nil slice (null) because no
// fan-out has completed yet this run. result is null — the server only
// queries GetState while running, never RunResult.
export const runningFanout: RawRunDetail = {
  workflowId: "run-fanout-001",
  runId: "temporal-run-id-aaa111",
  status: "running",
  startTime: "2026-08-11T14:02:00Z",
  closeTime: null,
  state: {
    CurrentAgent: "coder",
    Phase: "running",
    WaitingSignal: "",
    Agents: {
      coder: { LastStatus: "COMPLETED", Invocations: 1, ValidationRetries: 0, SessionID: "sess-coder-1" },
      linter: { LastStatus: "", Invocations: 1, ValidationRetries: 0, SessionID: "" },
      tester: { LastStatus: "", Invocations: 2, ValidationRetries: 1, SessionID: "" },
    },
    Loops: { "reviewer->coder": 2 },
    BudgetRemaining: 3,
    Outcome: "",
    CostUSD: 0.2456,
    CostKnown: true,
    ActiveAgents: ["linter", "tester"],
    Branches: null,
  },
  result: null,
  artifacts: [
    { name: "coder-1.raw.json", size: 842, modTime: "2026-08-11T14:03:10Z" },
    { name: "coder-1.stream.jsonl", size: 5310, modTime: "2026-08-11T14:03:10Z" },
  ],
  graph: fanoutGraph,
  activities: [
    { agent: "linter", line: "Running lint checks on src/...", events: 12, elapsedSec: 45, attempt: 1, lastHeartbeat: "2026-08-11T14:14:52Z" },
    { agent: "tester", line: "Executing test suite (3/10)...", events: 34, elapsedSec: 812, attempt: 2, lastHeartbeat: "2026-08-11T13:58:03Z" },
  ],
};

// waitingHuman: phase "waiting_human" (not "waiting_signal", so
// WaitingSignal stays "" per State.WaitingSignal's own doc comment).
// Exercises: ActiveAgents null (no fan-out in flight), the "*"->human
// wildcard edge (shared fanoutGraph already carries it), and no pending
// activities (the run is parked, not mid-invocation).
export const waitingHuman: RawRunDetail = {
  workflowId: "run-fanout-002",
  runId: "temporal-run-id-bbb222",
  status: "running",
  startTime: "2026-08-11T09:00:00Z",
  closeTime: null,
  state: {
    CurrentAgent: "reviewer",
    Phase: "waiting_human",
    WaitingSignal: "",
    Agents: {
      coder: { LastStatus: "COMPLETED", Invocations: 1, ValidationRetries: 0, SessionID: "sess-coder-2" },
      linter: { LastStatus: "COMPLETED", Invocations: 1, ValidationRetries: 0, SessionID: "" },
      tester: { LastStatus: "COMPLETED", Invocations: 1, ValidationRetries: 0, SessionID: "" },
      reviewer: { LastStatus: "NEED_INFO", Invocations: 1, ValidationRetries: 0, SessionID: "sess-reviewer-1" },
    },
    Loops: null,
    BudgetRemaining: 4,
    Outcome: "",
    CostUSD: 0.0913,
    CostKnown: true,
    ActiveAgents: null,
    Branches: [
      { Agent: "linter", Status: "COMPLETED", Message: "No issues found.", Branch: "tbot/bbb222/linter", Artifacts: [], Error: "" },
      { Agent: "tester", Status: "COMPLETED", Message: "10/10 tests passed.", Branch: "tbot/bbb222/tester", Artifacts: [], Error: "" },
    ],
  },
  result: null,
  artifacts: [
    { name: "reviewer-1.raw.json", size: 512, modTime: "2026-08-11T09:41:00Z" },
  ],
  graph: fanoutGraph,
  activities: [],
};

// closedFailed: a terminal run. state is null — handleRunDetail only queries
// GetState while running. Exercises: Branches present with a failing member
// (so the P8 closed-run branch table has real data) and a non-empty
// artifacts[].
export const closedFailed: RawRunDetail = {
  workflowId: "run-fanout-003",
  runId: "temporal-run-id-ccc333",
  status: "failed",
  startTime: "2026-08-10T18:00:00Z",
  closeTime: "2026-08-10T18:22:41Z",
  state: null,
  result: {
    Outcome: "FAILED",
    FinalAgent: "tester",
    FinalStatus: "FAILED",
    Message: "Fan-out branch \"tester\" failed: 3 assertions failed in suite integration/checkout_test.go.",
    Artifacts: [
      { type: "diff", ref: "coder-1.diff" },
    ],
    CostUSD: 0.3187,
    CostKnown: true,
    Branches: [
      { Agent: "linter", Status: "COMPLETED", Message: "No issues found.", Branch: "tbot/ccc333/linter", Artifacts: [{ type: "report", ref: "linter-1-report.md" }], Error: "" },
      { Agent: "tester", Status: "FAILED", Message: "3 assertions failed.", Branch: "tbot/ccc333/tester", Artifacts: [], Error: "exit status 1" },
    ],
  },
  artifacts: [
    { name: "coder-1.diff", size: 1204, modTime: "2026-08-10T18:05:00Z" },
    { name: "tester-1.raw.json", size: 964, modTime: "2026-08-10T18:22:30Z" },
    { name: "linter-1-report.md", size: 340, modTime: "2026-08-10T18:20:11Z" },
  ],
  graph: fanoutGraph,
  activities: [],
};

// closedCompleted: a terminal successful run whose harnesses never reported
// a cost. Exercises: CostKnown false (formatCost must render "cost unknown",
// never "$0.00") and result.Branches as a Go nil slice (null) — this run
// never traversed the fan-out edge before landing on COMPLETED.
export const closedCompleted: RawRunDetail = {
  workflowId: "run-fanout-004",
  runId: "temporal-run-id-ddd444",
  status: "completed",
  startTime: "2026-08-09T11:00:00Z",
  closeTime: "2026-08-09T11:09:12Z",
  state: null,
  result: {
    Outcome: "COMPLETED",
    FinalAgent: "reviewer",
    FinalStatus: "COMPLETED",
    Message: "All checks passed.",
    Artifacts: [
      { type: "branch", ref: "tbot/ddd444/reviewer" },
    ],
    CostUSD: 0,
    CostKnown: false,
    Branches: null,
  },
  artifacts: [
    { name: "reviewer-1.raw.json", size: 601, modTime: "2026-08-09T11:09:00Z" },
  ],
  graph: fanoutGraph,
  activities: [],
};
