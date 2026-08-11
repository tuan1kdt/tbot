import { formatCost, statusToken } from "./status";

// Presentation helpers shared by more than one component. They used to be
// module-private functions inside the App.tsx monolith; the module split needs
// them in one place so five component files can consume them without either
// importing from a sibling component or (worse) growing a second copy.
//
// Cost semantics live in lib/status.ts and are NOT re-implemented here:
// costText only handles the "no state/result object at all" case, and defers
// to formatCost for everything else, so CostKnown=false still renders the
// words "cost unknown" and never "$0.00".

export function fmtTime(value: string | null): string {
  return value ? `${value.replace("T", " ").replace("Z", "")} UTC` : "—";
}

// statusClass maps a wire status string onto the single status->token class
// from lib/status.ts. There is exactly one such mapping in the app.
export function statusClass(status: string): string {
  return `token-${statusToken(status)}`;
}

export function costText(input: { CostKnown: boolean; CostUSD: number } | null): string {
  return input ? formatCost(input.CostKnown, input.CostUSD) : "cost unknown";
}
