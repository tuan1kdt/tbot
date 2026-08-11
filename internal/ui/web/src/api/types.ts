export type RunSummary = {
  workflowId: string;
  runId: string;
  status: string;
  startTime: string;
  closeTime: string | null;
};

export type RunsResponse = {
  runs: RunSummary[];
};

export type ArtifactFile = {
  name: string;
  size: number;
  modTime: string;
};

export type ActivityStatus = {
  agent: string;
  line: string;
  events: number;
  elapsedSec: number;
  attempt: number;
  lastHeartbeat: string;
};

export type AgentState = {
  LastStatus: string;
  Invocations: number;
  ValidationRetries: number;
};

export type BranchResult = {
  Agent: string;
  Status: string;
  Message: string;
  Branch: string;
  Artifacts: { type: string; ref: string }[];
  Error: string;
};

export type State = {
  Phase: string;
  CurrentAgent: string;
  WaitingSignal: string;
  ActiveAgents: string[];
  Agents: Record<string, AgentState>;
  Loops: Record<string, number>;
  BudgetRemaining: number;
  CostKnown: boolean;
  CostUSD: number;
  Branches: BranchResult[];
};

export type RunResult = {
  Outcome: string;
  FinalAgent: string;
  FinalStatus: string;
  Message: string;
  Artifacts: { type: string; ref: string }[];
  CostKnown: boolean;
  CostUSD: number;
  Branches: BranchResult[];
};

export type GraphNode = {
  id: string;
  kind: "agent" | "human";
  harness: string;
  start: boolean;
};

export type GraphEdge = {
  from: string;
  on: string;
  to: string;
  loop?: boolean;
  wait?: string;
  signal?: string;
  // fanout is a BOOLEAN on the wire, not a branch list: internal/ui/graph.go's
  // buildGraph expands one config fan-out edge into a fork leg per branch
  // member (from: source, to: branch, fanout: true) each followed by a join leg
  // (from: branch, to: joinAgent, join: true), and graphEdge.Fanout is a bool
  // with json tag "fanout,omitempty".
  fanout?: boolean;
  join?: boolean;
};

export type Graph = {
  nodes: GraphNode[];
  edges: GraphEdge[];
};

export type RunDetail = RunSummary & {
  state: State | null;
  stateError?: string;
  result: RunResult | null;
  resultError?: string;
  artifacts: ArtifactFile[];
  graph: Graph | null;
  graphError?: string;
  activities: ActivityStatus[];
  activitiesError?: string;
};
