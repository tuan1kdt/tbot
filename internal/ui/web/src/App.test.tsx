import { afterEach, describe, expect, test, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import App from "./App";
import { closedCompleted, closedFailed, runningFanout, waitingHuman, type RawRunDetail } from "./test/fixtures";

// P10 — render the app's real detail view against RAW WIRE-SHAPED fixtures
// (Go casing, Go nulls) for the four required states, going through the
// app's actual fetch boundary so normalizeDetail is exercised the same way
// production is. See docs/design/ui/PARITY.md's P10 and commit 001bc8f (the
// blank-page-crash this test class exists to guard against).
//
// No live server, no Go process: fetch is a hand-rolled stub keyed by URL
// pattern, returning exactly the JSON these fixtures already declare as the
// wire shape.

type FakeResponseInit = {
  status?: number;
  json?: unknown;
  text?: string;
  headers?: Record<string, string>;
};

function fakeResponse({ status = 200, json, text, headers = {} }: FakeResponseInit) {
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: { get: (name: string) => headers[name] ?? null },
    json: async () => json,
    text: async () => text ?? (json !== undefined ? JSON.stringify(json) : ""),
  };
}

// One fetch stub serves every scenario: `/api/runs/<id>` returns the raw
// fixture (exactly as Go would marshal it — nulls included), `/api/runs`
// returns an empty list (never hit once a hash route is set before mount),
// and any `/artifacts/` Range request answers the tail protocol's own
// steady state (416, no new bytes) so LiveOutput's poll effect has something
// well-formed to chew on without needing a real stream body.
function installFetchStub(byWorkflowId: Record<string, RawRunDetail>) {
  const fetchMock = vi.fn(async (input: unknown) => {
    const url = String(input);
    if (url === "/api/runs") return fakeResponse({ json: { runs: [] } });
    const detailMatch = /^\/api\/runs\/([^/]+)$/.exec(url);
    if (detailMatch) {
      const id = decodeURIComponent(detailMatch[1]);
      const payload = byWorkflowId[id];
      if (!payload) return fakeResponse({ status: 404, text: "not found" });
      return fakeResponse({ json: payload });
    }
    if (url.includes("/artifacts/")) {
      return fakeResponse({ status: 416, headers: { "Content-Range": "bytes */0" } });
    }
    return fakeResponse({ status: 404, text: "not found" });
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

async function mountRun(payload: RawRunDetail, extra: Record<string, RawRunDetail> = {}) {
  window.location.hash = `#/run/${encodeURIComponent(payload.workflowId)}`;
  // jsdom (like a real browser) dispatches `hashchange` ASYNCHRONOUSLY after
  // the assignment above, not synchronously. If App mounts before that event
  // drains, its own hashchange listener (registered on mount) receives it and
  // fires `onHash`, which unconditionally calls setDetail(null) even though
  // the route didn't actually change — wiping out the detail this test just
  // waited for. Flushing a macrotask here lets the stray event fire and settle
  // while nothing is listening yet, before App ever mounts.
  await new Promise((resolve) => setTimeout(resolve, 0));
  const fetchMock = installFetchStub({ [payload.workflowId]: payload, ...extra });
  render(<App />);
  // The header's <h1> is the one place run.workflowId renders verbatim, so
  // waiting for it is waiting for normalizeDetail(raw) to have landed in
  // state — i.e. the real fetch boundary, not a hand-normalized shortcut.
  await screen.findByText(payload.workflowId);
  return fetchMock;
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  window.location.hash = "";
});

describe("P10 — render tests against raw wire fixtures", () => {
  test("running-with-fan-out: graph fan-out/join labels, both branches active, cost and loop-traversal row render", async () => {
    await mountRun(runningFanout);

    // @testing-library's `within` types its container as HTMLElement; SVGSVGElement
    // is a real DOM element that supports the same query surface, just not that
    // TS type, so the cast below is a type-only accommodation.
    const svg = document.querySelector("svg") as unknown as HTMLElement | null;
    expect(svg).toBeTruthy();
    const svgText = svg!.textContent ?? "";
    // Neither branch has failed and both are ActiveAgents, so the fork group
    // is NOT pending — graphLayout.test.ts pins this exact string for the
    // same fixture shape.
    expect(svgText).toContain("fan-out ·2");
    expect(svgText).toContain("join");

    // Both in-flight fan-out branches must pulse simultaneously (invariant 7 /
    // design spec "fan-out, all branches"), never just the first one.
    for (const agent of ["linter", "tester"]) {
      const title = within(svg!).getByText(agent);
      const nodeBox = title.parentElement;
      expect(nodeBox?.className ?? "").toContain("pulse");
    }
    // coder already completed this round and must NOT pulse.
    const coderBox = within(svg!).getByText("coder").parentElement;
    expect(coderBox?.className ?? "").not.toContain("pulse");

    // Live-state cost figure: CostKnown=true renders the dollar figure with
    // the " accounted" suffix appended (P7).
    expect(screen.getByText("$0.2456 accounted")).toBeDefined();

    // state.Loops renders its own traversal row, sorted key, off state.Loops
    // alone (never a hardcoded ceiling — A3 is out of scope).
    expect(screen.getByText("loop reviewer->coder")).toBeDefined();
    expect(screen.getByText("2 traversals")).toBeDefined();

    // Agent-authored heartbeat lines render as plain text (invariant 1). Each
    // line shares its DOM node with the " · N events · Ns" (and, once the
    // fixture's fixed-past lastHeartbeat reads as stale against a real
    // clock, a "· no heartbeat …" clause too) — match on the line's own text
    // via substring rather than the whole node's exact concatenation.
    expect(screen.getByText(/^Running lint checks on src\/\.\.\./)).toBeDefined();
    expect(screen.getByText(/^Executing test suite \(3\/10\)\.\.\./)).toBeDefined();
  });

  test("waiting_human: the answer panel renders with the human affordance, not the raw phase string", async () => {
    await mountRun(waitingHuman);

    expect(screen.getByText("Agent needs an answer · human-answer")).toBeDefined();
    expect(screen.getByRole("textbox")).toBeDefined();
    expect(screen.getByRole("button", { name: "Send signal" })).toBeDefined();
    // The affordance itself never falls back to the raw wire phase string
    // (the live-state panel's own "phase" kv row legitimately shows
    // "waiting_human" verbatim elsewhere on the same page — P7's rule for
    // that row specifically — so the assertion is scoped to the answer
    // panel, not the whole document).
    const answerSection = screen.getByText("Agent needs an answer · human-answer").closest("section");
    expect(answerSection?.textContent).not.toContain("waiting_human");

    // current agent shows the paused suffix while ActiveAgents is empty.
    expect(screen.getByText("reviewer (paused)")).toBeDefined();

    // The running fan-out branch table (state.Branches) renders its git
    // branch column — agent/config-authored text as plain text nodes.
    expect(screen.getByText("tbot/bbb222/linter")).toBeDefined();
    expect(screen.getByText("tbot/bbb222/tester")).toBeDefined();
  });

  test("closed-failed: the result block occupies the rail slot, and its branch table comes from result.Branches", async () => {
    await mountRun(closedFailed);

    expect(screen.getByText("Result")).toBeDefined();
    // The live-state block must NOT also render — the rail slot is swapped,
    // never both at once (P8).
    expect(screen.queryByText("Live state")).toBeNull();

    // Outcome pill + FinalStatus kv + the failing branch's own status pill +
    // the graph's terminal-edge chip (result.FinalStatus, drawn in the SVG)
    // are four independent renderings of the same literal "FAILED" string.
    expect(screen.getAllByText("FAILED")).toHaveLength(4);

    // result.Branches drives the table: column 3 is "message", never "git
    // branch" (that's the state.Branches variant, P8's column-set rule).
    expect(screen.getByText("message")).toBeDefined();
    expect(screen.queryByText("git branch")).toBeNull();

    // The failing branch shows its Error text (branch.Error takes priority
    // over branch.Message per BranchTable's own rule); the succeeding branch
    // shows its Message. Both are agent-authored plain text.
    expect(screen.getByText("exit status 1")).toBeDefined();
    expect(screen.getByText("No issues found.")).toBeDefined();
    // Must NOT fall back to Message once Error is present.
    expect(screen.queryByText("3 assertions failed.")).toBeNull();

    // The agent-authored closing message renders verbatim, including its
    // embedded quote characters, as a plain text node.
    expect(
      screen.getByText('Fan-out branch "tester" failed: 3 assertions failed in suite integration/checkout_test.go.'),
    ).toBeDefined();
  });

  test("closed-completed: unreported cost renders the words 'cost unknown', never $0.00", async () => {
    await mountRun(closedCompleted);

    expect(screen.getByText("cost unknown")).toBeDefined();
    expect(screen.queryByText("$0.00")).toBeNull();
    expect(screen.queryByText("$0.0000")).toBeNull();
    // The " accounted" suffix is gated on CostKnown; it must never appear
    // trailing the unknown-cost string.
    expect(screen.queryByText(/accounted/)).toBeNull();

    expect(screen.getByText("All checks passed.")).toBeDefined();
    expect(screen.getByText("tbot/ddd444/reviewer")).toBeDefined();
  });

  test("agent-authored text never becomes markup, even when it looks like HTML (invariant 1)", async () => {
    const hostile = 'All checks passed <b>but</b> a rogue <img src=x onerror="alert(1)"> snuck in & "quoted".';
    const payload: RawRunDetail = {
      ...closedCompleted,
      workflowId: "run-xss-injection-001",
      result: { ...closedCompleted.result!, Message: hostile },
    };
    await mountRun(payload);

    // React renders it as one plain text node...
    expect(screen.getByText(hostile)).toBeDefined();
    // ...never as parsed markup: no actual <b> or <img> element exists.
    expect(document.querySelector("b")).toBeNull();
    expect(document.querySelector("img")).toBeNull();
  });

  test("the selected output tab survives a 2s poll refresh (invariant 3)", async () => {
    // runningFanout's own artifacts only cover one agent's stream file; this
    // scenario needs two tabs to prove a *switch* survives a poll, so it
    // supplies its own two-stream wire payload built on the same fixture's
    // graph/state shape rather than editing the shared fixtures file.
    const twoTabFixture: RawRunDetail = {
      ...runningFanout,
      workflowId: "run-fanout-two-tabs",
      artifacts: [
        { name: "linter-1.stream.jsonl", size: 100, modTime: "2026-08-11T14:03:10Z" },
        { name: "tester-1.stream.jsonl", size: 200, modTime: "2026-08-11T14:03:20Z" },
      ],
    };
    await mountRun(twoTabFixture);

    expect(screen.getByRole("button", { name: "linter" })).toBeDefined();
    const testerTab = screen.getByRole("button", { name: "tester" });
    fireEvent.click(testerTab);

    expect(screen.getByRole("button", { name: "tester" }).className).toContain("active");
    expect(screen.getByRole("link", { name: /raw/ }).getAttribute("href")).toContain("tester-1.stream.jsonl");

    // Let the 2s poll tick at least once — App re-fetches the same detail,
    // but nothing in its poll path touches tailPick, so the selection must
    // still read "tester" afterwards.
    await act(async () => {
      await new Promise((resolve) => setTimeout(resolve, 2200));
    });

    expect(screen.getByRole("button", { name: "tester" }).className).toContain("active");
    expect(screen.getByRole("link", { name: /raw/ }).getAttribute("href")).toContain("tester-1.stream.jsonl");
  }, 8000);
});
