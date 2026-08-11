import { describe, expect, it } from "vitest";
import type { RunDetail } from "../api/types";
import { normalizeDetail } from "./normalize";

// The regression fixture is the wire shape that blanked the detail page: a
// CLOSED run, where Go marshaled every nil slice/map as null — state absent,
// result present with Branches: null. The `as unknown as RunDetail` casts are
// the point: the wire really does violate the typed shapes.
describe("normalizeDetail", () => {
  it("coalesces a closed run's nulls (the blank-page regression)", () => {
    const wire = {
      workflowId: "tbot-1",
      runId: "r1",
      status: "completed",
      startTime: "2026-08-11T07:05:31Z",
      closeTime: "2026-08-11T07:05:56Z",
      state: null,
      result: {
        Outcome: "COMPLETED",
        FinalAgent: "tester",
        FinalStatus: "TESTED",
        Message: "ok",
        Artifacts: null,
        CostKnown: false,
        CostUSD: 0,
        Branches: null,
      },
      artifacts: null,
      graph: { nodes: null, edges: null },
      activities: null,
    } as unknown as RunDetail;

    const detail = normalizeDetail(wire);
    expect(detail.result?.Branches).toEqual([]);
    expect(detail.result?.Artifacts).toEqual([]);
    expect(detail.artifacts).toEqual([]);
    expect(detail.activities).toEqual([]);
    expect(detail.graph).toEqual({ nodes: [], edges: [] });
    expect(detail.state).toBeNull();
  });

  it("coalesces a running single-agent run's null ActiveAgents/Branches/Loops", () => {
    const wire = {
      workflowId: "tbot-2",
      runId: "r2",
      status: "running",
      startTime: "2026-08-11T08:13:47Z",
      closeTime: null,
      state: {
        Phase: "running",
        CurrentAgent: "coder",
        WaitingSignal: "",
        ActiveAgents: null,
        Agents: null,
        Loops: null,
        BudgetRemaining: 4,
        CostKnown: false,
        CostUSD: 0,
        Branches: null,
      },
      result: null,
      artifacts: [],
      graph: null,
      activities: [],
    } as unknown as RunDetail;

    const detail = normalizeDetail(wire);
    expect(detail.state?.ActiveAgents).toEqual([]);
    expect(detail.state?.Agents).toEqual({});
    expect(detail.state?.Loops).toEqual({});
    expect(detail.state?.Branches).toEqual([]);
    expect(detail.graph).toBeNull();
    expect(detail.result).toBeNull();
  });

  it("passes populated collections through untouched", () => {
    const wire = {
      workflowId: "tbot-3",
      runId: "r3",
      status: "running",
      startTime: "t",
      closeTime: null,
      state: {
        Phase: "running",
        CurrentAgent: "critic-1",
        WaitingSignal: "",
        ActiveAgents: ["critic-1", "critic-2"],
        Agents: { "critic-1": { LastStatus: "", Invocations: 1, ValidationRetries: 0 } },
        Loops: { "tester->coder": 2 },
        BudgetRemaining: 3,
        CostKnown: true,
        CostUSD: 1.5,
        Branches: [],
      },
      result: null,
      artifacts: [{ name: "a", size: 1, modTime: "t" }],
      graph: { nodes: [{ id: "coder", kind: "agent", harness: "cursor", start: true }], edges: [] },
      activities: [],
    } as unknown as RunDetail;

    const detail = normalizeDetail(wire);
    expect(detail.state?.ActiveAgents).toEqual(["critic-1", "critic-2"]);
    expect(detail.state?.Loops).toEqual({ "tester->coder": 2 });
    expect(detail.graph?.nodes).toHaveLength(1);
    expect(detail.artifacts).toHaveLength(1);
  });
});
