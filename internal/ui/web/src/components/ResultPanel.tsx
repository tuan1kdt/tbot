import type { RunResult } from "../api/types";
import { costText, statusClass } from "../lib/format";
import { BranchTable } from "./BranchTable";
import { StatusPill } from "./Pill";
import "../styles/panels.css";

// Result panel for a closed run: the terminal outcome (its own row, not
// folded into the kv grid — it's the one thing at this level that gets a
// pill), the final agent/status/cost kv grid, the agent's closing message,
// the fan-out branch table and the published artifact refs.
//
// Message and artifact refs are agent-authored — plain text nodes, .mono-wrap
// where the text can run long, never markup (an artifact ref is untrusted
// enough that the Go side already refuses to publish ones that escape the
// workdir).

export type ResultPanelProps = {
  result: RunResult;
};

export function ResultPanel({ result }: ResultPanelProps) {
  const cost = costText(result) + (result.CostKnown ? " accounted" : "");

  return (
    <section className="panel">
      <h2>Result</h2>
      <div className="outcome-row">
        <StatusPill status={result.Outcome} />
      </div>
      <dl className="kv">
        <dt>final agent</dt>
        <dd>{result.FinalAgent || "—"}</dd>
        <dt>final status</dt>
        <dd className={statusClass(result.FinalStatus)}>{result.FinalStatus || "—"}</dd>
        <dt>cost</dt>
        <dd className="cost-figure">{cost}</dd>
      </dl>
      {result.Message ? <div className="result-message mono-wrap">{result.Message}</div> : null}
      {result.Artifacts.length > 0 ? (
        <div className="result-artifacts">
          <h3 className="eyebrow-sub">Artifacts</h3>
          {result.Artifacts.map((artifact) => (
            <div key={`${artifact.type}:${artifact.ref}`} className="mono-wrap">
              <span className="ref-type">{artifact.type} ·</span> {artifact.ref}
            </div>
          ))}
        </div>
      ) : null}
      {result.Branches.length > 0 ? (
        <>
          <h3 className="subhead">Fan-out branches</h3>
          <BranchTable branches={result.Branches} source="result" />
        </>
      ) : null}
    </section>
  );
}
