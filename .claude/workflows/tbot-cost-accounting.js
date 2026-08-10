export const meta = {
  name: 'tbot-cost-accounting',
  description: 'Add token/cost accounting and a cost budget to tbot, end to end',
  whenToUse: 'Run once to implement usage extraction, budgets.cost_max_usd enforcement, State/RunResult exposure, UI panel and docs for tbot.',
  phases: [
    { title: 'Survey' },
    { title: 'Design' },
    { title: 'Core' },
    { title: 'Wire' },
    { title: 'Surface' },
    { title: 'Verify' },
    { title: 'Repair' },
  ],
}

// ---------------------------------------------------------------------------
// Ground truth already established by inspecting artifacts/*/ *.raw.json.
// Given to every agent so nobody re-derives it (or guesses it wrong).
// ---------------------------------------------------------------------------
const GROUND_TRUTH = `
Observed wrapper shapes in this repo's own artifacts/ directory (real runs, not fixtures):

claude-code (e.g. artifacts/019fe76d-b0e0-71e0-a7c7-41023ca7f2ee/coder-0.raw.json):
  top-level keys include: is_error, duration_api_ms, num_turns, stop_reason, session_id,
  total_cost_usd, usage, modelUsage, subtype, result, type, duration_ms, uuid
  usage (snake_case):   {input_tokens, cache_creation_input_tokens, cache_read_input_tokens,
                         output_tokens, server_tool_use{...}, service_tier, cache_creation{...},
                         iterations:[...]}
  modelUsage:           {"<model-id>": {inputTokens, outputTokens, cacheReadInputTokens,
                         cacheCreationInputTokens, costUSD, contextWindow, maxOutputTokens,
                         canonicalModel, provider}}
  total_cost_usd:       a float, USD, ALREADY COMPUTED by the CLI.

cursor (e.g. artifacts/019fe779-a51a-75ff-aff3-670e37cf3604/coder-0.raw.json):
  top-level keys: type, subtype, is_error, duration_ms, duration_api_ms, result,
                  session_id, request_id, usage
  usage (camelCase!):   {inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens}
  NO cost field of any kind. NO modelUsage. NO total_cost_usd.

mock: raw output carries no usage at all.

So: token counts are available for both real harnesses under DIFFERENT key casings,
but USD cost is available ONLY from claude-code. Any design must handle
"tokens known, cost unknown" as a first-class case, not an error.
`

const REPO_RULES = `
Repository: /Users/tuanla/tbot (Go, Temporal-based multi-agent orchestrator).
Read CLAUDE.md and docs/architecture.md before touching anything.

Hard rules that will break the system if ignored:
1. internal/workflow is Temporal workflow code: NO time.Now() (use workflow.Now(ctx)),
   NO bare goroutines, NO I/O, no map-iteration-order-dependent decisions. Temporal
   replays history; divergence is a nondeterminism error.
2. internal/workflow performs NO I/O. All side effects are activities invoked by the
   string name constants exported from internal/activities.
3. workflow.State and workflow.RunResult are marshalled with Go-cased field names
   ON PURPOSE. Do NOT add json tags to them: that would change the Temporal payload
   encoding for already-recorded histories.
4. Adding a FIELD to an existing struct is replay-safe (old payloads decode with the
   zero value). Renaming or removing one is NOT. Only add.
5. Strict one-way import layering: config <- everything; workflow never imports
   activities' concrete type, only its name constants; internal/extract is
   stdlib-only and must stay that way.
6. Follow TDD: write the failing test first, then the implementation. Match the
   existing test style in the package you are editing.
7. Documentation discipline: README.md and docs/architecture.md deliberately separate
   live-verified behavior from spec-implemented-but-unverified behavior. Never promote
   an unverified claim.
`

// ---------------------------------------------------------------------------
// Schemas
// ---------------------------------------------------------------------------
const SURVEY_SCHEMA = {
  type: 'object',
  required: ['findings', 'files'],
  properties: {
    findings: { type: 'array', items: { type: 'string' } },
    files: {
      type: 'array',
      items: {
        type: 'object',
        required: ['path', 'why'],
        properties: {
          path: { type: 'string' },
          why: { type: 'string' },
          risk: { type: 'string' },
        },
      },
    },
    openQuestions: { type: 'array', items: { type: 'string' } },
  },
}

const DESIGN_SCHEMA = {
  type: 'object',
  required: ['usageStruct', 'extractionPoint', 'costUnknownPolicy', 'budgetField', 'enforcementPoint', 'specPath'],
  properties: {
    usageStruct: { type: 'string', description: 'Exact Go source of the Usage struct, including doc comments' },
    extractionPoint: { type: 'string', description: 'Which package/function parses usage out of raw output, and why there' },
    costUnknownPolicy: { type: 'string', description: 'What happens to a cost budget when the harness reports no cost' },
    budgetField: { type: 'string', description: 'Exact Go field + json tag added to config.Budgets' },
    enforcementPoint: { type: 'string', description: 'Exact function in internal/workflow where the budget is checked, and the resulting outcome' },
    specPath: { type: 'string', description: 'Path of the written decision doc' },
    rejected: { type: 'array', items: { type: 'string' } },
  },
}

const IMPL_SCHEMA = {
  type: 'object',
  required: ['done', 'filesChanged', 'testsAdded', 'summary'],
  properties: {
    done: { type: 'boolean' },
    filesChanged: { type: 'array', items: { type: 'string' } },
    testsAdded: { type: 'array', items: { type: 'string' } },
    summary: { type: 'string' },
    blockers: { type: 'array', items: { type: 'string' } },
  },
}

const VERDICT_SCHEMA = {
  type: 'object',
  required: ['pass', 'issues'],
  properties: {
    pass: { type: 'boolean' },
    issues: {
      type: 'array',
      items: {
        type: 'object',
        required: ['severity', 'file', 'problem'],
        properties: {
          severity: { type: 'string', enum: ['blocker', 'major', 'minor'] },
          file: { type: 'string' },
          problem: { type: 'string' },
          evidence: { type: 'string' },
        },
      },
    },
    commandOutput: { type: 'string' },
  },
}

// ---------------------------------------------------------------------------
// Phase 1 — Survey. Two independent readers, no overlap.
// ---------------------------------------------------------------------------
phase('Survey')

const [shapes, touchpoints] = await parallel([
  () => agent(`${REPO_RULES}

TASK: Establish the AUTHORITATIVE inventory of usage/cost/timing fields available to tbot.

${GROUND_TRUTH}

The summary above came from reading ONE raw file per artifacts/ subdirectory. Your job is to
make it exhaustive and trustworthy:
- Sweep EVERY artifacts/*/*.raw.json file, not one per directory. Report which usage keys are
  ALWAYS present, SOMETIMES present, and NEVER present, per harness.
- Cross-check against the committed fixtures in internal/harness/claudecode/claudecode_test.go
  and internal/harness/cursor/cursor_test.go (note: claudecode_test.go says usage/modelUsage
  were TRIMMED OUT of its fixture — say so explicitly if the fixture is therefore not a valid
  source of truth for this work).
- Read internal/extract/extract.go and state precisely how a usage parser would have to reach
  the wrapper object. Note that extract.Object() deliberately UNWRAPS into the envelope and
  extract.SessionID() deliberately reads only the OUTERMOST object. Which of those two is the
  right precedent for usage, and why?
- Report whether cursor EVER reports a cost field in any artifact. If not, say so unambiguously.

Do NOT modify any file. Report findings only.`,
    { label: 'survey:shapes', phase: 'Survey', schema: SURVEY_SCHEMA }),

  () => agent(`${REPO_RULES}

TASK: Map every integration point a token/cost accounting feature must touch in tbot. Read, do not edit.

Read at minimum:
  internal/activities/run_agent.go   (RunAgentInput / RunAgentOutput / RunAgent)
  internal/workflow/run.go           (Run, runner.loop, runAgentWithRetries, budget checks)
  internal/workflow/state.go         (State, AgentState, snapshot)
  internal/config/config.go          (Budgets)
  internal/config/validate.go        (layer-2 semantic rules)
  schemas/workflow-config.schema.json (layer-1 schema, budgets block)
  internal/ui/server.go and internal/ui/index.html (how State/RunResult reach the browser)

Produce, precisely:
- The exact call site where raw harness output is in memory and could be parsed once.
- The exact place where a per-run accumulator would live so it stays deterministic under replay.
- The exact place the existing critic-loop budget is enforced and what outcome it returns
  (so a cost budget can mirror it rather than invent a new mechanism).
- Every file that must change, with the risk attached to each.
- Any place where adding a field would change an existing Temporal payload encoding.
- How index.html currently renders live state, so a new panel matches the existing style
  (it is inline CSS/JS, no external assets, no build step — confirm this).`,
    { label: 'survey:touchpoints', phase: 'Survey', schema: SURVEY_SCHEMA }),
])

log(`Survey done: ${(shapes?.files?.length ?? 0)} shape sources, ${(touchpoints?.files?.length ?? 0)} touchpoints identified`)

// ---------------------------------------------------------------------------
// Phase 2 — Design. A real barrier: needs BOTH surveys to settle the data model.
// ---------------------------------------------------------------------------
phase('Design')

const design = await agent(`${REPO_RULES}

TASK: Decide the data model and semantics for tbot cost/token accounting, then WRITE IT DOWN.

${GROUND_TRUTH}

Survey of available fields:
${JSON.stringify(shapes, null, 2)}

Survey of integration points:
${JSON.stringify(touchpoints, null, 2)}

Decide, and justify each in one or two sentences:
1. The Go Usage struct. It must express "tokens known, cost unknown" without lying.
   Do NOT use a *float64 for cost if a bool companion reads better in JSON payloads —
   pick one and say why. Keep it flat and JSON-serializable (it crosses Temporal).
2. Where extraction lives. Candidates: a new func in internal/extract (stdlib-only, must
   read the OUTER wrapper not the envelope), vs. inline in activities.RunAgent. Pick one.
3. What a cost budget does when the harness reports no cost (cursor). Options include:
   enforce only over harnesses that report cost and document the hole; budget on tokens
   instead; require an explicit per-harness price table in config. Choose the option most
   consistent with this repo's documentation discipline — it prizes honest, narrow claims
   over impressive-sounding ones — and explicitly name what the chosen option does NOT cover.
4. The new config.Budgets field: exact name, Go type, json tag, whether it is optional,
   and the layer-1 + layer-2 validation rules for it.
5. Where enforcement happens in internal/workflow and which existing outcome it returns.
   Reuse BUDGET_EXHAUSTED if it fits; do not invent a new outcome without strong reason.
6. What is added to State / AgentState / RunResult, remembering rule 3 (no json tags there).

Then WRITE the decision to docs/specs/cost-accounting.md in the same style as the existing
docs/specs/timer-signal.md (read it first). Include a "Not covered" section. This file is the
contract the implementation agents will follow, so be exact: give real Go declarations, not prose.

Keep it minimal. Do not design a pricing engine, a metrics exporter, or a reporting subsystem.
The goal is: see what a run cost, and stop a run that costs too much.`,
  { label: 'design:decide', phase: 'Design', schema: DESIGN_SCHEMA })

log(`Design settled -> ${design?.specPath}. Cost-unknown policy: ${design?.costUnknownPolicy?.slice(0, 120)}`)

const SPEC = `
The design decision below is BINDING. Follow it exactly; do not re-litigate it.
If you believe it is wrong, implement it anyway and record the objection in your "blockers".

${JSON.stringify(design, null, 2)}

The full written spec is at ${design?.specPath} — read it before you start.
`

// ---------------------------------------------------------------------------
// Phase 3 — Core. Two lanes that touch disjoint packages, so they run together.
//   Lane A: internal/extract  ->  internal/activities   (A2 depends on A1)
//   Lane B: internal/config   +   schemas/              (independent of lane A)
// Each agent tests ONLY its own package here; the full suite runs in Verify,
// so a half-finished sibling lane cannot produce a misleading red build.
// ---------------------------------------------------------------------------
phase('Core')

const core = await parallel([
  async () => {
    const a1 = await agent(`${REPO_RULES}
${SPEC}

TASK (lane A, step 1): Implement usage extraction in the package the design names, with TDD.

${GROUND_TRUTH}

Requirements:
- Write the failing tests FIRST, in the existing table-driven style of that package.
- Cover, at minimum: claude-code shape (snake_case usage + total_cost_usd + modelUsage),
  cursor shape (camelCase usage, no cost), mock/bare-envelope output (no usage at all),
  malformed JSON, and output where the wrapper is absent entirely.
- Missing usage must be a normal "nothing to report" result, NEVER an error. Agent output is
  untrusted; a harness that reports nothing must not fail a run.
- If this lands in internal/extract, it stays STDLIB ONLY. No new dependencies.
- Do not touch any package other than the one you are implementing in.
- Run only that package's tests (go test ./internal/<pkg>/...). Report the output.`,
      { label: 'core:extract', phase: 'Core', schema: IMPL_SCHEMA })

    return agent(`${REPO_RULES}
${SPEC}

TASK (lane A, step 2): Wire the extracted usage through the RunAgent activity, with TDD.

Step 1 of this lane just completed:
${JSON.stringify(a1, null, 2)}

Requirements:
- Add the usage field to activities.RunAgentOutput (ADD only — see rule 4).
- Populate it in activities.RunAgent from the raw stdout it already holds in memory. Note it
  already calls extract.SessionID(raw) at that exact point; follow that precedent.
- Parsing must never turn a successful harness run into an activity error. An activity error
  triggers Temporal's RetryPolicy, which RE-INVOKES THE CLI — a real paid API call. A
  malformed usage block must not cost the user money.
- Write tests first, in internal/activities' existing style.
- Run only go test ./internal/activities/... and report the output.
- Do not touch internal/workflow, internal/config, internal/ui, or docs.`,
      { label: 'core:activities', phase: 'Core', schema: IMPL_SCHEMA })
  },

  () => agent(`${REPO_RULES}
${SPEC}

TASK (lane B): Add the cost budget to the config layer, with TDD. Both validation layers.

Requirements:
- Add the budget field to config.Budgets exactly as the design specifies (name, type, json tag,
  optionality).
- Layer 1: update schemas/workflow-config.schema.json's budgets block. Match the surrounding
  style, keep additionalProperties behaviour as it already is.
- Layer 2: add the semantic rule(s) to config.Validate(). Study how signal_timeout is validated
  ("required iff any edge has Signal") — it is the closest existing precedent for a
  conditionally-meaningful budget.
- A config that omits the new field must still load and validate. This is a non-negotiable
  backward-compatibility requirement: every file in examples/ must keep working untouched.
- Write tests first, in internal/config's existing table-driven style.
- Run only go test ./internal/config/... ./schemas/... and report the output.
- Do not touch internal/workflow, internal/activities, internal/ui, or docs.`,
    { label: 'core:config', phase: 'Core', schema: IMPL_SCHEMA })
])

const coreBlockers = core.filter(Boolean).flatMap(r => r.blockers ?? [])
if (coreBlockers.length) log(`Core blockers raised: ${coreBlockers.join(' | ')}`)

// ---------------------------------------------------------------------------
// Phase 4 — Wire. Single agent, deliberately not parallelised: this is the
// determinism-critical edit and it needs one coherent mental model.
// ---------------------------------------------------------------------------
phase('Wire')

const wired = await agent(`${REPO_RULES}
${SPEC}

TASK: Accumulate usage in the workflow state machine and enforce the cost budget. TDD.

The core layers are done:
${JSON.stringify(core.filter(Boolean), null, 2)}

Requirements:
- Accumulate per-agent and per-run totals in internal/workflow from the RunAgent activity's
  result. Accumulation happens in workflow code from activity outputs, which is deterministic —
  keep it that way. NO time.Now, NO goroutines, NO I/O.
- Add the totals to State / AgentState / RunResult per the design. ADD fields only, and do NOT
  add json tags to State or RunResult (rule 3 — it would change recorded payload encoding).
- Enforce the budget at the point the design names, returning the outcome it names. Mirror how
  critic_loop_max is already enforced in runner.loop rather than inventing a parallel mechanism.
- Count EVERY invocation, including validation retries. A run that burns its budget on retries
  has still burned it.
- Honour the cost-unknown policy from the design exactly. Do not silently treat unknown cost
  as zero unless the design explicitly says to, and if it does, make that visible in State.
- Write tests first, in internal/workflow's existing style. Use the mock harness. Cover at
  minimum: accumulation across a critic loop, accumulation across validation retries, the
  budget tripping mid-run, and a run whose harness reports no usage at all (must not trip,
  must not crash).
- Run go test ./internal/workflow/... and report the output verbatim.
- Do not touch internal/ui or docs.`,
  { label: 'wire:workflow', phase: 'Wire', schema: IMPL_SCHEMA })

// ---------------------------------------------------------------------------
// Phase 5 — Surface. UI and docs touch disjoint files; safe in parallel.
// ---------------------------------------------------------------------------
phase('Surface')

const surfaced = await parallel([
  () => agent(`${REPO_RULES}
${SPEC}

TASK: Surface cost and token usage in the embedded web UI.

Now implemented upstream:
${JSON.stringify(wired, null, 2)}

Requirements:
- internal/ui/server.go already passes State (running runs) and RunResult (closed runs) through
  to the browser. Confirm the new fields flow through without changes; if a change IS needed,
  make the smallest one.
- Add the display to internal/ui/index.html: it is a single self-contained file with inline
  CSS/JS, no build step, no external assets. Keep it that way.
- Put the totals next to the existing "loop budget left" display — that is the established home
  for budget information. Show a per-agent breakdown in the existing per-agent table (which
  already has Agent / Last status / Invocations / Validation retries columns).
- When cost is unknown, the UI must SAY it is unknown. It must never render an unknown cost as
  "$0.00" — that is a lie that would cost the user money in trust.
- The client polls every 2s. Do not break the existing behaviour where a half-typed answer in
  the answer panel survives a poll.
- Add tests to internal/ui in its existing style. Run go test ./internal/ui/... and report output.
- Do not touch any Go file outside internal/ui, and do not touch docs.`,
    { label: 'surface:ui', phase: 'Surface', schema: IMPL_SCHEMA }),

  () => agent(`${REPO_RULES}
${SPEC}

TASK: Document the feature honestly. Docs only — do not touch a single .go file.

Implemented:
${JSON.stringify([...core.filter(Boolean), wired], null, 2)}

Requirements:
- Update README.md (the budgets documentation and the constraints/limitations sections) and
  docs/architecture.md (the state machine's budget discussion, and the "Known gaps" section).
- This repo's documentation discipline is strict: it separates live-verified behaviour from
  spec-implemented-but-unverified behaviour. State plainly that token counts come from both
  real harnesses but USD cost comes ONLY from claude-code, and that a cost budget therefore
  does not constrain a cursor-only run. Add that to "Known gaps" — do not bury it.
- Say which parts of this feature are verified against real recorded output (the wrapper shapes,
  which came from this repo's own artifacts/ directory) and which are not.
- While you are in docs/architecture.md: its state-machine narrative currently documents only
  the human pause. If wait/signal edges are still missing from that narrative, do NOT fix that
  here — it is out of scope. Note it at the end of your summary instead.
- Do not overstate. No "full cost observability", no "complete accounting".`,
    { label: 'surface:docs', phase: 'Surface', schema: IMPL_SCHEMA }),
])

// ---------------------------------------------------------------------------
// Phase 6 — Verify, then repair. Three adversarial lenses, then a bounded
// repair loop gated on the build actually being green.
// ---------------------------------------------------------------------------
phase('Verify')

const LENSES = [
  {
    key: 'build',
    prompt: `Run the full verification suite from the repo root and report EXACT output:
  make test
  go vet ./...
  gofmt -l .
Set pass=false if ANY command fails or gofmt lists any file. Quote the real failure text —
do not summarise it, do not fix anything. You are a reporter, not a repairer.`,
  },
  {
    key: 'determinism',
    prompt: `Adversarially audit ONLY the changes made to internal/workflow for Temporal
determinism and replay safety. Default to reporting a problem when uncertain.
Check for: time.Now(), bare goroutines, map iteration driving a decision, any I/O,
any renamed or removed struct field (adding is safe, renaming/removing is not), any json tag
added to State or RunResult, and any place a float accumulation could differ between the
original execution and a replay. Read the actual diff (git diff) — do not reason from the
summaries you were given. Report file+line evidence for every issue.`,
  },
  {
    key: 'simplicity',
    prompt: `Review the diff (git diff) for over-engineering ONLY. You are looking for code to
delete: speculative abstraction, a config knob nobody asked for, a pricing table, an interface
with one implementation, reinvented standard library, or accounting fields that are stored but
never read by anything. The requested feature is narrow: see what a run cost, and stop a run
that costs too much. Anything beyond that is a finding. Be specific about what to cut and what
replaces it.`,
  },
]

let verdicts = await parallel(LENSES.map(l => () =>
  agent(`${REPO_RULES}\n\nTASK (${l.key} lens):\n${l.prompt}`,
    { label: `verify:${l.key}`, phase: 'Verify', schema: VERDICT_SCHEMA })
    .then(v => ({ lens: l.key, ...v }))))

phase('Repair')

let round = 0
while (round < 2) {
  const live = verdicts.filter(Boolean)
  const blockers = live.flatMap(v => (v.issues ?? [])
    .filter(i => i.severity === 'blocker' || i.severity === 'major')
    .map(i => ({ lens: v.lens, ...i })))
  const buildGreen = live.find(v => v.lens === 'build')?.pass === true

  if (buildGreen && blockers.length === 0) {
    log(`Repair round ${round}: build green, no blockers. Done.`)
    break
  }

  round++
  log(`Repair round ${round}: build ${buildGreen ? 'green' : 'RED'}, ${blockers.length} blocking issue(s)`)

  await agent(`${REPO_RULES}
${SPEC}

TASK: Fix these verified problems. Fix the cause, not the symptom.

${JSON.stringify(blockers, null, 2)}

Build/vet/gofmt report:
${JSON.stringify(live.find(v => v.lens === 'build')?.commandOutput ?? '(none)', null, 2)}

Rules:
- Do NOT weaken, skip, or delete a test to make it pass.
- Do NOT widen scope. Fix exactly what is listed.
- If a listed issue is genuinely not a defect, leave the code alone and say why in your summary.
- Re-run make test && go vet ./... && gofmt -l . before you finish, and quote the real output.`,
    { label: `repair:round-${round}`, phase: 'Repair', schema: IMPL_SCHEMA })

  // Re-check only the build lens (always — a repair can break anything) plus the
  // lenses that actually complained. Re-running a lens that already passed buys
  // nothing and costs a full agent.
  const failed = new Set(blockers.map(b => b.lens))
  const recheck = LENSES.filter(l => l.key === 'build' || failed.has(l.key))
  const passedThrough = live.filter(v => !recheck.some(l => l.key === v.lens))

  verdicts = [...passedThrough, ...(await parallel(recheck.map(l => () =>
    agent(`${REPO_RULES}\n\nTASK (${l.key} lens, re-check after repair round ${round}):\n${l.prompt}`,
      { label: `verify:${l.key}:r${round}`, phase: 'Repair', schema: VERDICT_SCHEMA })
      .then(v => ({ lens: l.key, ...v })))))]
}

const final = verdicts.filter(Boolean)
const buildGreen = final.find(v => v.lens === 'build')?.pass === true
const remaining = final.flatMap(v => (v.issues ?? []).map(i => ({ lens: v.lens, ...i })))

if (!buildGreen || remaining.some(i => i.severity === 'blocker')) {
  log('WARNING: finished with the build red or blockers outstanding — see remaining[] below.')
}

return {
  buildGreen,
  design,
  specPath: design?.specPath,
  implemented: [...core.filter(Boolean), wired, ...surfaced.filter(Boolean)],
  repairRounds: round,
  remaining,
}
