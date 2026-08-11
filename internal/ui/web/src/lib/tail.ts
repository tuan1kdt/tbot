import { digestLine, type TailRow } from "./digest";

const CR_RANGE = /^bytes (\d+)-(\d+)\/(\d+)$/;
const CR_UNSAT = /^bytes \*\/(\d+)$/;
const MAX_ROWS = 300;

export type TailState = {
  offset: number;
  pending: string;
  rows: TailRow[];
  missing: boolean;
  done: boolean;
  started: boolean;
  attempt: number;
};

export type TailResponse = {
  status: number;
  contentRange: string;
  text: string;
};

export function createTailState(): TailState {
  return { offset: 0, pending: "", rows: [], missing: false, done: false, started: false, attempt: 0 };
}

export function resetTail(tail: TailState): void {
  tail.offset = 0;
  tail.pending = "";
  tail.rows = [];
  tail.done = false;
  tail.started = false;
}

export function syncTailAttempt(tail: TailState, attempt: number): void {
  if (attempt <= 0) return;
  if (tail.attempt > 0 && attempt !== tail.attempt) {
    resetTail(tail);
  }
  tail.attempt = attempt;
}

export function byteLen(text: string): number {
  return new TextEncoder().encode(text).length;
}

export function absorbTailText(tail: TailState, text: string): void {
  if (!text) return;
  tail.pending += text;
  const lines = tail.pending.split("\n");
  tail.pending = lines.pop() ?? "";
  for (const line of lines) {
    if (!line.trim()) continue;
    tail.rows.push(...digestLine(line));
  }
  if (tail.rows.length > MAX_ROWS) {
    tail.rows = tail.rows.slice(tail.rows.length - MAX_ROWS);
  }
}

export function applyTail(tail: TailState, response: TailResponse): void {
  const cr = response.contentRange;
  const text = response.text;
  if (response.status === 206) {
    const match = CR_RANGE.exec(cr);
    const first = !tail.started;
    tail.started = true;
    tail.missing = false;
    tail.done = false;
    let body = text;
    if (match) {
      tail.offset = Number.parseInt(match[2], 10) + 1;
      if (first && Number.parseInt(match[1], 10) > 0) {
        const nextLine = body.indexOf("\n");
        body = nextLine < 0 ? "" : body.slice(nextLine + 1);
      }
    }
    absorbTailText(tail, body);
    return;
  }
  if (response.status === 200) {
    tail.started = true;
    tail.missing = false;
    tail.done = false;
    tail.rows = [];
    tail.pending = "";
    tail.offset = byteLen(text);
    absorbTailText(tail, text);
    return;
  }
  if (response.status === 416) {
    tail.started = true;
    tail.missing = false;
    tail.done = true;
    const unsat = CR_UNSAT.exec(cr);
    if (unsat && Number.parseInt(unsat[1], 10) < tail.offset) {
      resetTail(tail);
    }
    return;
  }
  if (response.status === 404) {
    tail.missing = true;
  }
}
