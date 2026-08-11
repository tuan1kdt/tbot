import { describe, expect, it } from "vitest";

import { applyTail, byteLen, createTailState, syncTailAttempt } from "./tail";

describe("tail state machine", () => {
  it("handles 206 with content-range and suffix first fetch", () => {
    const tail = createTailState();
    applyTail(tail, {
      status: 206,
      contentRange: "bytes 5-15/20",
      text: "xxxx\nline1\n",
    });
    expect(tail.offset).toBe(16);
    expect(tail.rows.length).toBe(1);
  });

  it("handles 200 whole-file reset", () => {
    const tail = createTailState();
    tail.rows.push({ tag: "old", text: "old" });
    applyTail(tail, {
      status: 200,
      contentRange: "",
      text: '{"type":"system","subtype":"init"}\n',
    });
    expect(tail.rows).toEqual([{ tag: "system", text: "init" }]);
    expect(tail.offset).toBe(byteLen('{"type":"system","subtype":"init"}\n'));
  });

  it("treats 416 as steady state and rewinds on shrink", () => {
    const tail = createTailState();
    tail.offset = 50;
    applyTail(tail, { status: 416, contentRange: "bytes */49", text: "" });
    expect(tail.offset).toBe(0);
    expect(tail.rows).toEqual([]);
    expect(tail.done).toBe(false);
  });

  it("marks 404 as missing", () => {
    const tail = createTailState();
    applyTail(tail, { status: 404, contentRange: "", text: "" });
    expect(tail.missing).toBe(true);
  });

  it("keeps byte offsets for multi-byte utf-8", () => {
    const tail = createTailState();
    applyTail(tail, {
      status: 200,
      contentRange: "",
      text: '{"type":"assistant","message":{"content":[{"type":"text","text":"😀"}]}}\n',
    });
    expect(tail.offset).toBe(
      byteLen('{"type":"assistant","message":{"content":[{"type":"text","text":"😀"}]}}\n'),
    );
    expect(tail.rows).toEqual([{ tag: "assistant", text: "😀" }]);
  });

  it("resets tail when activity attempt changes", () => {
    const tail = createTailState();
    tail.offset = 123;
    tail.rows = [{ tag: "assistant", text: "previous attempt output" }];
    tail.pending = "partial";
    tail.started = true;
    tail.done = true;
    tail.attempt = 1;

    syncTailAttempt(tail, 2);

    expect(tail.attempt).toBe(2);
    expect(tail.offset).toBe(0);
    expect(tail.rows).toEqual([]);
    expect(tail.pending).toBe("");
    expect(tail.started).toBe(false);
    expect(tail.done).toBe(false);
  });
});
