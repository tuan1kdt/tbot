import type { RunDetail } from "../api/types";
import { fmtTime } from "../lib/format";
import { StatusPill } from "./Pill";
import "../styles/chrome.css";

// Run-detail header: the back link to the run list plus the identity row
// (workflow id, status pill, run id, started/closed).
//
// Takes RunDetail rather than bare RunSummary - the header pill needs
// `state.Phase` to detect a parked run (see headerPill below), a field
// RunSummary doesn't carry. RunDetail extends RunSummary, so App's existing
// `<RunHeader run={detail} />` call needs no change for this widening.

export type RunHeaderProps = {
  run: RunDetail;
};

// Waiting-phase display strings the mockups use verbatim in place of the raw
// wire Phase - "waiting_human"/"waiting_signal" never render as-is in the
// header (PARITY.md's P6).
const PHASE_LABEL: Record<string, string> = {
  waiting_human: "Waiting · human",
  waiting_signal: "Waiting · signal",
};

// Closed-run wire `status` values get a title-cased, underscore-free label
// per the mockups; anything unmapped renders verbatim rather than guessed,
// per design-spec.dc.html's "unknown status -> label shown verbatim" rule.
const CLOSED_LABEL: Record<string, string> = {
  completed: "Completed",
  failed: "Failed",
  canceled: "Canceled",
  terminated: "Terminated",
  timed_out: "Timed out",
  continued_as_new: "Continued as new",
};

type HeaderPill = { token: string; label: string; dot: "static" | "pulse" };

// The header pill can't read `run.status` alone: RunSummary.status has no
// waiting-specific value (internal/ui/server.go's statusNames only ever
// produces running/completed/failed/canceled/terminated/continued_as_new/
// timed_out), so a parked run only shows up via `state.Phase`, which the
// server only populates while Temporal reports the workflow RUNNING. A
// closed run (`state === null`) therefore always gets a static dot - even a
// hypothetically "waiting"-colored closed status would never pulse, matching
// every closed mockup.
function headerPill(run: RunDetail): HeaderPill {
  const phase = run.state?.Phase;
  if (phase && PHASE_LABEL[phase]) {
    return { token: phase, label: PHASE_LABEL[phase], dot: "pulse" };
  }
  if (run.state) {
    return { token: phase || "running", label: phase === "running" ? "Running" : phase || "Running", dot: "pulse" };
  }
  return { token: run.status, label: CLOSED_LABEL[run.status] ?? run.status, dot: "static" };
}

export function RunHeader({ run }: RunHeaderProps) {
  const pill = headerPill(run);
  return (
    <>
      {/* .run-head renders first so its negative bleed margin (see
       * styles/chrome.css) cancels .screen's own padding cleanly against the
       * top bar above it - putting the back link first instead would collide
       * two adjoining margins (one negative) into an overlap. */}
      <div className="run-head">
        <h1>{run.workflowId}</h1>
        <StatusPill status={pill.token} label={pill.label} dot={pill.dot} />
        <span className="dim">
          run <span className="meta-value">{run.runId}</span>
        </span>
        <span className="dim">
          started <span className="meta-value">{fmtTime(run.startTime)}</span>
        </span>
        <span className="dim">
          closed <span className={run.closeTime ? "meta-value" : "meta-value faint"}>{fmtTime(run.closeTime)}</span>
        </span>
      </div>
      <a href="#/" className="back">
        ← runs
      </a>
    </>
  );
}
