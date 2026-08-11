import { Fragment } from "react";
import type { ActivityStatus, State } from "../api/types";
import { costText, statusClass } from "../lib/format";
import { BranchTable } from "./BranchTable";
import { StatusPill } from "./Pill";
import "../styles/panels.css";

// Live state panel: the GetState query's digest (phase, fan-out/current
// agent, loop budget, cost), one row per state.Loops entry, the per-agent
// heartbeat cards from the pending activities, the per-agent history table,
// and the fan-out branch table while the run is live.
//
// Only rendered for a running workflow — the server only queries GetState
// while running, so `state` is null on a closed run and the rail shows the
// result block instead (see Rail.tsx).
//
// The heartbeat line (item.line) is agent-authored text: it renders inside a
// plain text node alongside our own literal words, never markup.

export type LiveStateProps = {
  state: State;
  activities: ActivityStatus[];
};

const WAITING_PHASES = new Set(["waiting_human", "waiting_signal"]);

// ~48s heartbeat throttling (see the footnote below) means gaps under 90s are
// normal; only a gap past that is worth flagging as stale.
const STALE_MS = 90000;

function heartbeatGapMs(lastHeartbeat: string): number | null {
  return lastHeartbeat ? Date.now() - Date.parse(lastHeartbeat) : null;
}

// "2m14s" past a minute, "42s" under one — matches the old UI's "(stale)"
// marker's replacement value, not its fixed text.
function formatGap(ms: number): string {
  const totalSec = Math.max(0, Math.floor(ms / 1000));
  if (totalSec < 60) return `${totalSec}s`;
  const minutes = Math.floor(totalSec / 60);
  const seconds = String(totalSec % 60).padStart(2, "0");
  return `${minutes}m${seconds}s`;
}

// state.Loops keys are already "<from>->to>" strings — the same edge names a
// loop-flagged graph edge would carry — so the loop-budget prefix and the
// per-edge traversal rows both read straight off the map, no graph prop
// needed. Sorted once so both call sites agree and a poll never reorders rows.
function sortedLoopEdges(loops: Record<string, number>): string[] {
  return Object.keys(loops).sort();
}

function loopBudgetLabel(state: State, edges: string[]): string {
  const left = `${state.BudgetRemaining} left`;
  // No traversal yet means no edge name is knowable — render the bare
  // count rather than inventing or hardcoding an edge label.
  if (edges.length === 0) return left;
  return `${edges.map((edge) => edge.replace("->", "→")).join(", ")} · ${left}`;
}

export function LiveState({ state, activities }: LiveStateProps) {
  const paused = WAITING_PHASES.has(state.Phase);
  const loopEdges = sortedLoopEdges(state.Loops);
  const cost = costText(state) + (state.CostKnown ? " accounted" : "");

  return (
    <section className="panel">
      <h2>Live state</h2>
      <dl className="kv">
        <dt>phase</dt>
        <dd className={statusClass(state.Phase)}>{state.Phase}</dd>
        {state.ActiveAgents.length > 0 ? (
          <>
            <dt>fan-out</dt>
            <dd>{state.ActiveAgents.join(", ")}</dd>
          </>
        ) : (
          <>
            <dt>current agent</dt>
            <dd>
              {state.CurrentAgent || "—"}
              {paused ? " (paused)" : ""}
            </dd>
          </>
        )}
        <dt>loop budget</dt>
        <dd>{loopBudgetLabel(state, loopEdges)}</dd>
        <dt>cost</dt>
        <dd className="cost-figure">{cost}</dd>
        {loopEdges.map((edge) => (
          <Fragment key={edge}>
            <dt>loop {edge}</dt>
            <dd>{state.Loops[edge]} traversals</dd>
          </Fragment>
        ))}
      </dl>
      <div className="activity-list">
        {activities.map((item) => {
          const gapMs = item.lastHeartbeat ? heartbeatGapMs(item.lastHeartbeat) : null;
          const stale = gapMs !== null && gapMs > STALE_MS;
          return (
            <div className={`activity ${stale ? "stale" : ""}`} key={`${item.agent}-${item.attempt}-${item.lastHeartbeat}`}>
              <div className="activity-top">
                <strong>{item.agent || "?"}</strong>
                <span className={item.attempt > 1 ? "retry-badge" : "attempt-badge"}>attempt {item.attempt || 1}</span>
              </div>
              <div className="activity-meta mono-wrap">
                {item.line || "starting…"} · {item.events} events · {item.elapsedSec}s
                {stale && gapMs !== null ? ` · no heartbeat ${formatGap(gapMs)}` : ""}
              </div>
            </div>
          );
        })}
      </div>
      <div className="state-footnote">Status lines refresh ~every 48s (heartbeat throttling). Live output above is the real-time surface.</div>
      <h3 className="subhead">Per-agent history</h3>
      <table>
        <thead>
          <tr>
            <th>agent</th>
            <th>last status</th>
            <th className="num">inv.</th>
            <th className="num">retries</th>
          </tr>
        </thead>
        <tbody>
          {Object.entries(state.Agents ?? {})
            .sort(([a], [b]) => a.localeCompare(b))
            .map(([agent, item]) => (
              <tr key={agent}>
                <td>{agent}</td>
                <td>
                  <StatusPill status={item.LastStatus || "—"} />
                </td>
                <td className="num">{item.Invocations}</td>
                <td className="num">{item.ValidationRetries}</td>
              </tr>
            ))}
        </tbody>
      </table>
      {state.Branches.length > 0 ? (
        <>
          <h3 className="subhead">Fan-out branches</h3>
          <BranchTable branches={state.Branches} source="state" />
        </>
      ) : null}
    </section>
  );
}
