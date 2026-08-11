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
  emits them outside `/assets/`, extend the routes AND that test).
- The P10 render smoke tests exist and pass; the P4 layout test exists.
- Every MUST item above is implemented; every MAY item is either implemented
  or explicitly declared skipped in the envelope message.
- Docs: update CLAUDE.md/docs/architecture.md only if behavior or build steps
  changed; keep the verified/unverified discipline (no claims of live visual
  verification unless a human confirmed it).
