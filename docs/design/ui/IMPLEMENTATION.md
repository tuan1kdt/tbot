# UI rework — implementation brief

Replace the single-file frontend ([internal/ui/index.html](../../../internal/ui/index.html),
~1,060 lines of inline CSS + vanilla JS) with a **React 19 + TypeScript + Vite**
app, embedded in the worker binary exactly as before. The Go API does not
change. The design is fixed: see [README.md](README.md) for the spec and
mockups in this directory — the spec's `:root` block is the canonical token
set.

## Target shape

```
internal/ui/
  web/                  # the Vite project (new)
    package.json
    vite.config.ts      # dev proxy: /api -> http://127.0.0.1:8484
    src/
      api/types.ts      # TS types for the JSON contract (see "Casing" below)
      lib/tail.ts       # Range-tail state machine, ported verbatim-in-spirit
      lib/digest.ts     # NDJSON -> {tag,text}[] digester, ported
      lib/*.test.ts     # Vitest unit tests for both (new — they have none today)
      components/ ...   # pills, graph, panels, answer form, tables
    dist/               # BUILT OUTPUT, COMMITTED (see "Build integration")
  embed.go              # switches to //go:embed all:web/dist
  server.go             # UNCHANGED except serving the SPA instead of indexHTML
  graph.go              # unchanged
```

## Hard invariants (each one exists for a reason — see the comments in the
## current index.html and server.go before touching its area)

1. **Untrusted output.** Every agent-authored string (transcript rows, status
   lines, artifact names, messages) renders as plain text nodes. Never
   `dangerouslySetInnerHTML`, never markdown-parsing agent text. Hostile
   content must not break layout: `overflow-wrap: anywhere` on transcript
   text, never `white-space: nowrap` on agent strings. The one attribute
   built from a name is the raw-link href, via `encodeURIComponent`.
2. **The tail protocol** (port from index.html's `applyTail`/`tailFetch`,
   keep the semantics exactly):
   - Transport is the existing artifact endpoint + HTTP Range on the 2s poll.
     No SSE, no WebSocket, no new endpoints.
   - HTTP 416 is the steady state ("no new bytes"), not an error; it must
     never surface in the connection banner.
   - Offsets are byte offsets (`TextEncoder`, never JS string length).
     `Content-Range` is authoritative for the next offset; never derive it
     from body length. First fetch is a suffix range (last 64KB), dropping
     the partial first line.
   - A Temporal activity retry truncates and refills the same stream file:
     reset the tail when the reported attempt number changes AND when a 416's
     `bytes */T` reports a size below the current offset.
   - Only the selected tab is tailed (each artifact request costs the server
     a DescribeWorkflowExecution).
3. **Content preservation across polls.** The answer textarea draft (keyed by
   run ID), the tail box's scroll position (autoscroll only when already at
   bottom), and the selected output tab all survive every 2s refresh.
4. **Cost semantics.** `CostKnown=false` renders the words "cost unknown" —
   never `$0.00`. A reported zero renders `$0.0000`.
5. **Casing is part of the wire contract.** `state` and `result` marshal Go
   structs verbatim (`Phase`, `CurrentAgent`, `ActiveAgents`, `Agents`,
   `Loops`, `BudgetRemaining`, `CostKnown`, `CostUSD`, `Branches`,
   `Outcome`, `FinalAgent`, `FinalStatus`, `Message`, `Artifacts` — Go-cased);
   everything else (`workflowId`, `runId`, `activities[].agent` …) is
   lowerCamel. Type both faithfully in `api/types.ts`; do NOT change the Go
   side (json tags there would change Temporal's payload encoding).
6. **Status vocabulary** per the design spec: one mapping from status string →
   token (`--running`, `--success`, `--failure`, `--waiting`, `--warning`,
   `--idle`), used identically by pills, graph nodes/edges, and tab dots.
   Unknown statuses fall back to `--idle` with the raw string as the label.
7. **Graph.** Render from the pre-digested `graph` JSON (`nodes`, `edges`
   with `on`/`loop`/`wait`/`signal`/`fanout`/`join`, wildcard `from: "*"`).
   Live tint per `state`, final edge into an end node per `result`, all
   in-flight fan-out branches pulse simultaneously. Layout must tolerate
   cycles that are not flagged `loop: true` (see the back-edge DFS in the
   current renderGraph). Hand-rolled SVG or a layout lib both acceptable;
   nodes/edges must be styled per the spec's component inventory.
8. **Motion discipline** per the spec: pulse only while truly in flight;
   nothing animates on poll refresh itself.

## Build integration

- `internal/ui/embed.go` embeds `web/dist` (`//go:embed all:dist` style).
  **Commit the built `dist/`** so `go build ./...` and `go test ./...` pass on
  a fresh checkout with no Node toolchain. Add a `make ui` target
  (`cd internal/ui/web && npm ci && npm run build`) and ignore
  `internal/ui/web/node_modules/` in .gitignore.
- Fonts: IBM Plex Mono (+ Plex Sans for prose) vendored as woff2 inside the
  Vite project so the built page loads no CDN at runtime. If vendoring the
  files is not achievable in your environment, fall back to
  `ui-monospace, SFMono-Regular, Menlo, monospace` and say so in your
  response message — do not ship a runtime Google Fonts link.
- The SPA keeps hash routing (`#/run/<id>`) so `GET /{$}` stays the only
  HTML route and deep links keep working without server-side routing.

## Acceptance criteria

- Fresh checkout: `go build ./...` and `go test ./...` pass without Node.
- `cd internal/ui/web && npm ci && npm run build` succeeds and reproduces
  `dist/` ; `npx vitest run` passes, with real unit tests covering
  `lib/tail.ts` (206/200/416/404 transitions, retry reset, shrink reset,
  byte offsets with multi-byte UTF-8) and `lib/digest.ts` (all event types,
  torn lines, non-JSON lines, the tool-input allowlist).
- All information from the current UI survives: run list; run detail header;
  graph; live state incl. per-agent heartbeat lines with attempt/stale
  markers; per-agent history table; fan-out branch tables (running AND
  closed); answer panel for waiting_human/waiting_signal (signal name shown);
  result panel; artifacts list; per-source degraded error strips.
- Update CLAUDE.md's `internal/ui` bullet and docs/architecture.md for the
  new build story, keeping the verified/unverified documentation discipline.
