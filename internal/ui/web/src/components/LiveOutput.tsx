import type { RefObject } from "react";
import type { StreamFile } from "../lib/streams";
import type { TailState } from "../lib/tail";
import { statusClass } from "../lib/format";
import "../styles/liveoutput.css";

// Live output: the per-agent tab strip plus the tail box.
//
// This component is render-only on purpose. The Range-tail protocol itself
// (lib/tail.ts) and the NDJSON digest (lib/digest.ts) stay exactly where they
// were, driven from App.tsx's poll — the tail box only paints the rows the
// TailState already holds. Two invariants ride on that split:
//   - only the SELECTED tab is tailed (each artifact request costs the server
//     a DescribeWorkflowExecution), so App fetches for `selected` alone;
//   - the box's scroll position survives every 2s poll, which is why the
//     scroll container's ref is owned by App and passed in here.
//
// Every row is untrusted agent output and renders as a plain text node.

export type LiveOutputProps = {
  workflowId: string;
  status: string;
  streams: StreamFile[];
  selected: StreamFile;
  onSelect: (agent: string) => void;
  tail: TailState | null;
  boxRef: RefObject<HTMLDivElement | null>;
};

// Tags digest.ts can actually emit as a fixed, non-tool-name label (its
// switch's own case labels plus the "raw" parse-failure fallback). Anything
// NOT in this set — a tool_use block's block.name, or the generic
// clip(event.type)||"event" fallback for an event type digest.ts doesn't
// special-case — renders as a tool chip instead. Do not add a 7th bucket.
const PLAIN_TAGS = new Set(["system", "assistant", "tool_result", "result", "rate limit", "raw"]);
// Of those plain tags, these render both tag AND row text in --ink-muted;
// "assistant" is the one plain tag that reads as the agent's own voice and
// stays full-ink, matching the mockup pixel-for-pixel.
const MUTED_TAGS = new Set(["system", "tool_result", "result", "rate limit", "raw"]);

// digest.ts's "result" row folds the outcome into `text` as its first
// " · "-separated segment (e.g. "completed · $0.22 · 41.2s") because its own
// TailRow shape has no separate outcome field and it is a protected module
// we must not touch. Recover that segment and feed it through the ONE
// status->token map so the result tag gets the run's own success/failure
// color instead of a hardcoded one.
function resultOutcomeClass(text: string): string {
  return statusClass(text.split(" · ")[0] ?? "");
}

function tagClassName(tag: string, text: string): string {
  if (!PLAIN_TAGS.has(tag)) return "tail-tag tail-tag-tool";
  if (tag === "result") return `tail-tag ${resultOutcomeClass(text)}`;
  if (tag === "rate limit") return "tail-tag token-warning";
  if (tag === "raw") return "tail-tag token-idle";
  if (tag === "assistant") return "tail-tag tail-tag-ink";
  return "tail-tag tail-tag-muted"; // system, tool_result
}

function textClassName(tag: string): string {
  return MUTED_TAGS.has(tag) ? "tail-text tail-text-muted" : "tail-text";
}

export function LiveOutput({ workflowId, status, streams, selected, onSelect, tail, boxRef }: LiveOutputProps) {
  // A tab only ever appears here for an agent lib/streams.ts's streamFiles()
  // picked as ActiveAgents/CurrentAgent (or, with none active, the single
  // most-recently-modified stream) — so while the run is live, every tab in
  // the strip IS the run's own current activity; there is no "other,
  // no-longer-active" tab to render with a different, non-pulsing dot. That
  // is why the dot below has exactly one live appearance (running color,
  // pulsing) and one dead appearance (not rendered at all), not three.
  const isLive = status === "running";
  const hasResult = tail?.rows.some((row) => row.tag === "result") ?? false;

  return (
    <section className="panel">
      <h2>
        live output{" "}
        <a href={`/api/runs/${encodeURIComponent(workflowId)}/artifacts/${encodeURIComponent(selected.name)}`} target="_blank" rel="noreferrer">
          raw ↗
        </a>
      </h2>
      <div className="tabs">
        {streams.map((stream) => (
          <button key={stream.name} className={stream.name === selected.name ? "tab active" : "tab"} onClick={() => onSelect(stream.agent)}>
            {isLive ? <span className="dot token-running pulse" /> : null}
            {stream.agent}
          </button>
        ))}
      </div>
      <div ref={boxRef} className="tail-box">
        {!tail || tail.rows.length === 0 ? (
          <div className="dim">{tail?.missing ? "waiting for output…" : "no output yet"}</div>
        ) : (
          tail.rows.map((row, index) => (
            <div key={`${row.tag}-${index}`} className="tail-row">
              <span className={tagClassName(row.tag, row.text)}>{row.tag}</span>
              <span className={textClassName(row.tag)}>{row.text}</span>
            </div>
          ))
        )}
        {isLive ? (
          hasResult ? null : (
            <div className="tail-cursor">
              <span className="tail-cursor-dot" />
              <span className="tail-cursor-text">streaming…</span>
            </div>
          )
        ) : (
          <div className="tail-ended">— ended —</div>
        )}
      </div>
    </section>
  );
}
