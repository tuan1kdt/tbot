# tbot roadmap

This document records the project's mission, the design decisions that shape
it, and the milestone sequence toward it. It assumes you've read
[architecture.md](architecture.md) — current state claims here defer to that
document, and this one inherits its discipline: a milestone is not done until
its exit criteria are **live-verified**, not merely spec-implemented. Decisions
below were made 2026-08-11; revisit them deliberately, not by drift.

## Mission

> tbot becomes an orchestration engine where any coding request — against any
> repo — is assessed by a **planner agent** that generates a pipeline sized to
> the task (a `Config` JSON that flows through the existing validation
> pipeline), where each agent in that pipeline runs on the harness and model
> best suited to its role, and where cost and time are measured in enough
> detail that each pipeline is cheaper and faster than the last.

The four goals behind this, and where they stand today:

| Goal | Current state |
| --- | --- |
| Dynamic pipeline sized to task difficulty | **Missing.** Configs are hand-written static JSON. Fan-out edges exist (see architecture.md "Fan-out and join edges") but nothing chooses a pipeline shape per request. |
| Per-agent harness selection | **Largely done.** Each agent picks `harness` and optionally `model` in config. Remaining: `codex` is a stub; session resume and fan-out are unverified live. |
| Domain-agnostic, reusable across projects | **Partial.** Prompt templates are external files, but response schemas resolve by base name against schemas embedded in the binary, and the shipped examples hard-code their domain into prompts. |
| Monitoring to optimize time and cost | **Partial.** Cost accounting (`CostUSD`/`CostKnown`, `budgets.cost_max_usd`) and the embedded web UI exist. No tokens, no per-agent durations, no cross-run comparison. |

## Design decisions

Three decisions shape everything below.

- **Dynamic = a planner agent that generates config.** A meta-agent receives
  the request, assesses difficulty, and emits a full `Config` JSON — agents,
  edges, budgets — which then goes through the **unchanged** `config.Load` /
  `Validate()` path and runs on the **unchanged** engine. This was chosen over
  (a) a fixed template library alone (a stepping stone, kept as M3) and over
  (b) agents deciding the next step at runtime (rejected: it breaks the
  declarative state-machine model, Temporal determinism guarantees, and cost
  predictability). The engine cannot tell a generated config from a
  hand-written one — `Config` is already a plain JSON-serializable workflow
  input — so the engine does not change; a layer is added in front of it.
- **"Many projects" means coding, across arbitrary repos.** Pipelines stay
  coding-agent pipelines, but must point at any git repo without editing
  prompts or schemas. The git/worktree assumption in the architecture stays.
  Non-coding domains (docs, research) are a non-goal for now.
- **Monitoring lands in the embedded tbot UI.** Per-agent breakdowns in run
  detail, cross-run comparison in the run list. `State`/`RunResult` carry the
  underlying numbers (so the Temporal `GetState` query stays sufficient
  without the UI). OTel/Prometheus export is deferred until tbot runs as a
  long-lived shared service.

## The sequencing constraint worth knowing

`ValidateOutput` resolves an agent's `response_schema` **by base name against
schemas embedded in the binary** — adding a role means adding a file *and*
registering it in `schemas/embed.go`, then recompiling. That is a hard blocker
for the planner: a planner inventing a new role cannot register a schema in a
compiled binary. So loading response schemas from files (M2) is not just
abstraction hygiene — it is a **prerequisite** of dynamic pipelines (M4), and
sits before them in the sequence.

## Milestones

### M1 — Full measurement

Nothing downstream can claim "cheaper" or "faster" without a baseline, and
these numbers are the data the planner will eventually size pipelines with.

- Extend the existing cost accounting with **tokens in/out** and **duration
  per invocation**, recorded per agent in `State` and `RunResult`. claude-code
  already returns `usage` in its result line, so extraction is a natural
  extension of `internal/extract`; harnesses that report nothing follow the
  existing `CostKnown` pattern (absent, never zero-and-wrong).
- UI run detail: per-agent breakdown table — cost, tokens, duration,
  validation-retry count.
- UI run list: total cost and total duration columns, for eyeballing across
  runs.

**Done when:** two different-sized pipelines run against the same request, and
the numbers show which one cost more and at which agent — live, not mocked.

### M2 — Decouple from the binary and the domain *(prerequisite of M4)*

- Load `response_schema` from a file next to the config (keeping base-name
  lookup against embedded schemas working for existing configs). Note the
  worker/starter shared-filesystem rule already governs `prompt_template`;
  file-based schemas simply join it.
- **Project profile**: separate "what the pipeline says" from "which repo it
  runs on" — variables (repo path, language, test command, conventions)
  injected into prompt templates instead of hard-coded in them, alongside the
  existing `PromptParams` mechanism.
- Rework the shipped examples into a generic role library (coder / tester /
  reviewer / architect) that works on an arbitrary repo.

**Done when:** one config, pointed at two different repos, runs both without
editing any prompt or schema.

### M3 — S/M/L template library (planner v0)

Immediate value before the full planner exists, and the vocabulary the planner
will later generalize from.

- Three standard pipelines: **S** (single coder, no loop), **M** (coder→tester
  critic loop — today's `critic-loop.json`), **L** (architect → fan-out coders
  → reviewer join, using the fan-out edges that already exist).
- A cheap classification step (a small agent or a heuristic in the starter)
  picks the template and fills in the project profile and budgets.

**Done when:** an easy request and a hard request, submitted the same way,
select S and L respectively — and M1's numbers show the easy request did not
pay the heavyweight pipeline's cost. This milestone is also where **fan-out
gets live-verified** (currently UNVERIFIED LIVE, see architecture.md).

### M4 — Planner v1: generated configs

- A planner agent takes the request plus project profile and emits a complete
  `Config` — agents, edges, budgets, **including `cost_max_usd`** as the
  safety brake on machine-generated pipelines.
- Generated configs go through the existing `config.Validate()`; failures feed
  back to the planner through the existing validation-retry mechanism.
- Runs as a starter-side step first (simplest); promotion to a child workflow
  is a later decision, not a prerequisite.

**Done when:** the planner produces a valid pipeline that is *not* one of the
three templates and it runs end to end, live.

### M5 — The optimization loop, and harness completion

- Comparison views in the UI: for the same class of task, which pipeline
  shape / model / harness gives the best cost-per-success — feeding adjusted
  planner defaults.
- Implement the **codex adapter** (currently a stub), giving the planner three
  real harnesses to choose from by price and role fit.
- Pay down the live-verification debt: session resume (claude-code and
  cursor), the heartbeat status-line path.

**Done when:** a planner default has been changed because measured numbers
said so, and the change is documented with the numbers.

## Why this order

M1 first because every later "optimized" claim needs a baseline. M2 before
M3/M4 because schema-in-binary blocks the planner. M3 before M4 because the
template library is useful on its own and is the planner's training
vocabulary — and if M4 slips, M3 already delivers a system that scales with
task difficulty.

## Non-goals (for now)

Deferred deliberately, not rejected forever:

- **Runtime-dynamic edges** — agents choosing the next step mid-run. Would
  require re-architecting the deterministic interpreter; the planner-in-front
  approach gets the flexibility without the cost.
- **Non-coding domains** — anything that would force abstracting away the
  git/worktree assumption.
- **OTel/Prometheus export** — until tbot is a long-lived shared service.
- **Multi-worker deployments** — the session-files-on-worker-disk constraint
  (architecture.md "Known gaps") stands; nothing in this roadmap tightens it
  further, but nothing relaxes it either.
