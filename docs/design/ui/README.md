# UI rework — design deliverables

Design for the React/TypeScript rebuild of tbot's embedded web UI, produced in
Claude Design (project
`https://claude.ai/design/p/af830eed-8d42-45a7-90f1-9949798f1c7e`) on
2026-08-11 and vendored here verbatim so agents and humans can read it without
any external account.

| File | What it is |
| --- | --- |
| [design-spec.dc.html](design-spec.dc.html) | The written spec: design direction, tokens (`:root` CSS block), layout system, component inventory with states, screen specs |
| [run-list.dc.html](run-list.dc.html) | Mockup — run list (toggle in the corner previews the empty state) |
| [run-detail-running.dc.html](run-detail-running.dc.html) | Mockup — run detail, running with a 3-branch fan-out in flight |
| [run-detail-waiting-on-human.dc.html](run-detail-waiting-on-human.dc.html) | Mockup — run detail, parked on NEED_INFO with the sticky answer banner |
| [run-detail-closed-failed.dc.html](run-detail-closed-failed.dc.html) | Mockup — run detail, closed FAILED with the result rail |
| [IMPLEMENTATION.md](IMPLEMENTATION.md) | The implementation brief: stack, hard invariants, acceptance criteria |
| support.js, doc-page.js | Design-tool runtime, vendored only so the `.dc.html` files render when opened in a browser. Not part of tbot's UI. |

Open any `.dc.html` file directly in a browser to view it (`support.js` must
sit beside it, as here). The mockups use the design tool's `<x-dc>` /
`sc-if` / `{{ … }}` templating with a small state script at the bottom —
treat them as **visual reference and token source**, not as code to copy:
the production implementation is React/TypeScript per IMPLEMENTATION.md.

Two mockup details are illustrative, not contractual: agent harness sublabels
("cursor-cli", model names in transcripts) and the sample data. The tokens,
layout, component states, and status-color semantics ARE contractual — the
spec's `:root` block is the canonical token set.
