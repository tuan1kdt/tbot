import type { BranchResult } from "../api/types";
import { StatusPill } from "./Pill";

// Fan-out branch table. Rendered twice: from State.Branches while the run is
// live, and from RunResult.Branches once it closes. Its rules are the shared
// table rules in styles/tables.css, so this file imports no sheet.
//
// The third column is driven by which object fed the table, not by a phase
// flag, so the rule can't drift out of sync with its data source: live
// branches show their git branch (there is no closing message yet), closed
// branches show the message they closed with (the git branch is still on
// disk but no longer the interesting fact).
//
// Branch/message are agent-authored: they render as plain text nodes with
// .mono-wrap (overflow-wrap: anywhere), never as markup.

export type BranchTableProps = {
  branches: BranchResult[];
  source: "state" | "result";
};

export function BranchTable({ branches, source }: BranchTableProps) {
  return (
    <table>
      <thead>
        <tr>
          <th>branch</th>
          <th>status</th>
          <th>{source === "state" ? "git branch" : "message"}</th>
        </tr>
      </thead>
      <tbody>
        {branches.map((branch, index) => (
          <tr key={`${branch.Agent}-${index}`}>
            <td>{branch.Agent}</td>
            <td>
              <StatusPill status={branch.Error ? "FAILED" : branch.Status || "—"} />
            </td>
            <td className="mono-wrap">{source === "state" ? branch.Branch || "—" : branch.Error || branch.Message || "—"}</td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}
