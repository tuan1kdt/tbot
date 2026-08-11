WORKFLOW_ID ?=
ANSWER ?=
NAME ?=
MOCK_SCRIPT ?= examples/critic-loop.mock.json
UI_ADDR ?=

.PHONY: dev-server worker worker-mock run-example run-ui-rework run-ui-polish run-cursor-stream signal test clean-worktrees ui

dev-server:
	mkdir -p .temporal
	temporal server start-dev --db-filename .temporal/dev.db

worker:
	$(if $(UI_ADDR),TBOT_UI_ADDR=$(UI_ADDR)) go run ./cmd/worker

worker-mock:
	TBOT_MOCK_SCRIPT=$(MOCK_SCRIPT) $(if $(UI_ADDR),TBOT_UI_ADDR=$(UI_ADDR)) go run ./cmd/worker

run-example:
	go run ./cmd/starter -config examples/critic-loop.json -task "Implement a FizzBuzz CLI and make the tests pass"

# The UI-rework dogfood run: cursor agents rebuild internal/ui per the
# committed design + brief. Needs `make worker` (real harnesses, cursor-agent
# on PATH) and the design/brief files committed — worktree branches only see
# committed state.
run-ui-rework:
	go run ./cmd/starter -config examples/ui-rework/workflow.json -repo $(CURDIR) -task "Rework tbot's embedded web UI following docs/design/ui/IMPLEMENTATION.md exactly: replace internal/ui/index.html with a React 19 + TypeScript + Vite app under internal/ui/web/ (committed dist/, embedded via go:embed), keeping the Go JSON API and its casing unchanged and preserving every hard invariant in the brief."

# Design-parity pass over the shipped React UI: cursor coder, claude-code
# tester. Contract: docs/design/ui/PARITY.md (must be committed first).
run-ui-polish:
	go run ./cmd/starter -config examples/ui-polish/workflow.json -repo $(CURDIR) -task "Close the design-parity gaps in tbot's React UI following docs/design/ui/PARITY.md exactly: implement every MUST item (P1-P10), implement or explicitly skip each MAY item (A1-A3) within its additive-only constraints, keep every hard invariant from docs/design/ui/IMPLEMENTATION.md, and commit the rebuilt internal/ui/web/dist."

# Make the cursor harness stream its output — probe-gated: the cursor coder
# probes the real cursor-agent stream shape (a nested cursor-agent call) and
# only flips the argv if the evidence supports it; a 3-wide reviewer fan-out
# (evidence / semantics / docs) joins into a claude-code tester. Contract:
# docs/design/cursor-stream/BRIEF.md (must be committed first). NOTE: this is
# also the first live exercise of fan-out edges, which are spec-implemented
# but UNVERIFIED LIVE — see docs/architecture.md "Fan-out and join edges".
run-cursor-stream:
	go run ./cmd/starter -config examples/cursor-stream/workflow.json -repo $(CURDIR) -task "Make tbot's cursor harness stream its output following docs/design/cursor-stream/BRIEF.md exactly: probe the real cursor-agent stream-json shape and commit the transcript (S1), decide from that evidence whether flipping is safe (S2) — a well-argued 'do not flip' is a valid outcome — then implement every applicable MUST item (S3-S8), implement or explicitly skip each MAY item (M1-M3), and change no config field, env var, or internal/workflow code."

signal:
	go run ./cmd/signal -w $(WORKFLOW_ID) $(if $(NAME),-name "$(NAME)",) -answer "$(ANSWER)"

test:
	go test ./...

ui:
	cd internal/ui/web && npm ci && npm run build

clean-worktrees:
	git worktree prune
	rm -rf .tbot/worktrees
