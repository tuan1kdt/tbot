# cursor streaming output — probe first, then flip

`claude-code` streams (`--output-format stream-json --verbose`, shape verified
live 2026-08-11). `cursor` does not: [internal/harness/cursor/cursor.go]
(../../../internal/harness/cursor/cursor.go) deliberately stays on
`--output-format json` because `cursor-agent`'s `stream-json` shape has never
been probed, while its flat-json shape IS live-verified (2026-08-10 dogfood,
cursor-agent 2026.07.09-a3815c0). The consequence for a cursor turn today: the
`.stream.jsonl` sink gets one blob at exit, the UI tail panel shows one late
line, and the heartbeat status line never says anything useful.

This run closes that gap — **but only if the probe earns it.** The whole point
of the current refusal is that a verified output shape is not traded for an
inferred one. So the deliverable of this run is, in order: evidence, then a
decision, then code. A run that produces the probe transcript and concludes
"do not flip, here is why" is a **success**, not a failure.

**Who runs this.** `examples/cursor-stream/workflow.json`, deliberately
model-diverse so that agreement between reviewers means something:

| agent | harness | model | owns |
|---|---|---|---|
| `coder` | cursor | `cursor-grok-4.5-high` | all of it |
| `review-evidence` | cursor | `gemini-3.1-pro` | S1, S2, fixture-vs-transcript |
| `review-semantics` | claude-code | `opus` | S3–S7 |
| `review-docs` | cursor | `gpt-5.6-sol-high` | S8, MAY declarations |
| `tester` (join) | claude-code | `fable` | builds, tests, verdict |

The coder is `cursor` itself: it has the best access to the CLI under test,
and probing from inside a cursor session is a nested invocation, so the coder
prompt bounds it with a timeout, a scratch cwd and a `NEED_INFO` escape hatch.
Its `COMPLETED` fans out to the three reviewers in parallel; their findings
join into `tester`, which runs the builds and tests and either accepts the
work or loops it back to the coder.

Read before touching anything:

- [internal/harness/cursor/cursor.go](../../../internal/harness/cursor/cursor.go)
  — the package doc and `Run`'s comment are the current contract, including
  the sentence saying whoever probes it can flip the one word.
- [internal/extract/extract.go](../../../internal/extract/extract.go) package
  doc — the two accepted stdout shapes, the detection/selection/scope rules,
  and the totality guarantee.
- [internal/activities/stream.go](../../../internal/activities/stream.go) —
  `streamTap`, `streamEvent`, `digestEvent`; the vocabulary there is
  claude-code's.
- `docs/architecture.md` → "Live agent output" and "Known gaps"; `CLAUDE.md` →
  "Current harness status".

## MUST

- **S1 · Probe the real shape, and commit the evidence.** Run `cursor-agent`
  yourself, in your worktree, with a trivial prompt (e.g. `reply with exactly
  OK`), capturing **full stdout to a file**, for both:

  1. `cursor-agent -p --output-format stream-json --trust --force <prompt>`
  2. the same plus `--stream-partial-output`

  Probe the argv the adapter actually builds, `--model` included: this
  workflow sets `model` per agent, so `cursor-agent` runs with
  `--model cursor-grok-4.5-high` for the coder and other ids for the cursor
  reviewers. A wrapper's `result`/`usage` shape plausibly differs between
  model vendors behind the same CLI, so probe **at least two** ids from
  `cursor-agent models` — the coder's grok id and one non-grok id (e.g.
  `gpt-5.6-sol-high` or `gemini-3.1-pro`) — and say which model produced each
  transcript.

  Write `docs/design/cursor-stream/PROBE.md` recording, for each: the date,
  `cursor-agent --version`, the exact argv, stdout byte count, line count,
  the ordered list of distinct `(type, subtype)` values observed, the exact
  key set of the final line, and the raw transcript itself (redact any
  absolute home path; if it is large, include the first and last few lines
  verbatim plus the full type/subtype inventory). Note the version delta: the
  flat-json shape was verified on 2026.07.09-a3815c0, and the installed CLI
  may be newer — say which version this probe used.

  **Hard gate:** if `cursor-agent` is missing, unauthenticated, hangs, or the
  probe cannot be run for any reason, respond `NEED_INFO` saying exactly what
  is missing. Do not infer the shape from documentation, from claude-code's
  shape, or from this brief. No code change may land on an unprobed shape.

- **S2 · Decide from the probe, and write the decision down.** The flip is
  safe only if ALL of these hold, each backed by a line you can point at in
  the transcript:

  a. stdout is NDJSON — every physical line is independently valid JSON, no
     pretty-printed multi-line objects anywhere (this is what makes
     `internal/extract`'s auto-detection safe by construction);
  b. exactly one terminal line has top-level `"type": "result"` (earlier
     lines may be progress, none of them may claim to be the result);
  c. that line carries the same information the flat wrapper does: a **string**
     `result` field holding the agent's answer, plus `session_id`, plus the
     cost field (`total_cost_usd` or whatever the probe shows).

  All three must hold **for every model id you probed**. If they hold for one
  model and not another, that is a "do not flip" — the adapter has one argv for
  every agent, so a shape that depends on which `--model` a config happens to
  set is not a shape tbot can rely on. Say so explicitly rather than picking
  the model that passes.

  If any criterion fails, **do not flip**: record which criterion failed and
  why in PROBE.md, leave the argv and the package doc's refusal in place
  (updating it to cite this probe as the evidence rather than "never
  probed"), do S8, and report `COMPLETED` describing the negative result.
  Half-flipping — e.g. flipping while `result` turns out to be an object, or
  while partial-output deltas break line-independence — is a `FAILED`-grade
  outcome, worse than not flipping.

- **S3 · Flip the adapter (only if S2 says yes).** Change the argv in
  `internal/harness/cursor/cursor.go` to `--output-format stream-json`. Add
  `--stream-partial-output` **only** if the probe shows it is needed for
  incremental delivery AND does not violate S2(a); if it is not needed, do not
  add it, and say in PROBE.md what it did. `claude-code` needs `--verbose`
  with `-p` + `stream-json`; state whether `cursor-agent` does too. Rewrite
  the package doc comment and `Run`'s comment: they currently argue for the
  refusal, and stale comments arguing the opposite of the code are worse than
  no comments. Update the argv assertions in
  `internal/harness/cursor/cursor_test.go`.

- **S4 · extract fixtures from the real transcript.** Add the probed cursor
  NDJSON as a fixture in `internal/extract/extract_test.go` (that file is the
  one place a stream shape is written down) and assert `Object`, `CostUSD`,
  `SessionID` and `ResultLine` all select the terminal result line for it.
  Prefer changing **no** algorithm: if cursor's shape needs an algorithm
  change, that is a signal to re-read S2 — and if you still conclude a change
  is required, it must keep (i) both existing shapes passing byte-for-byte,
  (ii) the fallback path unchanged when no line qualifies, (iii) the
  outermost-only scope rule, and (iv) totality over arbitrary bytes.

- **S5 · Digest the cursor vocabulary.** `digestEvent` renders claude-code's
  `assistant` / `system` / `result` events. Teach it cursor's event names only
  as the probe observed them, keeping every existing rule: an unrecognized
  event returns `""` meaning "keep the previous digest", every rendered string
  stays capped (`digestMaxBytes`, `assistantTextMaxBytes`) and sanitized, and
  no new untrusted field is rendered without a cap. If partial-output deltas
  make the digest thrash, say so and prefer the coarser event.

- **S6 · Cost and session must not lie.** If cursor's result line names cost
  or session differently from claude's, extraction either works or reports
  "not reported" — an unknown cost must never surface as `0.00` as though it
  were measured. Cover it with a test.

- **S7 · Invariants (do not "simplify" any of these).** `Run` returns raw
  stdout verbatim, unconditionally. A nil `Stream` sink changes behavior not
  at all. `harness.nonFatalWriter.Write` and `activities.streamTap.Write` both
  still always return `(len(p), nil)` — the redundancy is deliberate. No new
  config field, no new env var, no config knob gating the output format: one
  argv, one shape, whether or not a browser is watching. No change to
  `internal/workflow` (determinism), and no change to the wire casing of
  `State`/`RunResult`.

- **S8 · Docs, with the verified/unverified line kept exact.** Update
  `CLAUDE.md` ("Current harness status" cursor bullet), `docs/architecture.md`
  ("Live agent output" cursor bullet, the "Known gaps" cursor-stream bullet,
  and the extract cross-harness note), and `internal/extract/extract.go`'s
  package doc. Cite the probe by date and CLI version. Only claim what the
  probe showed: a probed stdout shape is "verified live"; an end-to-end tbot
  run is a different claim and needs M1; the heartbeat status-line path stays
  unverified unless a human watched it.

## MAY

Each of these is optional; skipping is fine, but say which you skipped and
why in your response message.

- **M1 · End-to-end live run through tbot.** Prove it in the real pipeline,
  not just the CLI: `temporal server start-dev`, `make worker`, run a small
  cursor workflow, and show that `<agent>-<invocation>.stream.jsonl` contains
  many lines written *while* the agent ran and that `.raw.json` holds only the
  result line. Record the run id and line count in PROBE.md. This is the only
  thing that turns "shape verified" into "cursor streaming verified live".
- **M2 · Measure the volume.** Record stdout bytes for one real cursor coding
  turn. "Stream volume is unmeasured" is a standing gap in docs/architecture.md
  for claude-code; a number for cursor is worth having.
- **M3 · Partial-output verdict.** If `--stream-partial-output` works, note
  whether per-delta lines are useful for the tail panel and tolerable for the
  digest, and recommend on/off with a reason.

## Acceptance criteria

- `docs/design/cursor-stream/PROBE.md` exists, contains a real transcript
  with a date and a CLI version, and states the S2 decision explicitly.
- `gofmt -l .` is empty; `go build ./...` and `go test ./...` pass — in
  particular `./internal/extract`, `./internal/activities`,
  `./internal/harness/...`.
- The code and its comments agree: nothing in the tree still argues cursor is
  deliberately unstreamed if it now streams (or vice versa).
- Every MUST item is done or, for S3–S6, correctly skipped because S2 said
  "do not flip" — with the reason in PROBE.md.
- No new config field, no new env var, no `internal/workflow` change.
