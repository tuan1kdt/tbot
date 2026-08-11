# UI parity pass — close the gap between the shipped SPA and the design

The React rework (internal/ui/web/) works end to end but does not yet look
like the design. This brief lists the exact gaps, found by rendering the
shipped UI at desktop width next to the mockups in this directory. The
canonical references are [design-spec.dc.html](design-spec.dc.html) (its
`:root` block is the token set) and the four mockups; the hard invariants in
[IMPLEMENTATION.md](IMPLEMENTATION.md) ALL still apply — reread its
"Hard invariants" section before touching anything.

Useful reference for ported behavior: the old single-file UI is readable at
`git show 954c1fb:internal/ui/index.html` — its renderGraph had a working
label-collision nudge and per-edge loop-count rows.

## Status (2026-08-12)

Every MUST item P1-P10 below is DONE. Neither MAY item (A1, A2, A3) was
implemented in this pass — see "MAY" for what that means for the UI today.
This was matched to the mockups by **code review and jsdom render tests**
(`internal/ui/web/src/App.test.tsx`, `src/lib/graphLayout.test.ts`); nobody
in this workflow opened the page in a real browser, so treat every claim
below as "renders the intended DOM/SVG structure and text under jsdom", not
"visually confirmed". `internal/ui/server.go` was not touched: a real
`npm run build` puts the vendored fonts under `dist/assets/`, which the
existing `GET /assets/` route already serves, so the MAY-adjacent Go-side
static-route extension this brief conditionally allowed was not needed and
was not made.

- **P1 · Fonts** — DONE. `@fontsource/ibm-plex-mono` and
  `@fontsource/ibm-plex-sans` (latin subset, weights 400/500/600/700 mono,
  400/500/600 sans) are vendored and wired via hand-written `@font-face`
  rules in `src/fonts.css` (not each package's own stylesheet, to avoid
  bundling the unused woff v1 fallback) into `--font-mono`/`--font-sans`.
  `npm run build` emits them as content-hashed `dist/assets/*.woff2` — no
  runtime CDN request.
- **P2 · Graph edge labels never overlap** — DONE. `lib/graphLayout.ts`'s
  `runSweep` places every chip (forward-edge midpoint labels, loop/backward
  chips at the bottom of the return arc, fan-out/join group labels) through
  one deterministic collision sweep keyed off `graph` alone (never off
  poll-varying text), nudging outward in `CHIP_STEP` increments until no two
  boxes overlap. Loop chips read `<STATUS> · ×N · M left` from
  `state.Loops`/`state.BudgetRemaining` and tint `--warning` at
  `BudgetRemaining === 0` (`decorateGraph`). Covered by
  `src/lib/graphLayout.test.ts`, whose "chip de-collision sweep" suite runs a
  fixture built to FORCE a collision (two forward edges between the same pair
  of single-row columns, so both chips are emitted at the identical midpoint)
  and asserts the nudge actually fires (a whole number of `CHIP_STEP`s) and
  that no two boxes in `layout.chipBoxes` overlap under the module's own
  exported `hits()` predicate. The fan-out fixture alone did not exercise the
  nudge branch — its three chips start disjoint — so it is asserted for
  non-overlap only.
- **P3 · Loop traversal counts** — DONE. `components/LiveState.tsx` renders
  one `loop <from>-><to> · N traversals` row per `state.Loops` entry
  (sorted, so ordering is stable across polls), in addition to the P2 chip.
- **P4 · Fan-out visuals** — DONE. `graphLayout.ts` reads both `edge.fanout`
  and `edge.join`: fork legs group into a `fan-out ·N` label (suffixed
  `(pending)` until a branch has actually run), converging legs group into
  a `join` label, and the pending direction (never-yet-traversed edges)
  renders dashed via `decorateGraph`'s tint/dash decision. A `buildGraphLayout`
  unit test suite exists in `src/lib/graphLayout.test.ts` using a fixture
  shaped exactly like `examples/fanout.json`'s topology (coder/linter/
  tester/reviewer, fanout+join expansion, sorted-by-name nodes).
- **P5 · Live output polish** — DONE. `components/LiveOutput.tsx`: each tab
  gets a pulsing status dot only while the run is `running`, its colour
  taken from the ONE status→token map keyed on `phase || status` — the run's
  `State.Phase`, since Temporal's execution status stays `running` while a
  run is parked, so a parked run's dot tints `--waiting` per the waiting
  mockup rather than `--running`. The footer is three-way: `— ended —` once
  the run is closed, a static (non-animating) `--waiting` dot reading
  `paused · waiting for human` while the phase is `waiting_human`/
  `waiting_signal`, and otherwise the blinking `streaming…` cursor row until
  a `result` row arrives. Tag chips are styled by kind (`tool_use` names on
  `--surface-raised` via the generic tool-chip class, `result` tinted by
  the same status→token map off the outcome segment of its own text — the
  map carries the harness result subtypes (`success`, `error*`) for exactly
  that lookup — `rate limit` in `--warning`, `raw` in `--idle`).
- **P6 · Top bar and header parity** — DONE. `components/TopBar.tsx` takes
  `view: "runs" | "detail"` (breadcrumb `TBOT / runs` or `TBOT / run
  detail`) and `pollMs` (required prop, not a hardcoded literal) to render
  the right-aligned `POLLING · 2S` micro-label with its own pulsing dot,
  swapping to the real error string with a `--failure` dot on an
  unreachable poll. `components/RunHeader.tsx` renders the status pill with
  an inline dot that pulses only while running/waiting, and started/closed
  as muted-label + value pairs.
- **P7 · Live state panel parity** — DONE. `components/LiveState.tsx`: cost
  renders as the large tabular-nums figure (`cost-figure`, " accounted"
  suffix gated on `CostKnown`); the heartbeat footnote line ("Status lines
  refresh ~every 48s …") is present verbatim; a `fan-out` kv row lists
  `state.ActiveAgents` when non-empty (falling back to `current agent`
  otherwise); an `attempt > 1` badge (`retry-badge`) is the solid
  `--warning`-filled class, distinct from the plain `attempt-badge`; the
  stale marker computes and renders the actual gap (`formatGap`, e.g.
  "no heartbeat 2m14s") rather than a fixed string, gated at 90s past the
  ~48s heartbeat cadence.
- **P8 · Rail behavior** — DONE. `components/Rail.tsx` renders exactly one
  of `LiveState` (state present) or `ResultPanel` (result present) in the
  same rail slot — never both — matching the server's own "GetState only on
  running workflows" behavior. `BranchTable` takes a `source: "state" |
  "result"` prop so its column set (git-branch column while running,
  message column when closed) and its data source track which one is live.
  `ArtifactList` renders name-left, `size · mtime` right, with the spec's
  dashed hairline separators.
- **P9 · Type/table discipline** — DONE, with the scope stated exactly.
  `styles/tables.css` centralizes 2%-ink zebra striping, sticky headers and
  the uppercase table-header micro-label at the spec's tracking. It does
  **not** carry `tabular-nums`: a blanket `td` rule would also catch run
  ids, git branches and message text that merely contain digits, so
  `tabular-nums` is applied at the call sites that know a cell is numeric —
  `.tnum` (tokens.css; the run list's started/closed timestamps), `.num`
  (panels.css; the per-agent history's inv./retries) and `.cost-figure`
  (panels.css) — plus `.pill`. Spacing/radius/type in `tokens.css`,
  `tables.css`, `panels.css`, `chrome.css`, `liveoutput.css` and
  `graph.css` read from the `:root` custom properties **wherever the mockup
  value is a token value**; the mockups' off-scale values (11.5px, 10.5px,
  9.5px, 6px, 7px, 10px, 13px, 14px, 22px …) stay literals with an inline
  note saying so, since inventing tokens for them would move pixels. Two
  further literals are deliberate and annotated: `.node-box`'s 120×52 is
  geometry that must equal `graphLayout.ts`'s `G.NODE_W`/`G.NODE_H`, and
  `.run-head`'s negative margin must track `.screen`'s own padding.
- **P10 · Render smoke tests** — DONE. `vite.config.ts` gained a `test`
  block (`environment: "jsdom"`, `globals: true`); `package.json` gained
  `jsdom`, `@testing-library/react`, `@testing-library/dom` as devDeps.
  `src/App.test.tsx` mounts the real `<App />` through its actual `fetch`
  boundary (a URL-keyed fetch stub, not a hand-normalized shortcut) against
  raw wire-shaped fixtures in `src/test/fixtures.ts` — Go casing and Go
  nulls (`state: null`, `result.Branches: null`, etc.) — for all four
  required states (running-with-fanout, waiting_human, closed-failed,
  closed-completed), asserting the key panels render, agent-authored text
  (including a deliberately HTML-shaped string) lands as plain text nodes
  and never as parsed markup, and that **both** the selected output tab and
  the answer-form draft survive a simulated 2s poll tick. Two further cases
  serve a real NDJSON body through the same stubbed `Range` fetch to pin the
  `result` tag's colour (`--success` / `--failure`), and one mounts a parked
  run to pin the waiting tab dot and the `paused · waiting for human`
  footer. This is the test class PARITY.md called out as the one that would
  have caught the 001bc8f blank-page crash.

Repaired after adversarial review of that commit (round 1), all frontend-only:
the live-output tab dot went back through the one status→token map instead of
a hardcoded `token-running` (it read gold on a parked run, where the mockup
reads `--waiting`); the panel gained the mockup's paused footer; the status
map gained the harness `result` subtypes (`success`, `error*`) it was being
queried with but never carried, so the `result` tag stopped resolving to
`--idle` for every real stream; the P2 collision sweep and the answer-draft
poll survival got assertions that actually exercise them; and P9's recorded
scope was narrowed to what shipped (see P9 below) while the exact-token
substitutions it claimed were carried out in the per-area sheets.

Also fixed in this pass, discovered by the authoritative build: `App.tsx`
had three `<TopBar conn={conn} />` call sites missing the newly-required
`pollMs`/`view` props (a `tsc -b` compile error, not a design gap) — a
small mechanical fix, not a design decision.

## MUST — frontend-only, data already available

- **P1 · Fonts.** Vendor IBM Plex Mono (400/500/600/700) and IBM Plex Sans
  (400/500/600) as woff2 bundled by Vite (e.g. the `@fontsource/ibm-plex-mono`
  and `@fontsource/ibm-plex-sans` npm packages, importing only those weights),
  wired to `--font-mono`/`--font-sans` per the spec. No runtime CDN request —
  the built `dist/` must contain the font files. This is the single largest
  visual gap.
- **P2 · Graph edge labels never overlap.** Today the forward label and the
  loop edge's label render garbled on top of each other between two nodes.
  Per the mockups: forward edges get a small label chip at their midpoint;
  loop/backward edges get their chip at the bottom of the return arc, reading
  `<STATUS> · ×N · M left` where N = `state.Loops["from->to"] ?? 0` and
  M = `state.BudgetRemaining` (chip tints `--warning` when M is 0). Two
  labels sharing a midpoint must nudge apart (see the old UI's rule).
- **P3 · Loop traversal counts.** `state.Loops` is currently fetched and
  never rendered. Besides the edge chip (P2), the live-state panel shows one
  `loop <from>-><to> · N traversals` row per entry, like the old UI.
- **P4 · Fan-out visuals.** Fan-out fork legs and join legs render per the
  mockup: a `fan-out ·N` label on the fork fan, a `join` label on the
  converging legs, dashed styling for the pending direction. Add a
  `buildGraphLayout` unit test with a fanout fixture (nodes/edges shaped like
  ui/graph.go's Fanout/Join expansion, e.g. from examples/fanout.json's
  topology).
- **P5 · Live output polish.** Per-tab pulsing status dot for in-flight
  agents; a blinking `streaming…` cursor row at the bottom while the run is
  live and the tail is not done; tag chips styled by kind per the spec (tool
  names on `--surface-raised`, `result` in its status color, `rate limit` in
  `--warning`, `raw` in `--idle`).
- **P6 · Top bar and header parity.** Breadcrumb `TBOT / runs` or
  `TBOT / run detail`; right-aligned `POLLING · 2S` micro-label with pulsing
  dot; the status pill carries an inline dot that pulses only while
  running/waiting; started/closed rendered as muted-label + value pairs.
- **P7 · Live state panel parity.** Cost as the large tabular-nums figure;
  the heartbeat footnote line ("Status lines refresh ~every 48s …"); the
  `fan-out` row listing ActiveAgents; attempt>1 badge is solid `--warning`
  fill (the loudest thing in its row); stale marker shows the actual gap
  ("no heartbeat 2m14s"), not a fixed string.
- **P8 · Rail behavior.** Closed runs swap the live-state block for the
  result block in the same rail slot; branch tables render from State while
  running AND RunResult when closed; artifacts list styled name-left,
  `size · mtime` right, dashed hairline separators.
- **P9 · Type/table discipline.** tabular-nums on all numeric cells, zebra
  via 2% ink, sticky table headers, uppercase micro-labels with the spec's
  tracking, spacing/radius/border strictly from the tokens.
- **P10 · Render smoke tests.** Vitest + jsdom tests that actually render the
  app's detail view against **raw wire-shaped fixtures** — Go casing AND Go's
  nulls (`state: null`, `result.Branches: null`, `state.ActiveAgents: null`)
  — for four states: running-with-fanout, waiting_human, closed-failed,
  closed-completed. Assert the key panels exist and nothing throws. This is
  the test class that would have caught the blank-page crash; mock `fetch`,
  no live server needed.

## MAY — requires an additive Go-side field (allowed, with constraints)

**None of A1, A2, A3 were implemented in this pass** (they are out of scope
per this run's HARD RULES — the only Go-adjacent edit this run was permitted
was extending `internal/ui/server.go`'s static routes, and that extension
itself was not needed because the vendored fonts already land under
`/assets/`). The UI degrades exactly as it did before this pass for each:
the rail's per-agent history table still vanishes when a run closes (no
A1); the answer banner still shows only the raw `WaitingSignal` name, not
the agent's actual question or an escalation countdown (no A2); the loop
budget row still reads "N left" with no configured ceiling (no A3).

Every Go change here must be **additive only**: new struct fields, never a
json tag or rename on an existing field (State/RunResult marshal verbatim
into Temporal payloads/query responses). No behavior change in
internal/workflow's decisions — populating a new State field from values the
workflow already has is fine; new I/O or timers are not.

- **A1 · Per-agent history on closed runs.** RunResult gains
  `Agents map[string]AgentRecord` (same shape State exposes), filled at
  completion, so the rail's history table survives run close (the mockups
  show it on closed runs; today it vanishes with State).
- **A2 · Answer banner content.** State gains `WaitingQuestion string` (the
  NEED_INFO message that parked the run) and `WaitingDeadline string`
  (RFC3339, when the need_info_timeout escalates), both set only while
  parked, so the banner can show the agent's actual question and the
  "auto-escalates in …" countdown from the mockup.
- **A3 · Loop budget max.** Expose the configured `critic_loop_max` (e.g. on
  the graph payload ui/graph.go already digests from config) so the rail can
  render "3 left / 5 max" instead of just "3 left".

Skipping a MAY item is acceptable — say so in your response message; the UI
then degrades exactly as it does today for that datum.

## Acceptance criteria

- Everything in IMPLEMENTATION.md's acceptance list still passes: fresh
  checkout `go build ./...` + `go test ./...` with no Node, `npm ci && npm
  run build` reproduces the committed `dist/`, `npx vitest run` passes.
- `go test ./internal/ui/` includes TestStaticAssets_ServedFromEmbed passing
  against the new dist (fonts land under a path the routes serve — if Vite
  emits them outside `/assets/`, extend the routes AND that test). Verified:
  the real build puts fonts under `dist/assets/`, so `server.go` and its
  test were left untouched and the test still passes against the new dist.
- The P10 render smoke tests exist and pass; the P4 layout test exists.
- `src/api/types.ts`'s `GraphEdge.fanout` was corrected from `string[]` to
  `boolean` to match the wire (`internal/ui/graph.go`'s `graphEdge.Fanout`
  is a bool with json tag `fanout,omitempty`) — TS-side only, no Go change.
- Every MUST item above is implemented; every MAY item is either implemented
  or explicitly declared skipped in the envelope message.
- Docs: update CLAUDE.md/docs/architecture.md only if behavior or build steps
  changed; keep the verified/unverified discipline (no claims of live visual
  verification unless a human confirmed it).
