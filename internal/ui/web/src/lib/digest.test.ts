import { describe, expect, it } from "vitest";

import { digestLine } from "./digest";

describe("digestLine", () => {
  it("digests all known event types", () => {
    expect(digestLine('{"type":"system","subtype":"init"}')).toEqual([
      { tag: "system", text: "init" },
    ]);
    expect(
      digestLine(
        '{"type":"assistant","message":{"content":[{"type":"text","text":"hello"},{"type":"tool_use","name":"Shell","input":{"command":"go test ./..."}}]}}',
      ),
    ).toEqual([
      { tag: "assistant", text: "hello" },
      { tag: "Shell", text: "go test ./..." },
    ]);
    expect(
      digestLine(
        '{"type":"user","message":{"content":[{"type":"tool_result","content":"ok"}]}}',
      ),
    ).toEqual([{ tag: "tool_result", text: "ok" }]);
    expect(
      digestLine(
        '{"type":"result","subtype":"success","total_cost_usd":0.12,"duration_ms":1500}',
      ),
    ).toEqual([{ tag: "result", text: "success · $0.1200 · 1500ms" }]);
    expect(digestLine('{"type":"rate_limit_event","subtype":"slow down"}')).toEqual(
      [{ tag: "rate limit", text: "slow down" }],
    );
  });

  it("degrades torn and non-json lines to raw", () => {
    expect(digestLine('{"type":"assistant"')).toEqual([
      { tag: "raw", text: '{"type":"assistant"' },
    ]);
    expect(digestLine("just text")).toEqual([{ tag: "raw", text: "just text" }]);
  });

  it("uses tool-input allowlist only", () => {
    expect(
      digestLine(
        '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"unknown":"nope","description":"useful"}}]}}',
      ),
    ).toEqual([{ tag: "Edit", text: "useful" }]);
  });
});
