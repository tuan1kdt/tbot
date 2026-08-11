# cursor-agent stream-json probe

**Date:** 2026-08-11 (UTC)  
**CLI:** `cursor-agent` **2026.08.04-aaa8809**  
**Version delta:** flat-json shape was verified on **2026.07.09-a3815c0** (2026-08-10 dogfood); this probe used a newer CLI.

**Scratch cwd:** disposable `mktemp -d` (not the worktree). Nested invocation bounded by a 120s background kill (no `timeout`/`gtimeout` on this Darwin host). Prompt: `reply with exactly OK`. No `--resume`.

Raw transcripts (committed): [`transcripts/`](transcripts/).

## Argv matrix

| id | model | `--stream-partial-output` | exit | bytes | lines |
|---|---|---|---|---|---|
| `grok-stream` | `cursor-grok-4.5-high` | no | 0 | 1262 | 7 |
| `grok-stream-partial` | `cursor-grok-4.5-high` | yes | 0 | 1588 | 9 |
| `gpt-stream` | `gpt-5.6-sol-high` | no | 0 | 849 | 4 |
| `gpt-stream-partial` | `gpt-5.6-sol-high` | yes | 0 | 1022 | 5 |

Exact argv for each (adapter-shaped, `--model` included):

```
cursor-agent -p --output-format stream-json --trust --force --model <id> "reply with exactly OK"
# with partial:
cursor-agent -p --output-format stream-json --stream-partial-output --trust --force --model <id> "reply with exactly OK"
```

`--verbose` was **not** required: every probe above succeeded without it (unlike `claude -p` + `stream-json`).

## Per-transcript inventory

### `grok-stream` (no partial)

- Distinct ordered `(type, subtype)`: `(system, init)`, `(user, null)`, `(thinking, delta)`, `(thinking, completed)`, `(assistant, null)`, `(result, success)`
- Final line keys: `duration_api_ms`, `duration_ms`, `is_error`, `request_id`, `result`, `session_id`, `subtype`, `type`, `usage`
- Final `result` field: string `"OK"`; `session_id` present; **no** `total_cost_usd` (only `usage` token counts — same as flat `--output-format json`)

Full transcript: [`transcripts/grok-stream.stdout`](transcripts/grok-stream.stdout)

### `grok-stream-partial`

- Same distinct types as above; more `thinking/delta` lines; **two** `assistant` lines (partial + final) before `result`
- Final line key set: identical to non-partial
- Full transcript: [`transcripts/grok-stream-partial.stdout`](transcripts/grok-stream-partial.stdout)

### `gpt-stream` (no partial)

- Distinct ordered `(type, subtype)`: `(system, init)`, `(user, null)`, `(assistant, null)`, `(result, success)`
- Final line keys: same as grok (`usage`, no `total_cost_usd`)
- Full transcript: [`transcripts/gpt-stream.stdout`](transcripts/gpt-stream.stdout)

### `gpt-stream-partial`

- Same types; duplicate `assistant` line before `result`
- Full transcript: [`transcripts/gpt-stream-partial.stdout`](transcripts/gpt-stream-partial.stdout)

### Flat json control (same CLI session)

`cursor-agent -p --output-format json --trust --force --model cursor-grok-4.5-high "reply with exactly OK"` produced a single object with keys:

`duration_api_ms`, `duration_ms`, `is_error`, `request_id`, `result`, `session_id`, `subtype`, `type`, `usage`

— byte-for-byte the same key set as every stream `result` line above. Still no `total_cost_usd`.

## S2 decision: **FLIP**

Criterion-by-criterion, for **every** model id probed (`cursor-grok-4.5-high` and `gpt-5.6-sol-high`), with and without `--stream-partial-output`:

| # | criterion | verdict | evidence |
|---|---|---|---|
| a | stdout is NDJSON (every physical line independently valid JSON; no pretty-printed multi-line objects) | **PASS** | every line in all four transcripts `json.loads` as a dict; see inventory above |
| b | exactly one terminal line with top-level `"type":"result"` | **PASS** | `result_line_count=1` in each of the four probes; earlier lines are `system`/`user`/`thinking`/`assistant` only |
| c | that line carries the same info as the flat wrapper: string `result`, `session_id`, plus the cost field the probe shows | **PASS** | final line has string `result` and `session_id`; cost is absent as `total_cost_usd` and present only as `usage` — **identical** to the flat-json control on the same CLI. extract already reports cost unknown for cursor (`CostUSD` → `(0, false)`), so flipping does not invent `$0.00` |

All three hold for both model ids → safe to flip. One argv for every agent.

## S3 choices (implementation)

- Flip `--output-format` to `stream-json`.
- **Do not** add `--stream-partial-output`: without it, stdout already streams incremental events (`system`/`thinking`/`assistant` before `result`). Partial only adds duplicate `assistant` lines and extra `thinking/delta` noise; S2(a) still holds, but it is not needed for incremental delivery.
- **Do not** add `--verbose`: probes succeeded without it.

## M3 · Partial-output verdict

`--stream-partial-output` works (exit 0, still NDJSON, still one `result` line). Per-delta lines are tolerable for the tail panel but thrash a heartbeat digest if rendered. **Recommend OFF** (default argv omits the flag): stream-json alone already delivers live progress; partial duplicates the final assistant message.

## MAY skips

- **M1** skipped: no end-to-end Temporal/`make worker` run in this session — shape is verified at the CLI; claiming "cursor streaming verified live through tbot" would be dishonest without that run.
- **M2** skipped as a coding-turn measurement: only the trivial `OK` probes were timed (849–1588 bytes). Those sizes are recorded above; a real coding turn remains unmeasured.
- **M3** shipped as the recommendation above (omit partial).
