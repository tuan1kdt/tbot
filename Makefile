WORKFLOW_ID ?=
ANSWER ?=
NAME ?=
MOCK_SCRIPT ?= examples/critic-loop.mock.json
UI_ADDR ?=

.PHONY: dev-server worker worker-mock run-example run-ui-rework run-ui-polish signal test clean-worktrees ui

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

signal:
	go run ./cmd/signal -w $(WORKFLOW_ID) $(if $(NAME),-name "$(NAME)",) -answer "$(ANSWER)"

test:
	go test ./...

ui:
	cd internal/ui/web && npm ci && npm run build

clean-worktrees:
	git worktree prune
	rm -rf .tbot/worktrees
