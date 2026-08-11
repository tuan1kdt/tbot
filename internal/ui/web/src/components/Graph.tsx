import type { RunDetail } from "../api/types";
import { buildGraphLayout, decorateGraph, G } from "../lib/graphLayout";
import type { Chip, Tint } from "../lib/graphLayout";
import "../styles/graph.css";

// Workflow graph. Renders the pre-digested `graph` JSON the server derives from
// the config (nodes, edges with on/loop/wait/signal/fanout/join, the wildcard
// `from: "*"`), tinted live from `state` and terminated by an end node tinted
// from `result`.
//
// This file owns no algorithm: lib/graphLayout.ts computes every coordinate
// (pure in `graph`, so nothing moves on a poll) and every colour token and chip
// string (pure in `graph` + `state` + `result`). Here it is only SVG.
//
// Every label is a plain text child — no dangerouslySetInnerHTML anywhere,
// including inside <foreignObject>, and no white-space:nowrap on any of them.

const ARROW_TINTS: Tint[] = ["muted", "faint", "running", "success", "failure", "waiting", "warning", "idle"];

const chipBoxWidth = (text: string): number => G.CHIP_PAD_X * 2 + G.CHIP_CHAR_W * text.length;

// Chip geometry mirrors the width estimate the collision sweep used, so the box
// a chip was reserved during layout is the box it draws in.
function ChipLabel({ chip, text, tint, variant }: { chip: Chip; text: string; tint: Tint; variant: string }) {
  const w = chipBoxWidth(text);
  const left = chip.anchor === "middle" ? chip.x - w / 2 : chip.anchor === "end" ? chip.x - w : chip.x;
  return (
    <g className={`token-${tint}`}>
      <rect className={`chip-box chip-${variant}`} x={left} y={chip.y - G.CHIP_H / 2} width={w} height={G.CHIP_H} rx={3} />
      <text className="chip-text" x={chip.x} y={chip.y + 3.5} textAnchor={chip.anchor}>
        {text}
      </text>
    </g>
  );
}

export type GraphPanelProps = {
  detail: RunDetail;
};

export function GraphPanel({ detail }: GraphPanelProps) {
  if (!detail.graph || detail.graph.nodes.length === 0) return null;
  const layout = buildGraphLayout(detail.graph);
  const deco = decorateGraph(layout, detail.state, detail.result);
  const endClass = deco.endTint === "unknown" ? "end-unknown" : `token-${deco.endTint}`;
  return (
    <section className="panel">
      <h2>Workflow graph</h2>
      <div className="graph-scroll">
        <svg
          viewBox={`0 0 ${layout.width} ${layout.height}`}
          width={layout.width}
          height={layout.height}
          style={{ minWidth: layout.width }}
        >
          <defs>
            {ARROW_TINTS.map((tint) => (
              <marker
                key={tint}
                id={`arrow-${tint}`}
                viewBox="0 0 10 10"
                refX="8"
                refY="5"
                markerWidth="7"
                markerHeight="7"
                orient="auto-start-reverse"
              >
                <path className={`arrow-head token-${tint}`} d="M0,0 L10,5 L0,10 z" />
              </marker>
            ))}
          </defs>

          {layout.edges.map((laid, idx) => {
            const key = String(idx);
            const tint = deco.edgeTint[key];
            const dash = laid.arc ? "arc" : deco.edgeDashed[key] ? "dashed" : "";
            return (
              <path
                key={`${idx}:${laid.edge.from}->${laid.edge.to}:${laid.edge.on}`}
                className={`edge token-${tint} ${dash} ${deco.edgePulse[key] ? "pulse" : ""}`}
                d={laid.d}
                markerEnd={`url(#arrow-${tint})`}
              />
            );
          })}

          {deco.terminals.map((terminal, idx) => (
            <path
              key={`terminal:${terminal.kind}:${terminal.from ?? ""}:${idx}`}
              className={`edge token-${terminal.tint} ${terminal.dashed ? "dashed" : ""} ${terminal.width >= 2 ? "wide" : ""}`}
              d={terminal.d}
              markerEnd={`url(#arrow-${terminal.tint})`}
            />
          ))}

          {layout.edges.map((laid, idx) =>
            laid.chip ? (
              <ChipLabel
                key={laid.chip.id}
                chip={laid.chip}
                text={deco.chipText[laid.chip.id] ?? laid.chip.text}
                tint={deco.edgeTint[String(idx)]}
                variant={deco.chipVariant[laid.chip.id] ?? "plain"}
              />
            ) : null,
          )}

          {deco.terminals.map((terminal) =>
            terminal.chip ? (
              <ChipLabel key={terminal.chip.id} chip={terminal.chip} text={terminal.chip.text} tint={terminal.tint} variant="plain" />
            ) : null,
          )}

          {layout.groupLabels.map((label) => (
            <g key={label.id}>
              {label.chip ? <ChipLabel chip={label.chip} text={label.chip.text} tint="faint" variant="plain" /> : null}
              <text className="group-label" x={label.x} y={label.y} textAnchor={label.anchor}>
                {deco.chipText[label.id] ?? label.text}
              </text>
            </g>
          ))}

          {layout.nodes.map(({ node, x, y }) => (
            // key is the node id, never an array index: the pulse animation must
            // survive a 2s poll rather than restarting on it.
            <g key={node.id}>
              <foreignObject x={x} y={y} width={G.NODE_W + 10} height={G.NODE_H}>
                <div
                  className={`node-box node-${deco.nodeStyle[node.id]} token-${deco.nodeTint[node.id]} ${
                    deco.nodePulse[node.id] ? "pulse" : ""
                  }`}
                >
                  <div className="node-title">{node.id}</div>
                  <div className="node-sub">
                    {node.harness || "agent"}
                    {node.start ? " · start" : ""}
                  </div>
                </div>
              </foreignObject>
            </g>
          ))}

          {layout.human ? (
            <g key="__human__">
              <foreignObject
                x={layout.human.cx - layout.human.d / 2}
                y={layout.human.cy - layout.human.d / 2}
                width={layout.human.d}
                height={layout.human.d}
              >
                <div
                  className={`human-box node-${deco.nodeStyle[layout.human.id]} token-${deco.nodeTint[layout.human.id]} ${
                    deco.nodePulse[layout.human.id] ? "pulse" : ""
                  }`}
                >
                  <div className="human-label">human</div>
                </div>
              </foreignObject>
            </g>
          ) : null}

          {layout.wild ? (
            <g key="__wild__">
              <circle className="wild" cx={layout.wild.cx} cy={layout.wild.cy} r={layout.wild.r} />
              <text className="wild-label" x={layout.wild.cx} y={layout.wild.cy + 4} textAnchor="middle">
                *
              </text>
            </g>
          ) : null}

          <g key="__end__">
            <circle className={`end-halo ${endClass}`} cx={layout.end.x} cy={layout.end.y} r={G.END_HALO_R} />
            <circle className={`end-ring ${endClass}`} cx={layout.end.x} cy={layout.end.y} r={G.END_R} />
            <text className={`end-label ${endClass}`} x={layout.end.x} y={layout.end.y + 3} textAnchor="middle">
              end
            </text>
          </g>
        </svg>
      </div>
    </section>
  );
}
