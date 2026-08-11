import { statusClass } from "../lib/format";

// StatusPill is the one status chip in the app. Its .pill / .token-* rules
// live in styles/tokens.css (a shared primitive - pills, graph nodes and tab
// dots all read from the same status->token map), so this file imports no
// sheet of its own; the optional leading dot's .pill-dot rule lives in
// styles/chrome.css instead, because the run-detail header is the only
// current caller that turns it on (see components/RunHeader.tsx) - a caller
// that doesn't pass `dot` renders exactly what this component always
// rendered, so every existing StatusPill usage (run list, result panel,
// per-agent tables) is untouched by this addition.
//
// `label` overrides the display text while `status` still selects the color
// token - needed because the run-detail header shows "Waiting · human" for a
// pill whose color comes from the wire value "waiting_human", and the run
// list must keep showing raw lowercase wire values verbatim (PARITY.md's P6:
// title-casing is header-only, not a Pill-wide rule).

export type StatusPillProps = {
  status: string;
  label?: string;
  dot?: "static" | "pulse";
};

export function StatusPill({ status, label, dot }: StatusPillProps) {
  return (
    <span className={`pill ${statusClass(status)}`}>
      {dot ? <span className={`pill-dot ${dot === "pulse" ? "pulse" : ""}`} /> : null}
      {label ?? status}
    </span>
  );
}
