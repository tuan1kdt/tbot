// Package cursor implements harness.Harness against the real Cursor CLI
// ("cursor-agent"), invoked non-interactively via `cursor-agent -p`.
//
// It knows nothing about the agent response envelope: it hands back
// whatever the CLI printed to stdout, verbatim. Unwrapping any wrapper
// object and finding the envelope inside it is internal/extract's job;
// interpreting the envelope is the workflow's.
//
// VERIFIED LIVE (2026-08-10): the output shape was confirmed against real
// cursor-agent invocations (version 2026.07.09-a3815c0) during dogfood run
// tbot-1786294936857108000 — two coder invocations, zero validation
// retries. The observed `--output-format json` wrapper is a flat JSON
// object with no top-level "status" key (keys observed: type, subtype,
// is_error, result, session_id, request_id, usage, duration_ms,
// duration_api_ms), whose "result" field is a plain string carrying the
// agent's output — in the observed runs, free-form progress prose followed
// by the JSON envelope, which internal/extract digs out. Should a future
// cursor-agent version change this shape, the failure mode is contained
// rather than silent: Run returns raw stdout unconditionally, so a
// mismatch surfaces as an extract/ValidateOutput failure the workflow's
// re-prompt loop reports.
package cursor

import (
	"context"

	"github.com/tuanla/tbot/internal/harness"
)

// defaultBinary is resolved from PATH when New is given an empty binary.
const defaultBinary = "cursor-agent"

// Harness invokes the real cursor-agent CLI headlessly.
type Harness struct {
	binary string
}

// New returns a cursor harness that invokes binary. An empty binary means
// "cursor-agent" resolved from PATH.
func New(binary string) *Harness {
	if binary == "" {
		binary = defaultBinary
	}
	return &Harness{binary: binary}
}

// Name returns "cursor", the config `harness` value this implementation
// serves.
func (h *Harness) Name() string { return "cursor" }

// Run invokes:
//
//	cursor-agent -p --output-format json --trust --force [--model <model>] [--resume <session-id>] <prompt>
//
// in req.Workdir and returns the captured stdout verbatim.
//
// When req.Model is non-empty it inserts `--model <model>` — the value the
// agent's config chose (config.Agent.Model), passed through verbatim
// (cursor-agent's own vocabulary: "gpt-5", "sonnet-4-thinking", ...). Empty
// leaves the flag off, so the argv is byte-for-byte the live-verified one and
// cursor-agent picks its own default.
//
// When req.SessionID is non-empty it inserts `--resume <session-id>`
// before the positional prompt, continuing that existing session.
// UNVERIFIED LIVE: the resume path has not yet been exercised by a
// dogfood run (the wrapper's session_id field itself IS live-verified —
// see this package's doc comment).
//
// Note the prompt is a positional argument, not the value of -p: unlike
// `claude -p <prompt>`, cursor-agent's -p/--print is a boolean flag meaning
// "print responses to console (for scripts or non-interactive use)". Passing
// the prompt as -p's value here would silently send cursor-agent an empty
// prompt.
//
// cursor stays on --output-format json ON PURPOSE, even though the
// claude-code adapter was moved to stream-json. cursor-agent advertises
// both --output-format stream-json and --stream-partial-output, but that
// stream's shape has NOT been probed, while the flat json wrapper here IS
// verified live (2026-08-10 dogfood, see the package doc). Trading a
// verified output shape for an unprobed one to gain a nicer UI is a bad
// deal; whoever probes it can flip the one word below.
//
// req.Stream is plumbed through regardless, so the flip really is a
// one-word argv change. Until then cursor's stream sink receives the
// single JSON blob the CLI prints at exit — one late line, which the UI
// tail panel renders as such rather than showing nothing at all.
//
// --trust and --force are deliberate, together running the CLI fully
// autonomous with no interactive approval: --trust "trust[s] the current
// workspace without prompting" and --force "force[s] allow commands unless
// explicitly denied". There is no human at a keyboard in a Temporal-driven
// headless run to answer an approval prompt, so without these flags every
// invocation would hang forever waiting for one. Together they mean the
// agent can read, write, and delete files and run arbitrary shell commands
// inside req.Workdir with no per-action confirmation — acceptable here only
// because req.Workdir is always a disposable per-agent git worktree (see
// internal/activities/worktree.go), never a shared checkout or anything
// outside it.
func (h *Harness) Run(ctx context.Context, req harness.RunRequest) (string, error) {
	args := []string{
		"-p",
		"--output-format", "json",
		"--trust",
		"--force",
	}
	if req.Model != "" {
		args = append(args, "--model", req.Model)
	}
	if req.SessionID != "" {
		args = append(args, "--resume", req.SessionID)
	}
	args = append(args, req.Prompt)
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
