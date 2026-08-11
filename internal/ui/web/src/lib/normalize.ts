import type { RunDetail } from "../api/types";

// normalizeDetail coalesces every nullable collection to its empty value,
// once, at the only place detail JSON enters the app. Go marshals nil slices
// and nil maps as `null`, and State/RunResult are marshaled verbatim (adding
// json tags there would change Temporal's payload encoding) — so a closed run
// arrives with `result.Branches: null`, a single-agent run with
// `state.ActiveAgents: null`, and so on. Render code assumes the typed
// (non-null) shapes and must never see the wire's nulls.
export function normalizeDetail(raw: RunDetail): RunDetail {
  return {
    ...raw,
    artifacts: raw.artifacts ?? [],
    activities: raw.activities ?? [],
    graph: raw.graph ? { nodes: raw.graph.nodes ?? [], edges: raw.graph.edges ?? [] } : null,
    state: raw.state
      ? {
          ...raw.state,
          ActiveAgents: raw.state.ActiveAgents ?? [],
          Agents: raw.state.Agents ?? {},
          Loops: raw.state.Loops ?? {},
          Branches: raw.state.Branches ?? [],
        }
      : null,
    result: raw.result
      ? {
          ...raw.result,
          Artifacts: raw.result.Artifacts ?? [],
          Branches: raw.result.Branches ?? [],
        }
      : null,
  };
}
