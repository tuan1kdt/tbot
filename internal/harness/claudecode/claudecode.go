// Package claudecode implements harness.Harness against the real Claude
// Code CLI ("claude"), invoked non-interactively via `claude -p`.
//
// It knows nothing about the agent response envelope: it hands back
// whatever the CLI printed to stdout, verbatim. Unwrapping the wrapper
// object's "result" field and finding the envelope inside it is
// internal/extract's job; interpreting the envelope is the workflow's.
package claudecode

import (
	"context"

	"github.com/tuanla/tbot/internal/harness"
)

// defaultBinary is resolved from PATH when New is given an empty binary.
const defaultBinary = "claude"

// Harness invokes the real claude CLI headlessly.
type Harness struct {
	binary string
}

// New returns a claude-code harness that invokes binary. An empty binary
// means "claude" resolved from PATH.
func New(binary string) *Harness {
	if binary == "" {
		binary = defaultBinary
	}
	return &Harness{binary: binary}
}

// Name returns "claude-code", the config `harness` value this
// implementation serves.
func (h *Harness) Name() string { return "claude-code" }

// Run invokes:
//
//	claude -p <prompt> --output-format stream-json --verbose --dangerously-skip-permissions
//
// in req.Workdir and returns the captured stdout verbatim.
//
// Streaming is UNCONDITIONAL — it is not gated on req.Stream being set.
// One argv means one output shape, so the raw artifact file,
// internal/extract and every test see the same bytes whether or not a UI
// happens to be watching. A conditional argv would make the "nobody is
// looking" path the untested one.
//
// --verbose is mandatory, not cosmetic: the CLI rejects the combination of
// -p (print/non-interactive) and --output-format stream-json without it.
//
// VERIFIED LIVE (2026-08-11): with these flags stdout is NDJSON — one
// self-contained JSON object per line — in the order
//
//	{"type":"system","subtype":"hook_started",...}
//	{"type":"system","subtype":"hook_response",...}
//	{"type":"system","subtype":"init","cwd":...,"tools":[...]}
//	{"type":"assistant","message":{"content":[...]}}
//	{"type":"rate_limit_event",...}
//	{"type":"system","subtype":"post_turn_summary",...}
//	{"type":"result","subtype":"success","result":"...","session_id":"...","total_cost_usd":0.179399,...}
//
// The FINAL line (type=="result") has exactly the same shape as the single
// object the old --output-format json printed: a string "result", a
// "session_id", a "total_cost_usd".
//
// This is why internal/extract must select the LAST type=="result" line
// rather than the first JSON object it can find: the FIRST line
// (system/hook_started) has no "status", no string "result" and no
// "total_cost_usd", so a first-object scan would hard-error on envelope
// extraction and — worse, because it fails silently — report cost as
// unknown, disabling cost accounting and budgets.cost_max_usd.
//
// When req.Model is non-empty it appends `--model <model>` — the value the
// agent's config chose (config.Agent.Model), passed through verbatim, alias
// ("sonnet") or full name alike. Empty leaves the flag off entirely, so the
// argv is byte-for-byte the one every run used before per-agent models
// existed and the CLI picks its own default.
//
// When req.SessionID is non-empty it appends `--resume <session-id>`,
// continuing that existing CLI session instead of starting a new one.
// UNVERIFIED LIVE: the resume path is spec-implemented from the claude CLI
// docs but has not yet been exercised by a dogfood run (the wrapper's
// session_id field itself IS live-verified — see claudecode_test.go's
// realWrapperFixture).
//
// --dangerously-skip-permissions is deliberate: it runs the CLI fully
// autonomously, with none of the interactive "allow this edit / allow this
// command" prompts Claude Code normally shows. There is no human at a
// keyboard in a Temporal-driven headless run to answer those prompts, so
// without this flag every invocation would hang forever waiting for
// approval. The flag means the agent can read, write, and delete files and
// run arbitrary shell commands inside req.Workdir with no per-action
// confirmation — acceptable here only because req.Workdir is always a
// disposable per-agent git worktree (see internal/activities/worktree.go),
// never a shared checkout or anything outside it.
func (h *Harness) Run(ctx context.Context, req harness.RunRequest) (string, error) {
	args := []string{
		"-p", req.Prompt,
		"--output-format", "stream-json",
		"--verbose",
		"--dangerously-skip-permissions",
	}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.SessionID != "" {
		args = append(args, "--resume", req.SessionID)
	}
	spec := harness.ProcessSpec{
		Name:    h.binary,
		Args:    args,
		Dir:     req.Workdir,
		Env:     req.Env,
		Timeout: req.Timeout,
		Stream:  req.Stream,
	}
	return harness.RunProcess(ctx, spec)
}
