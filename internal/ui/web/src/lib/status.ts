export type StatusToken = "running" | "success" | "failure" | "waiting" | "warning" | "idle";

// The ONE status->token map. Every pill, graph node/edge, live-output tab dot
// and tail tag colour resolves through it — never a second table.
//
// It carries three vocabularies, deliberately in one map because they all mean
// "colour this by outcome":
//   - Temporal execution statuses (running, completed, failed, ...)
//   - tbot agent response statuses (COMPLETED, NEED_INFO, BUG_DETECTED, ...)
//   - harness stream `result` subtypes (success, error_max_turns, ...), which
//     reach here as the first " · " segment of digest.ts's result row text
//     (digest.ts:71 `collapse(event.subtype) || "done"`); CLAUDE.md documents
//     `{"type":"result","subtype":"success",…}` as the real claude/cursor shape,
//     so without these keys the result tag would silently fall through to
//     "idle" for every stream a real harness emits.
const STATUS_MAP: Record<string, StatusToken> = {
  running: "running",
  RUNNING: "running",
  completed: "success",
  COMPLETED: "success",
  TESTED: "success",
  success: "success",
  failed: "failure",
  FAILED: "failure",
  terminated: "failure",
  timed_out: "failure",
  error: "failure",
  error_max_turns: "failure",
  error_during_execution: "failure",
  waiting_human: "waiting",
  waiting_signal: "waiting",
  NEED_INFO: "waiting",
  BUG_DETECTED: "warning",
  BUDGET_EXHAUSTED: "warning",
  ESCALATED: "warning",
  canceled: "idle",
  done: "idle",
  continued_as_new: "idle",
};

export function statusToken(status: string): StatusToken {
  return STATUS_MAP[status] ?? "idle";
}

export function formatCost(costKnown: boolean, costUSD: number): string {
  return costKnown ? `$${costUSD.toFixed(4)}` : "cost unknown";
}
