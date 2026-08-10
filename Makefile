WORKFLOW_ID ?=
ANSWER ?=
NAME ?=
MOCK_SCRIPT ?= examples/critic-loop.mock.json
UI_ADDR ?=

.PHONY: dev-server worker worker-mock run-example signal test clean-worktrees

dev-server:
	mkdir -p .temporal
	temporal server start-dev --db-filename .temporal/dev.db

worker:
	$(if $(UI_ADDR),TBOT_UI_ADDR=$(UI_ADDR)) go run ./cmd/worker

worker-mock:
	TBOT_MOCK_SCRIPT=$(MOCK_SCRIPT) $(if $(UI_ADDR),TBOT_UI_ADDR=$(UI_ADDR)) go run ./cmd/worker

run-example:
	go run ./cmd/starter -config examples/critic-loop.json -task "Implement a FizzBuzz CLI and make the tests pass"

signal:
	go run ./cmd/signal -w $(WORKFLOW_ID) $(if $(NAME),-name "$(NAME)",) -answer "$(ANSWER)"

test:
	go test ./...

clean-worktrees:
	git worktree prune
	rm -rf .tbot/worktrees
