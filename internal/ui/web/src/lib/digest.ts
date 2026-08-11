export type TailRow = { tag: string; text: string };

const TOOL_INPUT_KEYS = ["file_path", "command", "pattern", "path", "url", "description"];
const TAIL_MAX_CHARS = 300;

function collapse(input: unknown): string {
  return String(input ?? "")
    .replace(/\s+/g, " ")
    .trim();
}

function clip(input: unknown): string {
  const text = collapse(input);
  return text.length > TAIL_MAX_CHARS ? `${text.slice(0, TAIL_MAX_CHARS - 3)}...` : text;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return Boolean(value) && typeof value === "object" && !Array.isArray(value);
}

function toolArg(input: unknown): string {
  if (!isRecord(input)) return "";
  for (const key of TOOL_INPUT_KEYS) {
    const value = input[key];
    if (typeof value === "string" && value.length > 0) return value;
  }
  return "";
}

export function digestLine(line: string): TailRow[] {
  let event: unknown;
  try {
    event = JSON.parse(line);
  } catch {
    return [{ tag: "raw", text: clip(line) }];
  }
  if (!isRecord(event)) return [{ tag: "raw", text: clip(line) }];

  switch (event.type) {
    case "system":
      return [{ tag: "system", text: clip(event.subtype) }];
    case "assistant": {
      const blocks = isRecord(event.message) ? event.message.content : undefined;
      if (!Array.isArray(blocks)) return [];
      const rows: TailRow[] = [];
      for (const block of blocks) {
        if (!isRecord(block)) continue;
        if (block.type === "text") rows.push({ tag: "assistant", text: clip(block.text) });
        if (block.type === "tool_use") {
          rows.push({
            tag: clip(block.name) || "tool",
            text: clip(toolArg(block.input)),
          });
        }
      }
      return rows;
    }
    case "user": {
      const blocks = isRecord(event.message) ? event.message.content : undefined;
      if (!Array.isArray(blocks)) return [];
      const rows: TailRow[] = [];
      for (const block of blocks) {
        if (!isRecord(block) || block.type !== "tool_result") continue;
        const body = typeof block.content === "string" ? block.content : "";
        const prefix = block.is_error ? "error: " : "";
        rows.push({ tag: "tool_result", text: clip(prefix + body) });
      }
      return rows;
    }
    case "result": {
      const parts = [collapse(event.subtype) || "done"];
      if (typeof event.total_cost_usd === "number") parts.push(`$${event.total_cost_usd.toFixed(4)}`);
      if (typeof event.duration_ms === "number") parts.push(`${event.duration_ms}ms`);
      if (event.is_error) parts.push("ERROR");
      return [{ tag: "result", text: parts.join(" · ") }];
    }
    case "rate_limit_event":
      return [{ tag: "rate limit", text: clip(event.subtype) }];
    default:
      return [{ tag: clip(event.type) || "event", text: "" }];
  }
}
