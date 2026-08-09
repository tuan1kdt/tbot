# tbot

Config-driven multi-agent orchestration engine on Temporal (Go).

tbot interprets a declarative JSON workflow config — agents with roles, typed
response schemas, state-machine edges, iteration budgets, human-in-the-loop
signals — and coordinates AI coding agents (Claude Code, Cursor) as a durable
Temporal workflow that survives crashes and resumes exactly where it left off.

Quickstart coming with the end-to-end example (see Makefile targets:
`dev-server`, `worker`, `run-example`, `test`).
