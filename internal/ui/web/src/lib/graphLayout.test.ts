import { describe, expect, it } from "vitest";
import type { Graph, RunResult, State } from "../api/types";
import { buildGraphLayout, decorateGraph, G, hits } from "./graphLayout";

// The fixture is internal/ui/graph.go's digestion of examples/fanout.json,
// transcribed field for field: agent nodes sorted by name with the human node
// last, and one config fan-out edge expanded into a FORK leg (carries `on`,
// fanout: true) immediately followed by its JOIN leg (empty `on`, join: true)
// per branch member in declared order.
const fanoutGraph: Graph = {
  nodes: [
    { id: "coder", kind: "agent", harness: "mock", start: true },
    { id: "linter", kind: "agent", harness: "mock", start: false },
    { id: "reviewer", kind: "agent", harness: "mock", start: false },
    { id: "tester", kind: "agent", harness: "mock", start: false },
    { id: "human", kind: "human", harness: "", start: false },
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

const nodeAt = (layout: ReturnType<typeof buildGraphLayout>, id: string) => {
  const node = layout.nodes.find((n) => n.node.id === id);
  if (!node) throw new Error(`node ${id} not laid out`);
  return node;
};

// Every number in a path is part of a coordinate pair (the routed polylines
// emit only M/L/Q, all of which take whole points), so pairing them off is a
// faithful read of where the line actually goes.
const pointsOf = (d: string): Array<{ x: number; y: number }> => {
  const nums = (d.match(/-?\d+(\.\d+)?/g) ?? []).map(Number);
  const pts: Array<{ x: number; y: number }> = [];
  for (let i = 0; i + 1 < nums.length; i += 2) pts.push({ x: nums[i], y: nums[i + 1] });
  return pts;
};

describe("buildGraphLayout", () => {
  const layout = buildGraphLayout(fanoutGraph);

  it("assigns longest-path columns across the fan-out", () => {
    expect(nodeAt(layout, "coder").col).toBe(0);
    expect(nodeAt(layout, "linter").col).toBe(1);
    expect(nodeAt(layout, "tester").col).toBe(1);
    expect(nodeAt(layout, "reviewer").col).toBe(2);
    expect(layout.maxAgentCol).toBe(2);
  });

  it("centres every column on the same mid-line instead of top-pinning it", () => {
    expect(layout.midY).toBe(145);
    expect([nodeAt(layout, "coder").cx, nodeAt(layout, "coder").cy]).toEqual([84, 145]);
    expect([nodeAt(layout, "linter").cx, nodeAt(layout, "linter").cy]).toEqual([324, 80]);
    expect([nodeAt(layout, "tester").cx, nodeAt(layout, "tester").cy]).toEqual([324, 210]);
    expect([nodeAt(layout, "reviewer").cx, nodeAt(layout, "reviewer").cy]).toEqual([564, 145]);
    // the lopsidedness guard: the 2-node column straddles the mid-line that
    // the 1-node columns sit on, rather than stacking down from row 0.
    const linter = nodeAt(layout, "linter").cy;
    const tester = nodeAt(layout, "tester").cy;
    expect(linter).toBeLessThan(layout.midY);
    expect(tester).toBeGreaterThan(layout.midY);
    expect(linter + tester).toBe(2 * layout.midY);
  });

  it("puts the human diamond and the wildcard marker in the lane below the band", () => {
    expect(layout.human).toEqual({ id: "human", cx: 324, cy: 293, d: G.HUMAN_D });
    expect(layout.wild).toEqual({ cx: 84, cy: 293, r: 12 });
    expect(layout.end).toEqual({ x: 719, y: 145 });
    expect(layout.width).toBe(778);
    expect(layout.height).toBe(402);
  });

  it("classifies fork, join and arc legs off the boolean wire fields", () => {
    const kinds = layout.edges.map((e) => e.kind);
    expect(kinds).toEqual(["fork", "join", "fork", "join", "arc", "human-in"]);
    expect(layout.edges.filter((e) => e.arc)).toHaveLength(1);
    expect(layout.edges.find((e) => e.arc)!.edge.from).toBe("reviewer");
  });

  it("labels the fan once and the join bundle once, never per leg", () => {
    expect(layout.groupLabels).toHaveLength(2);
    const fan = layout.groupLabels.find((l) => l.kind === "fanout")!;
    const join = layout.groupLabels.find((l) => l.kind === "join")!;
    expect(fan.id).toBe("fanout:coder|COMPLETED");
    expect(fan.n).toBe(2);
    expect(fan.text).toBe("fan-out ·2");
    expect([fan.x, fan.y]).toEqual([252, 117]);
    expect(fan.chip?.text).toBe("COMPLETED");
    expect(join.id).toBe("join:reviewer");
    expect(join.n).toBe(0);
    expect(join.text).toBe("join");
    expect([join.x, join.y]).toEqual([492, 125]);
    // the four fork/join legs carry no chip of their own; only the wildcard
    // edge into the human does.
    const chipped = layout.edges.filter((e) => e.chip);
    expect(chipped.map((e) => e.kind)).toEqual(["arc", "human-in"]);
    expect(chipped.find((e) => e.kind === "human-in")!.chip!.text).toBe("NEED_INFO");
  });

  it("gives every label its own position", () => {
    const spots = [
      ...layout.edges.filter((e) => e.chip).map((e) => `${e.chip!.x},${e.chip!.y}`),
      ...layout.groupLabels.map((l) => `${l.x},${l.y}`),
      ...layout.groupLabels.filter((l) => l.chip).map((l) => `${l.chip!.x},${l.chip!.y}`),
    ];
    expect(new Set(spots).size).toBe(spots.length);
  });

  it("routes the return arc in its own lane, clear of every node box", () => {
    const arc = layout.edges.find((e) => e.arc)!;
    expect(arc.lane).toBe(0);
    expect(arc.laneY).toBe(372);
    expect(layout.loopLanes).toBe(1);
    expect(arc.chip).toEqual({
      id: "arc:4:reviewer->coder:BUG_DETECTED",
      text: "BUG_DETECTED",
      x: 324,
      y: 372,
      anchor: "middle",
    });
    // below every node, but inside the canvas — not the old dive to height-12.
    const lowest = Math.max(...layout.nodes.map((n) => n.y + G.NODE_H));
    expect(arc.laneY!).toBeGreaterThan(lowest);
    expect(arc.laneY!).toBeLessThan(layout.height - G.PAD_BOTTOM + 1);
    for (const p of pointsOf(arc.d)) {
      for (const n of layout.nodes) {
        const inside = p.x > n.x && p.x < n.x + G.NODE_W && p.y > n.y && p.y < n.y + G.NODE_H;
        expect(inside, `${p.x},${p.y} inside ${n.node.id}`).toBe(false);
      }
    }
  });

  it("connects the end node: a pending stub per sink while the run is open", () => {
    expect(layout.sinks).toEqual(["reviewer"]);
    expect(layout.terminals).toHaveLength(1);
    expect(layout.terminals[0].kind).toBe("sink");
    expect(layout.terminals[0].from).toBe("reviewer");
    expect(layout.terminals[0].d).toBe("M634 145 L684 145");
  });

  it("is a pure function of the graph", () => {
    expect(buildGraphLayout(structuredClone(fanoutGraph))).toEqual(layout);
    expect(buildGraphLayout(fanoutGraph)).toEqual(buildGraphLayout(fanoutGraph));
    expect(buildGraphLayout(fanoutGraph)).toEqual(layout);
  });
});

// The fan-out fixture's three swept chips happen to start disjoint, so it
// exercises the sweep's bookkeeping but never its nudge branch. This fixture
// forces the collision the sweep exists for: two forward edges between the
// SAME pair of single-row columns, so both chips are emitted at the identical
// midpoint (P2's "a forward label and a return-arc label between the same pair
// render on top of each other and are unreadable").
const collidingGraph: Graph = {
  nodes: [
    { id: "planner", kind: "agent", harness: "mock", start: true },
    { id: "coder", kind: "agent", harness: "mock", start: false },
  ],
  edges: [
    { from: "planner", on: "COMPLETED", to: "coder" },
    { from: "planner", on: "BUG_DETECTED", to: "coder" },
  ],
};

describe("buildGraphLayout — chip de-collision sweep", () => {
  const layout = buildGraphLayout(collidingGraph);
  const chips = layout.edges.map((e) => e.chip!).filter(Boolean);

  it("emits both chips at the same midpoint before the sweep moves them", () => {
    expect(chips).toHaveLength(2);
    // Same x proves they really do share a midpoint: the collision is real,
    // not a fixture that merely happens to be near.
    expect(chips[0].x).toBe(chips[1].x);
  });

  it("actually nudges — the second chip moves by a whole number of CHIP_STEPs", () => {
    const dy = chips[1].y - chips[0].y;
    expect(dy).not.toBe(0);
    expect(Math.abs(dy) % G.CHIP_STEP).toBe(0);
    // The first item in the sweep always commits dy=0 (nothing is placed yet),
    // so the movement is the SECOND chip's, i.e. the nudge branch ran.
    expect(chips[0].y).toBe(72);
    expect(chips[1].y).toBe(72 - 2 * G.CHIP_STEP);
  });

  it("leaves no two placed boxes overlapping, by the sweep's own predicate", () => {
    expect(layout.chipBoxes).toHaveLength(2);
    for (let i = 0; i < layout.chipBoxes.length; i++) {
      for (let j = i + 1; j < layout.chipBoxes.length; j++) {
        expect(hits(layout.chipBoxes[i], layout.chipBoxes[j]), `box ${i} overlaps box ${j}`).toBe(false);
      }
    }
  });

  it("holds for the fan-out fixture's chips too", () => {
    const fan = buildGraphLayout(fanoutGraph);
    for (let i = 0; i < fan.chipBoxes.length; i++) {
      for (let j = i + 1; j < fan.chipBoxes.length; j++) {
        expect(hits(fan.chipBoxes[i], fan.chipBoxes[j]), `box ${i} overlaps box ${j}`).toBe(false);
      }
    }
  });

  // A chip nudged onto a node reads no better than two chips stacked, and the
  // sweep used to ignore nodes entirely: a wildcard NEED_INFO chip landed on
  // top of a branch node on a real four-agent graph.
  it("keeps chips clear of node boxes, not just of other chips", () => {
    const fan = buildGraphLayout(fanoutGraph);
    const nodes = fan.nodes.map((n) => ({ x: n.x, y: n.y, w: G.NODE_W, h: G.NODE_H }));
    for (const box of fan.chipBoxes) {
      for (const node of nodes) {
        expect(hits(box, node), `chip at ${box.x},${box.y} overlaps node at ${node.x},${node.y}`).toBe(false);
      }
    }
  });
});

describe("decorateGraph", () => {
  const layout = buildGraphLayout(fanoutGraph);
  const runningState: State = {
    Phase: "running",
    CurrentAgent: "coder",
    WaitingSignal: "",
    ActiveAgents: ["linter", "tester"],
    Agents: {
      coder: { LastStatus: "COMPLETED", Invocations: 1, ValidationRetries: 0 },
      linter: { LastStatus: "", Invocations: 1, ValidationRetries: 0 },
      tester: { LastStatus: "", Invocations: 1, ValidationRetries: 0 },
    },
    Loops: { "reviewer->coder": 2 },
    BudgetRemaining: 3,
    CostKnown: true,
    CostUSD: 0.24,
    Branches: [],
  };
  const arcChipId = layout.edges.find((e) => e.arc)!.chip!.id;

  it("renders the loop chip from Loops and BudgetRemaining", () => {
    const deco = decorateGraph(layout, runningState, null);
    expect(deco.chipText[arcChipId]).toBe("BUG_DETECTED · ×2 · 3 left");
    expect(deco.chipVariant[arcChipId]).toBe("plain");
  });

  it("tints the loop --warning once the budget is spent", () => {
    const deco = decorateGraph(layout, { ...runningState, BudgetRemaining: 0 }, null);
    const idx = layout.edges.findIndex((e) => e.arc);
    expect(deco.chipText[arcChipId]).toBe("BUG_DETECTED · ×2 · 0 left");
    expect(deco.chipVariant[arcChipId]).toBe("warning");
    expect(deco.edgeTint[String(idx)]).toBe("warning");
  });

  it("pulses every in-flight fan-out branch at once and nothing else", () => {
    const deco = decorateGraph(layout, runningState, null);
    expect(deco.nodePulse).toEqual({ human: false, coder: false, linter: true, tester: true, reviewer: false });
    expect(deco.nodeStyle.linter).toBe("inflight");
    expect(deco.nodeStyle.tester).toBe("inflight");
    expect(deco.nodeStyle.coder).toBe("finished");
    expect(deco.nodeStyle.reviewer).toBe("unrun");
    expect(deco.endTint).toBe("unknown");
  });

  it("marks the fan pending only while no branch has run", () => {
    const untouched: State = { ...runningState, ActiveAgents: [], CurrentAgent: "coder", Agents: {} };
    expect(decorateGraph(layout, untouched, null).chipText["fanout:coder|COMPLETED"]).toBe("fan-out ·2 (pending)");
    expect(decorateGraph(layout, runningState, null).chipText["fanout:coder|COMPLETED"]).toBe("fan-out ·2");
  });

  it("waits on the human edge while parked, and pulses it", () => {
    const parked: State = { ...runningState, Phase: "waiting_human", ActiveAgents: [] };
    const deco = decorateGraph(layout, parked, null);
    const idx = layout.edges.findIndex((e) => e.kind === "human-in");
    expect(deco.edgeTint[String(idx)]).toBe("waiting");
    expect(deco.edgePulse[String(idx)]).toBe(true);
    expect(deco.nodePulse.human).toBe(true);
  });

  it("draws the final edge from result.FinalAgent on a closed run", () => {
    const result: RunResult = {
      Outcome: "FAILED",
      FinalAgent: "reviewer",
      FinalStatus: "FAILED",
      Message: "reviewer gave up",
      Artifacts: [],
      CostKnown: false,
      CostUSD: 0,
      Branches: [],
    };
    const deco = decorateGraph(layout, null, result);
    expect(deco.terminals).toHaveLength(1);
    expect(deco.terminals[0].kind).toBe("final");
    expect(deco.terminals[0].from).toBe("reviewer");
    expect(deco.terminals[0].tint).toBe("failure");
    expect(deco.terminals[0].dashed).toBe(false);
    expect(deco.terminals[0].chip?.text).toBe("FAILED");
    expect(deco.endTint).toBe("failure");
    // no State on a closed run: never invent a traversal count or a budget.
    expect(deco.chipText[arcChipId]).toBe("BUG_DETECTED");
    expect(Object.values(deco.nodePulse).some(Boolean)).toBe(false);
  });

  it("degrades to a detached stub when the outcome has no final agent", () => {
    const escalated: RunResult = {
      Outcome: "ESCALATED",
      FinalAgent: "",
      FinalStatus: "",
      Message: "",
      Artifacts: [],
      CostKnown: false,
      CostUSD: 0,
      Branches: [],
    };
    const deco = decorateGraph(layout, null, escalated);
    expect(deco.terminals).toEqual([
      { from: null, kind: "detached", d: "M644 145 L684 145", tint: "warning", dashed: true, width: 1.5 },
    ]);
  });
});
