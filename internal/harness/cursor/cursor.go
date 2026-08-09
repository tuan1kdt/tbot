// Package cursor implements harness.Harness against the real Cursor CLI
// ("cursor-agent"), invoked non-interactively via `cursor-agent -p`.
//
// It knows nothing about the agent response envelope: it hands back
// whatever the CLI printed to stdout, verbatim. Unwrapping any wrapper
// object and finding the envelope inside it is internal/extract's job;
// interpreting the envelope is the workflow's.
//
// UNVERIFIED FIXTURE WARNING: unlike the claude-code adapter, this one was
// built without a live probe of cursor-agent's real output shape. The
// installed cursor-agent CLI is not authenticated on the build machine
// ("Authentication required. Please run 'agent login' first, or set
// CURSOR_API_KEY environment variable."), and obtaining credentials to
// unblock the probe was out of scope. The flags below (-p/--print,
// --output-format, --trust, -f/--force, and the prompt being positional)
// are confirmed from `cursor-agent --help`, not from an observed run. If the
// real --output-format json shape differs from what this package's tests
// assume, that surfaces as an extract/ValidateOutput failure the workflow's
// re-prompt loop reports — not as silent corruption, since Run returns raw
// stdout unconditionally either way.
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
//	cursor-agent -p --output-format json --trust --force <prompt>
//
// in req.Workdir and returns the captured stdout verbatim.
//
// Note the prompt is a positional argument, not the value of -p: unlike
// `claude -p <prompt>`, cursor-agent's -p/--print is a boolean flag meaning
// "print responses to console (for scripts or non-interactive use)". Passing
// the prompt as -p's value here would silently send cursor-agent an empty
// prompt.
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
	spec := harness.ProcessSpec{
		Name: h.binary,
		Args: []string{
			"-p",
			"--output-format", "json",
			"--trust",
			"--force",
			req.Prompt,
		},
		Dir:     req.Workdir,
		Env:     req.Env,
		Timeout: req.Timeout,
	}
	return harness.RunProcess(ctx, spec)
}
