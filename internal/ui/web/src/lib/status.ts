export type StatusToken = "running" | "success" | "failure" | "waiting" | "warning" | "idle";

const STATUS_MAP: Record<string, StatusToken> = {
  running: "running",
  RUNNING: "running",
  completed: "success",
  COMPLETED: "success",
  TESTED: "success",
  failed: "failure",
  FAILED: "failure",
  terminated: "failure",
  timed_out: "failure",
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
