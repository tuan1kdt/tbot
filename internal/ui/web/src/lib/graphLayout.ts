import type { Graph, GraphEdge, GraphNode, RunResult, State } from "../api/types";
import { statusToken } from "./status";
import type { StatusToken } from "./status";

// Workflow graph geometry and tinting, both pure: pre-digested `graph` JSON in,
// absolute SVG coordinates out; layout + `state`/`result` in, colour tokens and
// chip strings out. No React, no DOM, no measurement — so both halves are
// unit-testable without a browser (see PARITY.md's P4 layout test).
//
// The split is load-bearing, not cosmetic: buildGraphLayout must not see poll
// data, or nodes and labels would move on every 2s refresh (design spec §2
// "Motion — never animates: graph node position, polling refresh itself").
// Keeping State/RunResult out of its signature is the mechanical guarantee.
//
// Text widths are ESTIMATED arithmetically (G.CHIP_CHAR_W), never measured: SVG
// text metrics need a rendered document, and the estimate only has to be good
// enough to detect chip overlap.

export const G = {
  NODE_W: 120,
  NODE_H: 52,
  COL_PITCH: 240,
  GUTTER: 120, // === COL_PITCH - NODE_W
  ROW_PITCH: 130,
  PAD_X: 24,
  PAD_TOP: 54,
  PAD_BOTTOM: 30,
  END_GAP: 65,
  END_R: 30,
  END_HALO_R: 34.5,
  HUMAN_D: 90,
  HUMAN_GAP: 12,
  LOOP_GAP: 34,
  LOOP_LANE_PITCH: 26,
  CORNER_R: 12,
  CHIP_H: 18,
  CHIP_CHAR_W: 5.6, // 9.5px IBM Plex Mono advance, rounded down
  CHIP_PAD_X: 7,
  CHIP_STEP: 16,
  // Baseline gap between a group label and the status chip stacked above it.
  // ChipLabel centres its box on chip.y, so the box reaches chip.y + CHIP_H/2;
  // the label's glyphs start ~9.5px above its own baseline. Anything under
  // CHIP_H/2 + 9.5 = 18.5 draws the label inside the chip box.
  GROUP_CHIP_DY: 21,
} as const;

// muted/faint are the two non-status strokes: edges that have no status of
// their own (traversed vs. not). They are deliberately NOT in lib/status.ts —
// that module owns the one status->token map and nothing else may extend it.
export type Tint = StatusToken | "muted" | "faint";

export type Anchor = "start" | "middle" | "end";

export type Point = { x: number; y: number };

export type Box = { x: number; y: number; w: number; h: number };

export type Chip = {
  id: string;
  text: string;
  x: number;
  y: number;
  anchor: Anchor;
};

export type LaidOutNode = {
  node: GraphNode;
  col: number;
  row: number;
  x: number; // box top-left
  y: number;
  cx: number;
  cy: number;
};

export type EdgeKind = "forward" | "fork" | "join" | "arc" | "human-in" | "human-out";

export type LaidOutEdge = {
  edge: GraphEdge;
  kind: EdgeKind;
  d: string;
  arc: boolean;
  lane?: number;
  laneY?: number;
  chip?: Chip;
};

export type GroupLabel = {
  id: string;
  kind: "fanout" | "join";
  n: number; // fan width; 0 for a join bundle
  members: GraphEdge[];
  text: string;
  chip?: Chip; // line 1 (the forking status); fan groups only
  x: number; // line 2 anchor; the chip sits GROUP_CHIP_DY above it
  y: number;
  anchor: Anchor;
};

export type Terminal = {
  from: string | null;
  kind: "sink" | "final" | "detached";
  d: string;
};

export type GraphLayout = {
  // agents only: the human node lives in its own lane below the band and is
  // drawn as a diamond, not a box (see `human`).
  nodes: LaidOutNode[];
  edges: LaidOutEdge[];
  groupLabels: GroupLabel[];
  // terminals here are the OPEN-run reading: one pending stub per sink agent
  // (or one detached stub when the graph is fully cyclic). The closed-run
  // terminal depends on result.FinalAgent and is produced by decorateGraph,
  // which is the only half of this module allowed to see a result.
  terminals: Terminal[];
  end: Point;
  human?: { id: string; cx: number; cy: number; d: number };
  wild?: { cx: number; cy: number; r: number };
  sinks: string[];
  loopLanes: number;
  chipBoxes: Box[];
  width: number;
  height: number;
  midY: number;
  maxAgentCol: number;
};

const r = Math.round;

const median = (xs: number[]): number => {
  const s = xs.slice().sort((a, b) => a - b);
  return (s[Math.floor((s.length - 1) / 2)] + s[Math.ceil((s.length - 1) / 2)]) / 2;
};

const chipWidth = (text: string): number => G.CHIP_PAD_X * 2 + G.CHIP_CHAR_W * text.length;

const aabb = (x: number, y: number, w: number, h: number, anchor: Anchor): Box => ({
  x: anchor === "middle" ? x - w / 2 : anchor === "end" ? x - w : x,
  y: y - h / 2,
  w,
  h,
});

// Exported so the collision test can assert non-overlap with the SAME
// predicate the sweep uses, instead of re-deriving one that could drift.
export const hits = (a: Box, b: Box): boolean =>
  a.x - 2 < b.x + b.w && b.x - 2 < a.x + a.w && a.y - 2 < b.y + b.h && b.y - 2 < a.y + a.h;

type SweepItem = { x: number; y: number; w: number; h: number; anchor: Anchor; commit: (dy: number) => void };

const NUDGES = [0, -1, 1, -2, 2, -3, 3];

// Deterministic de-collision: try the base anchor, then alternate outward in
// CHIP_STEP increments. Input is derived from `graph` alone, so the output is
// identical on every poll — this is what keeps two labels sharing a midpoint
// from rendering on top of each other without introducing jitter.
// `obstacles` are boxes a chip must clear but never joins: node boxes. A chip
// nudged onto a node is as unreadable as two chips stacked, but the node is not
// free to move, and it must stay out of `placed` because that array is the
// chips-only baseline decorateGraph sweeps the terminal chip against.
function runSweep(items: SweepItem[], placed: Box[], obstacles: Box[] = []): void {
  for (const item of items) {
    let box = aabb(item.x, item.y, item.w, item.h, item.anchor);
    let dy = 0;
    for (const t of NUDGES) {
      dy = t * G.CHIP_STEP;
      box = aabb(item.x, item.y + dy, item.w, item.h, item.anchor);
      if (!placed.some((p) => hits(p, box)) && !obstacles.some((p) => hits(p, box))) break;
    }
    placed.push(box);
    item.commit(dy);
  }
}

// roundedPath turns an orthogonal (or any) polyline into a path with radiused
// corners. Zero-length legs are skipped so a degenerate vertex cannot emit NaN.
function roundedPath(pts: Point[], radius: number): string {
  const dist = (a: Point, b: Point) => Math.hypot(b.x - a.x, b.y - a.y);
  let d = `M${r(pts[0].x)} ${r(pts[0].y)}`;
  for (let i = 1; i < pts.length - 1; i++) {
    const p = pts[i];
    const a = pts[i - 1];
    const b = pts[i + 1];
    const din = dist(a, p);
    const dout = dist(p, b);
    if (din === 0 || dout === 0) continue;
    const rad = Math.min(radius, din / 2, dout / 2);
    const pin = { x: p.x + ((a.x - p.x) / din) * rad, y: p.y + ((a.y - p.y) / din) * rad };
    const pout = { x: p.x + ((b.x - p.x) / dout) * rad, y: p.y + ((b.y - p.y) / dout) * rad };
    d += ` L${r(pin.x)} ${r(pin.y)} Q${r(p.x)} ${r(p.y)} ${r(pout.x)} ${r(pout.y)}`;
  }
  const last = pts[pts.length - 1];
  return `${d} L${r(last.x)} ${r(last.y)}`;
}

const cubic = (x1: number, y1: number, x2: number, y2: number): string => {
  const mx = (x1 + x2) / 2;
  return `M${r(x1)} ${r(y1)} C${r(mx)} ${r(y1)} ${r(mx)} ${r(y2)} ${r(x2)} ${r(y2)}`;
};

// edgeText composes the label an edge carries. Join legs land on the empty
// string (graph.go leaves their `on` zero) and therefore get no chip at all.
const edgeText = (edge: GraphEdge): string => {
  const parts: string[] = [];
  if (edge.on) parts.push(edge.on);
  if (edge.wait) parts.push(`wait ${edge.wait}`);
  if (edge.signal) parts.push(`sig ${edge.signal}`);
  return parts.join(" · ");
};

export function buildGraphLayout(graph: Graph): GraphLayout {
  const byId = new Map(graph.nodes.map((node) => [node.id, node]));

  // --- columns: longest path over non-loop agent->agent edges -------------
  // Unchanged from the original renderGraph: the DFS flags back edges that the
  // config did NOT mark loop:true, so a cycle cannot wedge the relaxation.
  const col = new Map<string, number>();
  graph.nodes.forEach((node) => {
    if (node.start) col.set(node.id, 0);
  });
  const fwd = graph.edges.filter(
    (edge) => !edge.loop && byId.get(edge.from)?.kind === "agent" && byId.get(edge.to)?.kind === "agent",
  );
  const adj = new Map<string, GraphEdge[]>();
  fwd.forEach((edge) => {
    const list = adj.get(edge.from) ?? [];
    list.push(edge);
    adj.set(edge.from, list);
  });
  const visitOrder = graph.nodes
    .filter((node) => node.kind === "agent" && node.start)
    .concat(graph.nodes.filter((node) => node.kind === "agent" && !node.start))
    .map((node) => node.id);
  const color = new Map<string, number>();
  const back = new Set<GraphEdge>();
  for (const startId of visitOrder) {
    if (color.get(startId)) continue;
    const stack: Array<{ id: string; i: number }> = [{ id: startId, i: 0 }];
    color.set(startId, 1);
    while (stack.length > 0) {
      const top = stack[stack.length - 1];
      const edges = adj.get(top.id) ?? [];
      if (top.i < edges.length) {
        const edge = edges[top.i++];
        if (color.get(edge.to) === 1) back.add(edge);
        else if (!color.get(edge.to)) {
          color.set(edge.to, 1);
          stack.push({ id: edge.to, i: 0 });
        }
      } else {
        color.set(top.id, 2);
        stack.pop();
      }
    }
  }
  const relax = fwd.filter((edge) => !back.has(edge));
  let changed = true;
  let guard = 0;
  while (changed && guard++ < 100) {
    changed = false;
    for (const edge of relax) {
      const from = col.get(edge.from);
      if (from === undefined) continue;
      const wanted = from + 1;
      const current = col.get(edge.to) ?? -1;
      if (current < wanted) {
        col.set(edge.to, wanted);
        changed = true;
      }
    }
  }
  let maxAgentCol = 0;
  graph.nodes.forEach((node) => {
    if (node.kind !== "agent") return;
    if (!col.has(node.id)) col.set(node.id, 0);
    maxAgentCol = Math.max(maxAgentCol, col.get(node.id) ?? 0);
  });
  const colOf = (id: string): number => col.get(id) ?? 0;
  const nodeX = (c: number): number => G.PAD_X + c * G.COL_PITCH;
  const nodeCX = (c: number): number => nodeX(c) + G.NODE_W / 2;
  const gutterLeftOf = (c: number): number => nodeX(c) - G.GUTTER / 2;
  const gutterRightOf = (c: number): number => nodeX(c) + G.NODE_W + G.GUTTER / 2;

  // --- rows: stable seed, fixed 4-pass median sweep, vertical centring ----
  // graph.nodes is sorted by name server-side and byte-identical on every
  // poll, so the seed is too; the pass count is fixed rather than "until
  // stable" so the sweep cannot oscillate between two equal-cost orderings.
  const order: string[][] = Array.from({ length: maxAgentCol + 1 }, () => []);
  graph.nodes.forEach((node) => {
    if (node.kind === "agent") order[colOf(node.id)].push(node.id);
  });
  const rank = new Map<string, number>();
  const reindex = (c: number) => order[c].forEach((id, i) => rank.set(id, i));
  order.forEach((_, c) => reindex(c));
  const preds = new Map<string, string[]>();
  const succs = new Map<string, string[]>();
  relax.forEach((edge) => {
    preds.set(edge.to, (preds.get(edge.to) ?? []).concat(edge.from));
    succs.set(edge.from, (succs.get(edge.from) ?? []).concat(edge.to));
  });
  const sweep = (neighbours: Map<string, string[]>, columns: number[]) => {
    for (const c of columns) {
      const keys = new Map<string, number>();
      for (const v of order[c]) {
        const ns = (neighbours.get(v) ?? [])
          .map((u) => rank.get(u))
          .filter((k): k is number => k !== undefined);
        keys.set(v, ns.length ? median(ns) : (rank.get(v) ?? 0));
      }
      // 3-level tie-break: barycentre, then previous rank, then id ascending.
      order[c] = order[c]
        .slice()
        .sort(
          (a, b) =>
            (keys.get(a) ?? 0) - (keys.get(b) ?? 0) ||
            (rank.get(a) ?? 0) - (rank.get(b) ?? 0) ||
            (a < b ? -1 : a > b ? 1 : 0),
        );
      reindex(c);
    }
  };
  const up = order.map((_, c) => c).filter((c) => c >= 1);
  const down = up.map((c) => c - 1).reverse();
  sweep(preds, up);
  sweep(succs, down);
  sweep(preds, up);
  sweep(succs, down);

  const rowsMax = order.reduce((acc, ids) => Math.max(acc, ids.length), 1);
  const midY = G.PAD_TOP + ((rowsMax - 1) / 2) * G.ROW_PITCH + G.NODE_H / 2;
  const laid = new Map<string, LaidOutNode>();
  order.forEach((ids, c) => {
    ids.forEach((id, i) => {
      const cy = r(midY + (i - (ids.length - 1) / 2) * G.ROW_PITCH);
      laid.set(id, {
        node: byId.get(id)!,
        col: c,
        row: i,
        x: r(nodeX(c)),
        y: r(cy - G.NODE_H / 2),
        cx: r(nodeCX(c)),
        cy,
      });
    });
  });
  const bottomBandY = midY + ((rowsMax - 1) / 2) * G.ROW_PITCH + G.NODE_H / 2;

  // --- the human / wildcard lane, below the agent band --------------------
  const humanNode = graph.nodes.find((node) => node.kind === "human");
  const hasWild = graph.edges.some((edge) => edge.from === "*");
  const laneTopY = bottomBandY + G.HUMAN_GAP;
  const laneCY = laneTopY + G.HUMAN_D / 2;
  let human: GraphLayout["human"];
  if (humanNode) {
    const inbound = graph.edges.filter(
      (edge) => edge.to === humanNode.id && edge.from !== "*" && byId.get(edge.from)?.kind === "agent",
    );
    const base = inbound.length ? Math.min(...inbound.map((edge) => colOf(edge.from))) : 0;
    // Forced to >= 1 whenever a wildcard marker exists, so the two never share
    // a column slot in the lane.
    const humanCol = hasWild ? Math.max(1, base) : base;
    human = { id: humanNode.id, cx: r(nodeCX(humanCol)), cy: r(laneCY), d: G.HUMAN_D };
  }
  const wild = hasWild ? { cx: r(nodeCX(0)), cy: r(laneCY), r: 12 } : undefined;

  // --- back edges: one lane per non-overlapping x-span --------------------
  const isArced = (edge: GraphEdge): boolean => {
    const from = byId.get(edge.from);
    const to = byId.get(edge.to);
    if (!from || !to || from.kind !== "agent" || to.kind !== "agent") return false;
    return Boolean(edge.loop) || colOf(edge.to) <= colOf(edge.from);
  };
  type ArcInfo = { xa: number; xb: number; lane: number; laneY: number };
  const arcInfo = new Map<GraphEdge, ArcInfo>();
  const arcEdges = graph.edges.filter(isArced);
  arcEdges.forEach((edge) => {
    let xa = gutterLeftOf(colOf(edge.from));
    let xb = gutterRightOf(colOf(edge.to));
    if (xa - xb < 40) {
      // Adjacent columns or a self-loop: the two gutters coincide, so open a
      // fixed 40px mouth around their midpoint instead of a zero-width dive.
      const m = (xa + xb) / 2;
      xa = m + 20;
      xb = m - 20;
    }
    arcInfo.set(edge, { xa, xb, lane: 0, laneY: 0 });
  });
  const spans: Array<Array<[number, number]>> = [];
  arcEdges
    .slice()
    .sort((a, b) => {
      const ia = arcInfo.get(a)!;
      const ib = arcInfo.get(b)!;
      return (
        Math.min(ia.xa, ia.xb) - Math.min(ib.xa, ib.xb) ||
        Math.max(ia.xa, ia.xb) - Math.max(ib.xa, ib.xb) ||
        (a.from < b.from ? -1 : a.from > b.from ? 1 : 0) ||
        (a.to < b.to ? -1 : a.to > b.to ? 1 : 0) ||
        (a.on < b.on ? -1 : a.on > b.on ? 1 : 0)
      );
    })
    .forEach((edge) => {
      const info = arcInfo.get(edge)!;
      const lo = Math.min(info.xa, info.xb) - 30;
      const hi = Math.max(info.xa, info.xb) + 30;
      let k = 0;
      while ((spans[k] ?? []).some(([s, e]) => lo < e && s < hi)) k++;
      (spans[k] ??= []).push([lo, hi]);
      info.lane = k;
    });
  // The channel starts below EVERY node, including the human/wildcard lane, so
  // no return arc can cross a node box.
  const laneBottom = humanNode || hasWild ? laneTopY + G.HUMAN_D : bottomBandY;
  const loopChannelTop = laneBottom + G.LOOP_GAP;
  arcInfo.forEach((info) => {
    info.laneY = r(loopChannelTop + info.lane * G.LOOP_LANE_PITCH);
  });

  // --- canvas -------------------------------------------------------------
  const maxLaneY = arcEdges.reduce((acc, edge) => Math.max(acc, arcInfo.get(edge)!.laneY), 0);
  const contentBottom = arcEdges.length ? maxLaneY : laneBottom;
  const height = r(contentBottom + G.PAD_BOTTOM);
  const endCX = r(nodeX(maxAgentCol) + G.NODE_W + G.END_GAP + G.END_R);
  const width = r(endCX + G.END_R + 5 + G.PAD_X);
  const end: Point = { x: endCX, y: r(midY) };

  // --- edges --------------------------------------------------------------
  const edges: LaidOutEdge[] = [];
  const chipAt = (id: string, text: string, x: number, y: number, anchor: Anchor): Chip => ({
    id,
    text,
    x: r(x),
    y: r(y),
    anchor,
  });
  graph.edges.forEach((edge, idx) => {
    const fromNode = edge.from === "*" ? undefined : laid.get(edge.from);
    const toNode = laid.get(edge.to);
    const fromKind = byId.get(edge.from)?.kind;
    const toKind = byId.get(edge.to)?.kind;
    const text = edgeText(edge);
    const key = `${idx}:${edge.from}->${edge.to}:${edge.on}`;

    if (toKind === "human" || fromKind === "human") {
      if (!human) return;
      const other = toKind === "human" ? edge.from : edge.to;
      const isIn = toKind === "human";
      const src = other === "*" ? wild : laid.get(other);
      if (!src) return;
      const srcCX = src.cx;
      const srcBottom = "r" in src ? src.cy - src.r : src.y + G.NODE_H;
      const pts = isIn
        ? [
            { x: srcCX - 12, y: srcBottom },
            { x: srcCX - 12, y: human.cy - 24 },
            { x: human.cx - 24, y: human.cy - 24 },
          ]
        : [
            { x: human.cx + 24, y: human.cy - 24 },
            { x: srcCX + 12, y: human.cy - 24 },
            { x: srcCX + 12, y: srcBottom },
          ];
      edges.push({
        edge,
        kind: isIn ? "human-in" : "human-out",
        d: roundedPath(pts, G.CORNER_R),
        arc: false,
        chip: text
          ? chipAt(`human:${key}`, text, (srcCX + human.cx) / 2 + 26, (srcBottom + human.cy - 24) / 2, "start")
          : undefined,
      });
      return;
    }

    if (!fromNode || !toNode) return;

    if (isArced(edge)) {
      const info = arcInfo.get(edge)!;
      const pts = [
        { x: fromNode.x, y: fromNode.cy },
        { x: info.xa, y: fromNode.cy },
        { x: info.xa, y: info.laneY },
        { x: info.xb, y: info.laneY },
        { x: info.xb, y: toNode.cy },
        { x: toNode.x + G.NODE_W, y: toNode.cy },
      ];
      edges.push({
        edge,
        kind: "arc",
        d: roundedPath(pts, G.CORNER_R),
        arc: true,
        lane: info.lane,
        laneY: info.laneY,
        // The loop chip's text is poll-varying (×N, M left), so it is excluded
        // from the collision sweep — a changing width must never perturb the
        // forward chips. It is the only thing in its lane, so it cannot clash.
        chip: text ? chipAt(`arc:${key}`, text, (info.xa + info.xb) / 2, info.laneY, "middle") : undefined,
      });
      return;
    }

    const x1 = fromNode.x + G.NODE_W;
    const y1 = fromNode.cy;
    const x2 = toNode.x;
    const y2 = toNode.cy;
    const kind: EdgeKind = edge.fanout ? "fork" : edge.join ? "join" : "forward";
    // Fork legs carry no per-leg chip: the fork group label (below) carries the
    // status once for the whole fan.
    const chip =
      text && !edge.fanout
        ? chipAt(
            `${kind}:${key}`,
            text,
            (x1 + x2) / 2,
            (y1 + y2) / 2 - 8 + (y2 > y1 ? 8 : y2 < y1 ? -8 : 0),
            "middle",
          )
        : undefined;
    edges.push({ edge, kind, d: cubic(x1, y1, x2, y2), arc: false, chip });
  });

  // --- fan-out / join group labels ---------------------------------------
  // Two distinct fan-outs converging on the same join agent merge into ONE
  // join label: the label describes the converging bundle, not the fork.
  const groupIndex = new Map<string, number>();
  const forkGroups = new Map<string, GraphEdge[]>();
  const joinGroups = new Map<string, GraphEdge[]>();
  graph.edges.forEach((edge, idx) => {
    if (!laid.get(edge.to)) return;
    if (edge.fanout && laid.get(edge.from)) {
      const key = `fanout:${edge.from}|${edge.on}`;
      forkGroups.set(key, (forkGroups.get(key) ?? []).concat(edge));
      if (!groupIndex.has(key)) groupIndex.set(key, idx);
    } else if (edge.join) {
      const key = `join:${edge.to}`;
      joinGroups.set(key, (joinGroups.get(key) ?? []).concat(edge));
      if (!groupIndex.has(key)) groupIndex.set(key, idx);
    }
  });
  const groupLabels: GroupLabel[] = [];
  forkGroups.forEach((members, id) => {
    const branchLeft = Math.min(...members.map((edge) => laid.get(edge.to)!.x));
    const topBranchY = Math.min(...members.map((edge) => laid.get(edge.to)!.cy));
    const srcY = laid.get(members[0].from)!.cy;
    const x = branchLeft - 12;
    const y = topBranchY === srcY ? srcY - 10 : (srcY + topBranchY) / 2 + 4;
    const text = edgeText(members[0]);
    groupLabels.push({
      id,
      kind: "fanout",
      n: members.length,
      members,
      text: `fan-out ·${members.length}`,
      chip: text ? chipAt(`${id}:chip`, text, x, y - G.GROUP_CHIP_DY, "end") : undefined,
      x: r(x),
      y: r(y),
      anchor: "end",
    });
  });
  joinGroups.forEach((members, id) => {
    const target = laid.get(members[0].to)!;
    groupLabels.push({
      id,
      kind: "join",
      n: 0,
      members,
      text: "join",
      x: r(target.x - 12),
      y: r(target.cy - 20),
      anchor: "end",
    });
  });

  // --- terminals: the end node is never orphaned --------------------------
  // `relax` excludes loop and back edges, so an agent whose only outgoing edge
  // loops backwards IS a sink — it can be where the run stops.
  const sinks = graph.nodes
    .filter((node) => node.kind === "agent" && !relax.some((edge) => edge.from === node.id))
    .map((node) => node.id)
    .filter((id) => laid.has(id));
  const stubTo = (fromId: string): string => {
    const node = laid.get(fromId)!;
    const x1 = node.x + G.NODE_W + 10;
    const x2 = end.x - G.END_R - 5;
    return node.cy === end.y ? `M${r(x1)} ${r(node.cy)} L${r(x2)} ${r(end.y)}` : cubic(x1, node.cy, x2, end.y);
  };
  const detachedStub = (): string => `M${r(end.x - G.END_R - 45)} ${r(end.y)} L${r(end.x - G.END_R - 5)} ${r(end.y)}`;
  const terminals: Terminal[] = sinks.length
    ? sinks.map((id) => ({ from: id, kind: "sink" as const, d: stubTo(id) }))
    : [{ from: null, kind: "detached" as const, d: detachedStub() }];

  // --- chip de-collision sweep -------------------------------------------
  // Emission order: graph.edges index order, with a group's label taking its
  // first member's index. Loop chips are excluded (see the comment above).
  const items: SweepItem[] = [];
  const byEdge = new Map(edges.map((laidEdge) => [laidEdge.edge, laidEdge]));
  graph.edges.forEach((edge, idx) => {
    groupLabels
      .filter((label) => groupIndex.get(label.id) === idx)
      .forEach((label) => {
        const w = Math.max(chipWidth(label.text), label.chip ? chipWidth(label.chip.text) : 0);
        const h = label.chip ? G.CHIP_H + G.GROUP_CHIP_DY : G.CHIP_H;
        items.push({
          x: label.x,
          y: label.chip ? label.y - 6.5 : label.y,
          w,
          h,
          anchor: label.anchor,
          commit: (dy) => {
            label.y = r(label.y + dy);
            if (label.chip) label.chip.y = r(label.chip.y + dy);
          },
        });
      });
    const laidEdge = byEdge.get(edge);
    const chip = laidEdge?.chip;
    if (!chip || laidEdge.arc) return;
    items.push({
      x: chip.x,
      y: chip.y,
      w: chipWidth(chip.text),
      h: G.CHIP_H,
      anchor: chip.anchor,
      commit: (dy) => {
        chip.y = r(chip.y + dy);
      },
    });
  });
  const nodeBoxes: Box[] = [...laid.values()].map((n) => ({ x: n.x, y: n.y, w: G.NODE_W, h: G.NODE_H }));
  if (human) nodeBoxes.push({ x: human.cx - human.d / 2, y: human.cy - human.d / 2, w: human.d, h: human.d });
  const chipBoxes: Box[] = [];
  runSweep(items, chipBoxes, nodeBoxes);

  return {
    nodes: graph.nodes.map((node) => laid.get(node.id)).filter((node): node is LaidOutNode => Boolean(node)),
    edges,
    groupLabels,
    terminals,
    end,
    human,
    wild,
    sinks,
    loopLanes: spans.length,
    chipBoxes,
    width,
    height,
    midY: r(midY),
    maxAgentCol,
  };
}

// --- decoration -----------------------------------------------------------

export type NodeStyle = "unrun" | "finished" | "inflight";

export type DecoratedTerminal = Terminal & {
  tint: Tint;
  dashed: boolean;
  width: number;
  chip?: Chip;
};

export type GraphDecoration = {
  nodeTint: Record<string, Tint>;
  nodeStyle: Record<string, NodeStyle>;
  nodePulse: Record<string, boolean>;
  edgeTint: Record<string, Tint>; // keyed by LaidOutEdge index as a string
  edgeDashed: Record<string, boolean>;
  edgePulse: Record<string, boolean>;
  chipVariant: Record<string, "plain" | "pending" | "warning">; // keyed by chip id
  chipText: Record<string, string>; // keyed by chip id / group label id
  terminals: DecoratedTerminal[];
  endTint: Tint | "unknown";
};

export function decorateGraph(
  layout: GraphLayout,
  state: State | null,
  result: RunResult | null,
): GraphDecoration {
  const humanId = layout.human?.id;
  const active = new Set(
    state ? (state.ActiveAgents.length ? state.ActiveAgents : state.CurrentAgent ? [state.CurrentAgent] : []) : [],
  );
  const inFlightPhase =
    state?.Phase === "running" || state?.Phase === "waiting_human" || state?.Phase === "waiting_signal";
  const hasRun = (id: string): boolean =>
    active.has(id) ||
    (state?.Agents?.[id]?.LastStatus ?? "") !== "" ||
    (state?.Agents?.[id]?.Invocations ?? 0) > 0 ||
    result?.FinalAgent === id;

  const nodeTint: Record<string, Tint> = {};
  const nodeStyle: Record<string, NodeStyle> = {};
  const nodePulse: Record<string, boolean> = {};
  if (humanId) {
    const parked = state?.Phase === "waiting_human";
    nodeTint[humanId] = parked ? "waiting" : "faint";
    nodeStyle[humanId] = parked ? "inflight" : "unrun";
    nodePulse[humanId] = parked;
  }
  layout.nodes.forEach(({ node }) => {
    const id = node.id;
    const pulse = active.has(id) && Boolean(inFlightPhase);
    nodePulse[id] = pulse;
    if (pulse) {
      nodeTint[id] = state?.Phase === "waiting_human" && state.CurrentAgent === id ? "waiting" : "running";
      nodeStyle[id] = "inflight";
      return;
    }
    const last = state?.Agents?.[id]?.LastStatus ?? (result?.FinalAgent === id ? result.FinalStatus : "");
    if (last) {
      nodeTint[id] = statusToken(last);
      nodeStyle[id] = "finished";
      return;
    }
    nodeTint[id] = hasRun(id) ? "muted" : "faint";
    nodeStyle[id] = hasRun(id) ? "finished" : "unrun";
  });

  // Loop chip / arc tint, one decision for both (design spec §4: "remaining
  // budget reaching 0 tints the edge --warning"). Budget exhaustion outranks
  // "never traversed" — it is the louder fact.
  const loopN = (edge: GraphEdge): number => state?.Loops?.[`${edge.from}->${edge.to}`] ?? 0;
  const arcTint = (edge: GraphEdge): Tint => {
    if (!state) return "muted";
    if (state.BudgetRemaining === 0) return "warning";
    return loopN(edge) === 0 ? "faint" : "muted";
  };

  const edgeTint: Record<string, Tint> = {};
  const edgeDashed: Record<string, boolean> = {};
  const edgePulse: Record<string, boolean> = {};
  const chipVariant: Record<string, "plain" | "pending" | "warning"> = {};
  const chipText: Record<string, string> = {};
  layout.edges.forEach((laidEdge, idx) => {
    const edge = laidEdge.edge;
    const key = String(idx);
    edgePulse[key] = false;
    if (
      edge.to === humanId &&
      state?.Phase === "waiting_human" &&
      (edge.from === "*" || edge.from === state.CurrentAgent)
    ) {
      edgeTint[key] = "waiting";
      edgeDashed[key] = false;
      edgePulse[key] = true;
    } else if (edge.signal && state?.Phase === "waiting_signal" && edge.signal === state.WaitingSignal) {
      edgeTint[key] = "waiting";
      edgeDashed[key] = false;
      edgePulse[key] = true;
    } else if (laidEdge.arc) {
      edgeTint[key] = arcTint(edge);
      edgeDashed[key] = true;
    } else {
      const fromToken = statusToken(state?.Agents?.[edge.from]?.LastStatus ?? "");
      const fromKnown = (state?.Agents?.[edge.from]?.LastStatus ?? "") !== "";
      if (fromKnown && (fromToken === "failure" || fromToken === "warning")) {
        edgeTint[key] = fromToken;
        edgeDashed[key] = false;
      } else if (hasRun(edge.to)) {
        edgeTint[key] = "muted";
        edgeDashed[key] = false;
      } else {
        edgeTint[key] = "faint";
        edgeDashed[key] = true;
      }
    }
    const chip = laidEdge.chip;
    if (!chip) return;
    if (laidEdge.arc) {
      const tint = edgeTint[key];
      chipVariant[chip.id] = tint === "warning" ? "warning" : loopN(edge) === 0 && state ? "pending" : "plain";
      // Never invent a traversal count or a budget: a closed run has no State,
      // so the chip degrades to the bare status.
      chipText[chip.id] = state
        ? `${edge.on} · ×${loopN(edge)} · ${state.BudgetRemaining} left`
        : edge.on;
    } else {
      chipVariant[chip.id] = "plain";
    }
  });

  layout.groupLabels.forEach((label) => {
    if (label.kind !== "fanout") return;
    const pending = !label.members.some((edge) => hasRun(edge.to));
    chipText[label.id] = pending ? `${label.text} (pending)` : label.text;
  });

  const endTint: Tint | "unknown" = result ? statusToken(result.Outcome) : "unknown";
  const finalNode = result?.FinalAgent ? layout.nodes.find((n) => n.node.id === result.FinalAgent) : undefined;
  let terminals: DecoratedTerminal[];
  if (result && finalNode) {
    const x1 = finalNode.x + G.NODE_W + 10;
    const x2 = layout.end.x - G.END_R - 5;
    const d =
      finalNode.cy === layout.end.y
        ? `M${x1} ${finalNode.cy} L${x2} ${layout.end.y}`
        : cubic(x1, finalNode.cy, x2, layout.end.y);
    const tint = statusToken(result.Outcome);
    const chip: Chip | undefined = result.FinalStatus
      ? {
          id: "terminal:final",
          text: result.FinalStatus,
          x: Math.round((x1 + x2) / 2),
          y: layout.end.y - 14,
          anchor: "middle",
        }
      : undefined;
    if (chip) {
      // The final chip cannot join the layout sweep (its text comes from the
      // result, which layout never sees), so it runs the same sweep here
      // against the boxes layout already placed.
      runSweep(
        [
          {
            x: chip.x,
            y: chip.y,
            w: chipWidth(chip.text),
            h: G.CHIP_H,
            anchor: chip.anchor,
            commit: (dy) => {
              chip.y = Math.round(chip.y + dy);
            },
          },
        ],
        layout.chipBoxes.slice(),
        layout.nodes.map((n) => ({ x: n.x, y: n.y, w: G.NODE_W, h: G.NODE_H })),
      );
      chipVariant[chip.id] = "plain";
    }
    terminals = [{ from: result.FinalAgent, kind: "final", d, tint, dashed: false, width: 2, chip }];
  } else if (result) {
    // Outcome reached, origin unknown (e.g. ESCALATED with no final agent
    // recorded): a detached stub says "reached, outcome X, origin unknown",
    // which is the truth. Never guess an origin.
    terminals = [
      {
        from: null,
        kind: "detached",
        d: `M${layout.end.x - G.END_R - 45} ${layout.end.y} L${layout.end.x - G.END_R - 5} ${layout.end.y}`,
        tint: statusToken(result.Outcome),
        dashed: true,
        width: 1.5,
      },
    ];
  } else {
    terminals = layout.terminals.map((terminal) => ({ ...terminal, tint: "faint", dashed: true, width: 1.5 }));
  }

  return {
    nodeTint,
    nodeStyle,
    nodePulse,
    edgeTint,
    edgeDashed,
    edgePulse,
    chipVariant,
    chipText,
    terminals,
    endTint,
  };
}
