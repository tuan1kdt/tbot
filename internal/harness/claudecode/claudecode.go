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
//	claude -p <prompt> --output-format json --dangerously-skip-permissions
//
// in req.Workdir and returns the captured stdout verbatim.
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
		"--output-format", "json",
		"--dangerously-skip-permissions",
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
	}
	return harness.RunProcess(ctx, spec)
}
