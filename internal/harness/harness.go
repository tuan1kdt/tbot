// Package harness defines the abstraction tbot uses to invoke an AI coding
// agent CLI (Claude Code, Cursor, ...) and get back its raw output.
package harness

import (
	"context"
	"io"
	"time"
)

// RunRequest is one invocation of a harness.
type RunRequest struct {
	// Prompt is the fully rendered prompt text.
	Prompt string
	// Workdir is the directory the harness process runs in. Empty means the
	// worker's current directory.
	Workdir string
	// Env holds extra "KEY=value" entries for the harness process.
	Env []string
	// Timeout bounds a single invocation. Zero means no harness-imposed
	// limit (the caller's context still applies).
	Timeout time.Duration
	// AgentName is the config key of the agent being run ("coder", "tester").
	AgentName string
	// Invocation is the 0-based index of this agent's invocation within the
	// run. It is assigned by the workflow, never derived by the harness, so
	// that an activity retry replays the same scripted step deterministically.
	Invocation int
	// Model, when non-empty, is the model the agent's config selected
	// (config.Agent.Model). Adapters that expose a model flag pass it
	// through verbatim; adapters with no model concept (mock, the codex
	// stub) ignore it, exactly as they ignore an empty value.
	Model string
	// SessionID, when non-empty, asks the harness to resume that CLI
	// session instead of starting a new one. Harnesses without session
	// support ignore it. It comes from a previous invocation's output
	// (see extract.SessionID); the workflow threads it through, so a
	// given agent converses in one session for the whole run.
	SessionID string
	// Stream, when non-nil, receives the harness process's stdout
	// incrementally, as the child produces it — *in addition* to the full
	// string Run returns. It exists so a caller can watch a long-running
	// agent instead of waiting the whole invocation (up to the activity's
	// 30m StartToCloseTimeout) for one buffered blob.
	//
	// It is purely observational: a nil Stream changes nothing about what
	// Run returns, and neither does a Stream whose Write fails (see
	// nonFatalWriter in executil.go). Nothing downstream — the raw
	// artifact file, internal/extract, the workflow — may depend on
	// whether anyone was watching.
	//
	// io.Writer rather than a channel or a callback because it is stdlib,
	// because *os.File and *bytes.Buffer already satisfy it (the activity
	// writes a file, tests write a buffer), and because io.MultiWriter is
	// the entire fan-out implementation.
	//
	// A non-serializable interface field is safe here: RunRequest is
	// built only inside the RunAgent activity
	// (internal/activities/run_agent.go) and never crosses a Temporal
	// payload boundary — only RunAgentInput/RunAgentOutput are encoded.
	Stream io.Writer
}

// Harness runs one agent invocation and returns the raw stdout it produced.
type Harness interface {
	// Name is the config `harness` value this implementation serves.
	Name() string
	// Run invokes the agent and returns raw stdout verbatim. Interpreting
	// that output is the caller's job. A non-zero exit, a start failure, or
	// a timeout is returned as an error.
	Run(ctx context.Context, req RunRequest) (string, error)
}
