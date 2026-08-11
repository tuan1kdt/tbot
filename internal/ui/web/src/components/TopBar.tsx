import "../styles/chrome.css";

// The app top bar: brand + breadcrumb on the left, a polling status readout
// on the right. Rendered by every route, including the pre-load state of run
// detail (App.tsx renders <TopBar /> alone before `detail` arrives).
//
// `pollMs` is a required prop, not a default, on purpose: PARITY.md's P6
// says the "POLLING · 2S" label must come from the app's real poll-interval
// constant, not a second hardcoded "2S" literal in this file - a default
// value here would just be that duplicated literal wearing a different hat.
// The caller (App.tsx, which owns POLL_MS) must pass it.
//
// `view` picks the fixed two-word breadcrumb segment - "/ runs" or
// "/ run detail" - never the workflow ID; this is a route fact the caller
// already has (workflowId === null vs not) and TopBar has no other way to
// know it.
//
// `conn` stays the same free-text connectivity string App.tsx already
// tracks ("live · polling 2s" / "connecting…" / "unreachable: …"). Only its
// "unreachable" case is treated specially: swap the dot to --failure and
// replace the fixed label with the real error, so an actual outage stays
// visible. A healthy poll (including the initial "connecting…") always
// reads as the fixed, always-pulsing label - a poll tick succeeding must
// never itself cause any visible change (IMPLEMENTATION.md invariant 8).

export type TopBarView = "runs" | "detail";

export type TopBarProps = {
  conn: string;
  pollMs: number;
  view: TopBarView;
};

const BREADCRUMB: Record<TopBarView, string> = {
  runs: "/ runs",
  detail: "/ run detail",
};

export function TopBar({ conn, pollMs, view }: TopBarProps) {
  const failed = conn.startsWith("unreachable");
  return (
    <header className="top">
      <div className="brand">
        <span className="brand-mark">TBOT</span>
        <span className="crumb">{BREADCRUMB[view]}</span>
      </div>
      <div className={`poll ${failed ? "poll-error" : ""}`}>
        <span className={`poll-dot ${failed ? "" : "pulse"}`} />
        {failed ? conn : `POLLING · ${Math.round(pollMs / 1000)}S`}
      </div>
    </header>
  );
}
