# Persistent per-agent sessions (resume-based)

**Date:** 2026-08-10
**Status:** Approved design, pending implementation plan

## Goal

Today every agent invocation is a brand-new CLI session: a NEED_INFO answer,
a BUG_DETECTED loop back to the coder, or a validation retry each re-render
the full prompt template into a fresh `claude -p` / `cursor-agent -p` run,
and the agent re-reads the repo from scratch. Instead, each agent keeps **one
CLI session per run**: its first invocation creates the session, and every
later invocation of the same agent in the same run resumes that session with
a short follow-up message (`--resume <session-id>`).

Key insight the whole design rests on: **persistent session ≠ persistent
process**. The CLIs persist sessions on disk and resume by ID, so each
invocation stays a one-shot process inside a one-shot Temporal activity. The
layering (workflow → activities → harness), the determinism rules, and the
durability model all survive unchanged.

## Decisions made during brainstorming

- **Approach A: resume-based sessions.** Rejected B (persistent process per
  agent: long-lived activities, IPC, dies with the worker, breaks
  durability) and C (transcript replay into the prompt: token cost grows
  per loop, no CLI context cache).
- **No config knob.** Session mode is the default behavior, self-detected:
  it activates for any harness whose output carries a `session_id`. A
  harness that returns none keeps today's stateless behavior — natural
  backward compatibility, no schema change, nothing to migrate.
- **Follow-up messages are hardcoded** in the activity layer, not templated
  per agent. The initial invocation still renders the agent's
  `prompt_template`; follow-ups use fixed formats (below).
- **Retry duplication is accepted.** The activity `RetryPolicy` stays
  `MaximumAttempts: 3`. A rare infrastructure retry may deliver the same
  follow-up message twice into a session; the agent sees it twice, which is
  harmless in practice. No `--fork-session`, no per-turn retry lowering.
- **Scope: claude-code + cursor + mock** in this milestone. Both real
  wrappers already carry a top-level `session_id` (verified live 2026-08-10:
  claude-code fixture in `claudecode_test.go`, cursor dogfood run
  tbot-1786294936857108000). Resume behavior itself is **unverified until a
  dogfood run exercises it** — see Known gaps. `codex` stays a stub.
- **Validation retries also go through the session.** A schema-invalid
  response is answered with a follow-up message in the same session, not a
  full re-prompt. Consistent with NEED_INFO/feedback handling, and the agent
  keeps its context.

## Session ID data path

Deterministic end to end — the ID only ever enters the workflow as an
activity result, so replay is safe:

```
CLI wrapper JSON ──extract──▶ RunAgentOutput.SessionID
                                    │
                                    ▼
                    State.Agents[agent].SessionID   (workflow state)
                                    │
                                    ▼ (next invocation of the same agent)
                    RunAgentInput.SessionID ──▶ RunRequest.SessionID ──▶ --resume
```

The workflow always **adopts the latest `session_id` the CLI returned**,
even on resumed turns: if a future CLI version mints a new ID when
continuing a conversation, the chain follows it instead of resuming a stale
ID.

## Changes per layer

### `internal/extract`

New function, stdlib-only like the rest of the package:

```go
// SessionID returns the top-level "session_id" string of the first
// balanced JSON object in raw, or "" if there is none.
func SessionID(raw string) string
```

Reuses `firstBalancedObject`. A bare envelope (mock scripts today, any
wrapper without the key) yields `""` — which is exactly the "no session"
signal.

### `internal/harness`

`RunRequest` gains one field:

```go
// SessionID, when non-empty, asks the harness to resume that CLI session
// instead of starting a new one. Harnesses without session support ignore it.
SessionID string
```

The `Harness` interface is unchanged (still returns raw stdout).

- **claudecode**: append `--resume <id>` to the argument list when
  `req.SessionID != ""`. Everything else identical.
- **cursor**: append `--resume <id>` when non-empty. The exact flag
  spelling must be confirmed against the installed cursor-agent during
  implementation (`cursor-agent --help`), and the behavior is unverified
  until a live dogfood run (see Known gaps).
- **codex**: stub unchanged (`Run` still always errors).
- **mock**: see below.

### `internal/harness/mock`

The mock becomes session-faithful so workflow tests exercise the threading:

- `Run` wraps the scripted envelope the way real CLIs do:
  `{"result": "<envelope JSON>", "session_id": "mock-session-<agent>"}`.
  `internal/extract` already unwraps string `result` fields, so
  `ValidateOutput` is unaffected; only tests asserting exact raw bytes need
  updating.
- If `req.SessionID` is non-empty and differs from
  `"mock-session-<agent>"`, `Run` returns an error. A workflow that
  mis-threads session IDs now fails loudly in every mock-driven test.
- Scripts (`Step`, `Script`) are unchanged.

### `internal/activities`

`RunAgentInput` gains `SessionID string`; `RunAgentOutput` gains
`SessionID string` (extracted from the raw output via `extract.SessionID`
before it is written to disk — the raw file itself stays verbatim).

Prompt construction in `RunAgent` becomes a two-way switch:

- `in.SessionID == ""` (initial turn): render `in.PromptTemplate` with
  `in.Params` exactly as today.
- `in.SessionID != ""` (follow-up turn): ignore the template and build a
  hardcoded follow-up message from `in.Params`, checked in this order.
  Order matters: a validation retry keeps the turn's original
  `Feedback`/`HumanAnswer` in params and only adds `ValidationError`, so
  the error must win:

  1. `ValidationError` set →
     "Your last response was not a valid agent envelope. Errors: {err}.
     Respond again with only the corrected JSON envelope."
  2. `HumanAnswer` set →
     "You previously responded with NEED_INFO. Here is the human's answer:
     {answer}. Continue the task and finish with the same JSON envelope
     format as before."
  3. otherwise (`Feedback` and/or `SignalPayload`) →
     "Feedback on your work: {feedback}." and/or
     "An external signal arrived with this payload: {payload}." plus
     "Address it and finish with the same JSON envelope format as before."

  `Task` is deliberately **not** repeated on follow-ups — the session
  already has it.

### `internal/workflow`

- `AgentState` gains `SessionID string` (also surfaces in the `GetState`
  query, so the UI/debugging see it for free).
- `runAgentWithRetries` threads it: read `state.Agents[agent].SessionID`
  into each `RunAgentInput`, and write `RunAgentOutput.SessionID` back
  after every call — including between validation-retry iterations, so the
  retry resumes the session the failed attempt just created.
- `loop()`, edge resolution, pauses, budgets: **no changes**. The
  first-turn-vs-follow-up distinction is fully determined by whether a
  SessionID exists in state; the workflow makes no other new decisions.

Note the interaction that makes this design coherent: an agent's **first**
invocation may already carry `Feedback` (e.g. tester's first turn receives
the coder's message). That renders through the full template's
`{{if .Feedback}}` block as today, because no session exists yet. Only
turns with an existing session use the hardcoded follow-up.

### Worktrees

No changes needed, but a load-bearing existing property must be preserved:
`PrepareWorktree` is idempotent on identity, so an agent's workdir path is
stable across all its invocations in a run. CLI sessions are scoped to the
directory they were created in, so resume only works because the path never
changes mid-run. Worktree cleanup at run end leaves the CLI's session files
behind (they live under the CLI's own state dir, e.g. `~/.claude`), which
is harmless.

## Known gaps and accepted risks

Documented in `docs/architecture.md` when implemented, per the repo's
verified-vs-unverified discipline:

- **Resume is unverified until dogfooded.** Wrapper `session_id` presence is
  live-verified for both real harnesses; actually resuming (`--resume`) is
  spec-implemented-but-unverified until a live dogfood run exercises a
  NEED_INFO or critic-loop turn on each. Cursor's exact resume flag needs
  confirming at implementation time.
- **Worker affinity.** Session state lives on the worker's disk. With
  multiple workers on different hosts, a resumed turn can land on a worker
  that has no session file and fail. tbot already assumes worker/starter
  share a filesystem; this tightens it to effectively single-worker (or
  shared CLI state dirs). Documented, not solved.
- **Duplicate messages on activity retry.** Accepted (decision above).
- **No fallback on resume failure.** If the CLI errors because a session
  vanished (worker disk wiped mid-run), the activity fails, Temporal
  retries 3×, and the run FAILS. No silent fall-back to a fresh session —
  loud beats subtly-contextless.
- **Session context growth.** Follow-ups accumulate context in the CLI
  session, so per-turn cost grows over a long critic loop. Bounded by
  `critic_loop_max`; worth watching in dogfood runs.

## Testing

- `extract.SessionID`: table tests (wrapper with ID, bare envelope, no JSON).
- claudecode/cursor arg construction: assert `--resume` present iff
  `SessionID` non-empty (same style as existing fake-binary tests).
- mock: emits wrapper; errors on mismatched `req.SessionID`.
- workflow tests (Temporal test suite + mock): a critic-loop run asserts the
  coder's second turn carries the session ID from its first; a NEED_INFO run
  asserts the resumed turn does; a validation-retry run asserts the retry
  resumes the session created by the invalid attempt.
- Live dogfood run on claude-code and cursor to promote resume from
  unverified to verified (update CLAUDE.md / architecture.md accordingly).

## Out of scope

- codex session support (still a stub).
- Multi-worker session affinity (Temporal sessions / sticky queues).
- Any config schema change or per-agent session opt-out.
- `--fork-session` / retry-idempotency machinery.
- Cross-run session reuse (sessions are strictly per-run).
