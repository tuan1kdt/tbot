import type { RunSummary } from "../api/types";
import { fmtTime } from "../lib/format";
import { StatusPill } from "./Pill";
import "../styles/chrome.css";

// The run list view (route "#/"): one row per workflow execution, linking into
// the detail route by hash so GET /{$} stays the only HTML route.

export type RunListProps = {
  runs: RunSummary[];
};

export function RunList({ runs }: RunListProps) {
  return (
    <section className="screen">
      <h1>Workflow runs</h1>
      {runs.length === 0 ? (
        <div className="empty">No runs yet — start one with `make run-example`.</div>
      ) : (
        <table>
          <thead>
            <tr>
              <th>status</th>
              <th>workflow id</th>
              <th>run id</th>
              <th>started</th>
              <th>closed</th>
            </tr>
          </thead>
          <tbody>
            {runs.map((run) => (
              <tr key={run.runId}>
                <td>
                  <StatusPill status={run.status} />
                </td>
                <td>
                  <a href={`#/run/${encodeURIComponent(run.workflowId)}`}>{run.workflowId}</a>
                </td>
                <td className="mono-wrap">{run.runId}</td>
                {/* Timestamps are numeric cells: tabular-nums keeps the
                    columns from jittering row to row (P9). The class is the
                    shared primitive in tokens.css, applied at the call site
                    that knows the cell is numeric — never blanket on td. */}
                <td className="tnum">{fmtTime(run.startTime)}</td>
                <td className="tnum">{fmtTime(run.closeTime)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </section>
  );
}
