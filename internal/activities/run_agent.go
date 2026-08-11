package activities

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	"go.temporal.io/sdk/activity"

	"github.com/tuanla/tbot/internal/extract"
	"github.com/tuanla/tbot/internal/harness"
)

// heartbeatInterval is how often RunAgent records a heartbeat while its
// harness runs. The workflow pairs this with a 1m HeartbeatTimeout, so a
// wedged worker is detected well before Temporal's activity timeout would
// otherwise fire.
//
// It stays at 30s even though Temporal throttles heartbeats to ~80% of the
// HeartbeatTimeout (~48s) and therefore drops most of these on the floor:
// over-ticking costs nothing locally, and it means whichever heartbeat DOES
// get through carries a digest at most 30s stale rather than one sampled a
// full interval ago.
//
// A var, not a const, solely so tests can shorten it (see export_test.go).
// Nothing at runtime writes it.
var heartbeatInterval = 30 * time.Second

// PromptParams are the values an agent's prompt template can reference.
type PromptParams struct {
	Task            string
	Feedback        string
	ValidationError string
	HumanAnswer     string
	SignalPayload   string

	// Branches carries one entry per branch of the fan-out that led to this
	// agent, in the CONFIG-DECLARED order of that edge's fanout list — never
	// completion order. Empty on every non-join turn, and on every turn of
	// every config that uses no fan-out.
	//
	// The same content is also folded into Feedback, deliberately: a template
	// written before this field existed still receives it, and a follow-up
	// turn (which skips the template entirely — see followupMessage) still
	// carries the branches into the resumed session.
	Branches []BranchResult
}

// RunAgentInput is the input to the RunAgent activity.
type RunAgentInput struct {
	RunID          string
	AgentName      string
	Invocation     int    // 0-based, assigned by the workflow
	Harness        string // config `harness` value
	Model          string // config `model` value; "" = the CLI's own default
	PromptTemplate string // absolute path
	Workdir        string // "" = worker's cwd
	Params         PromptParams
	// SessionID, when non-empty, marks this a follow-up turn: RunAgent
	// skips the prompt template entirely, builds a short hardcoded
	// follow-up message from Params (see followupMessage), and asks the
	// harness to resume this CLI session.
	SessionID string
}

// RunAgentOutput is the result of the RunAgent activity.
type RunAgentOutput struct {
	RawPath string // absolute path to the raw output file
	// SessionID is the top-level "session_id" in the harness's raw output,
	// "" when the harness reports none. The workflow stores it per agent
	// and threads it back in as RunAgentInput.SessionID on that agent's
	// next invocation, so the agent converses in one session per run.
	SessionID string
	// CostUSD is the USD cost the harness reported for this invocation on its
	// output wrapper, and CostKnown whether it reported one at all. Only
	// claude-code does; cursor, codex and mock report nothing, and so does a
	// history recorded before these fields existed (they decode as 0/false).
	// An absent cost is never a real $0 — see internal/extract.CostUSD.
	CostUSD   float64
	CostKnown bool
}

// RunAgent renders in.PromptTemplate with in.Params, invokes the named
// harness, and writes its raw stdout verbatim to
// "<ArtifactsDir>/<RunID>/<AgentName>-<Invocation>.raw.json". It returns
// that file's absolute path.
//
// While the harness runs it also tees the harness's stdout, as it arrives,
// into "<ArtifactsDir>/<RunID>/<AgentName>-<Invocation>.stream.jsonl" and
// digests the newest line into the activity heartbeat's details (see
// streamTap and AgentHeartbeat). That is what lets the UI show a live agent
// instead of nothing at all for up to the 30m StartToCloseTimeout.
//
// A harness error (unknown harness, template failure, or the harness
// itself failing) is returned as an activity error, so Temporal's retry
// policy handles it. The raw file is written only once the harness
// succeeds. A stream-sink failure is NOT such an error — see openStream.
func (a *Activities) RunAgent(ctx context.Context, in RunAgentInput) (RunAgentOutput, error) {
	h, err := a.Harnesses.Get(in.Harness)
	if err != nil {
		return RunAgentOutput{}, fmt.Errorf("activities: RunAgent: %w", err)
	}

	var prompt string
	if in.SessionID != "" {
		prompt = followupMessage(in.Params)
	} else {
		var renderErr error
		prompt, renderErr = renderPrompt(in.PromptTemplate, in.Params)
		if renderErr != nil {
			return RunAgentOutput{}, fmt.Errorf("activities: RunAgent: %w", renderErr)
		}
	}

	req := harness.RunRequest{
		Prompt:     prompt,
		Workdir:    in.Workdir,
		Model:      in.Model,
		AgentName:  in.AgentName,
		Invocation: in.Invocation,
		SessionID:  in.SessionID,
	}
	if deadline, ok := ctx.Deadline(); ok {
		req.Timeout = time.Until(deadline)
	}

	// time.Now is legal here: Temporal's determinism rules bind
	// internal/workflow, not activities, which are ordinary Go code whose
	// result — not whose execution — is recorded in history.
	start := time.Now()

	tap, streamErr := a.openStream(in.RunID, in.AgentName, in.Invocation)
	if streamErr != nil {
		// Deliberately not fatal: see openStream. The run continues with no
		// sink, which is exactly how it behaved before live output existed.
		activity.GetLogger(ctx).Warn("RunAgent: live output unavailable, continuing without it",
			"agent", in.AgentName, "invocation", in.Invocation, "error", streamErr)
	} else {
		defer tap.Close() // belt-and-braces: releases the fd on any early return
		req.Stream = tap  // only when non-nil — a nil *streamTap in an io.Writer is not a nil Writer
	}

	stopHeartbeat := startHeartbeat(ctx, tap, start)
	raw, err := h.Run(ctx, req)
	stopHeartbeat()
	// Close now rather than at return: the file's final size is what tells a
	// tailing UI the output is complete. The sync.Once makes the deferred
	// close above a no-op.
	if tap != nil {
		_ = tap.Close()
	}
	if err != nil {
		return RunAgentOutput{}, fmt.Errorf("activities: RunAgent: harness %q: %w", in.Harness, err)
	}

	// extract.ResultLine, not raw: on a stream, raw is the whole event
	// transcript and the .stream.jsonl sink beside this file already holds it
	// byte-for-byte. Storing the selected result line keeps the transcript on
	// disk exactly once and keeps ValidateOutput's os.ReadFile small — the
	// alternative scales an agent-controlled number of megabytes by two on
	// disk and re-reads it whole in the next activity. A truncated stream has
	// no result line and is written unchanged.
	rawPath, err := a.writeRaw(in.RunID, in.AgentName, in.Invocation, extract.ResultLine(raw))
	if err != nil {
		return RunAgentOutput{}, fmt.Errorf("activities: RunAgent: %w", err)
	}
	// Both extractors are total functions over arbitrary bytes: unreadable
	// telemetry yields the zero value, never an error. That is deliberate — an
	// activity error here would trip the retry policy and re-invoke the paid
	// CLI over a malformed wrapper the harness already got paid for.
	cost, costKnown := extract.CostUSD(raw)
	return RunAgentOutput{RawPath: rawPath, SessionID: extract.SessionID(raw), CostUSD: cost, CostKnown: costKnown}, nil
}

// renderPrompt reads and parses the template at path and executes it with
// params. Option("missingkey=error") ensures a template typo (a reference
// to a field PromptParams doesn't have) fails loudly instead of silently
// rendering "<no value>".
func renderPrompt(path string, params PromptParams) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read prompt template %s: %w", path, err)
	}

	tmpl, err := template.New(filepath.Base(path)).Option("missingkey=error").Parse(string(raw))
	if err != nil {
		return "", fmt.Errorf("parse prompt template %s: %w", path, err)
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, params); err != nil {
		return "", fmt.Errorf("render prompt template %s: %w", path, err)
	}
	return buf.String(), nil
}

// followupMessage builds the hardcoded message a follow-up turn sends into
// an existing session instead of re-rendering the prompt template. The
// task is deliberately not repeated — the session already has it.
//
// Order matters: a validation retry keeps the turn's original
// Feedback/HumanAnswer in params and only adds ValidationError, so the
// error must win; HumanAnswer similarly outranks the stale Feedback it may
// accompany. Feedback and SignalPayload can genuinely co-occur (a signal
// edge threads both) and are combined.
func followupMessage(p PromptParams) string {
	if p.ValidationError != "" {
		return fmt.Sprintf("Your last response was not a valid agent envelope. Errors: %s. Respond again with only the corrected JSON envelope.", p.ValidationError)
	}
	if p.HumanAnswer != "" {
		return fmt.Sprintf("You previously responded with NEED_INFO. Here is the human's answer:\n\n%s\n\nContinue the task and finish with the same JSON envelope format as before.", p.HumanAnswer)
	}
	var b strings.Builder
	if p.Feedback != "" {
		fmt.Fprintf(&b, "Feedback on your work:\n\n%s\n\n", p.Feedback)
	}
	if p.SignalPayload != "" {
		fmt.Fprintf(&b, "An external signal arrived with this payload:\n\n%s\n\n", p.SignalPayload)
	}
	if b.Len() == 0 {
		// All params empty — reachable via an edge whose envelope carried an
		// empty message. "Address it" would have no antecedent.
		return "Continue the task and finish with the same JSON envelope format as before."
	}
	b.WriteString("Address it and finish with the same JSON envelope format as before.")
	return b.String()
}

// startHeartbeat starts a goroutine that calls activity.RecordHeartbeat
// every heartbeatInterval until the returned stop func is called (or ctx is
// done, whichever comes first). start is when the harness invocation began,
// used only to report elapsed time.
//
// When tap is non-nil each heartbeat carries a tap.Status snapshot as its
// details, which is what the UI reads back out of
// DescribeWorkflowExecution. When it is nil (the sink failed to open) this
// degrades to the bare heartbeat it has always sent — liveness still works,
// only the status line is missing.
//
// stop DOES NOT JOIN the goroutine, and must not. activity.RecordHeartbeat
// can block: the SDK only batches while its throttle timer is live,
// otherwise it issues a RecordActivityTaskHeartbeat RPC under a context
// bounded by the heartbeat throttle interval — 0.8 * HeartbeatTimeout, so
// ~48s here (go.temporal.io/sdk internal_task_handlers.go, temporalInvoker
// .Heartbeat/.internalHeartBeat). Waiting for the goroutine would let a slow
// or partitioned frontend delay RunAgent's return by that long AFTER the
// paid CLI invocation already finished, and delay a worker's graceful drain
// with it.
//
// Nothing needs the join. Closing done stops further ticks; a tick already
// in flight can only call tap.Status, which takes the tap's mutex for a
// few-word copy and touches no file descriptor, so it cannot race
// tap.Close. (The tap's only WRITER is os/exec's stdout copier, which
// cmd.Wait joins inside harness.RunProcess before h.Run returns.) A
// heartbeat that lands just after the activity returned is a failed RPC the
// SDK swallows, which is exactly how this behaved before the tap existed.
func startHeartbeat(ctx context.Context, tap *streamTap, start time.Time) (stop func()) {
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(heartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if tap != nil {
					activity.RecordHeartbeat(ctx, tap.Status(time.Since(start)))
				} else {
					activity.RecordHeartbeat(ctx)
				}
			}
		}
	}()
	return func() { close(done) }
}

// openStream creates the run's artifacts directory and opens this
// invocation's live-output sink,
// "<ArtifactsDir>/<runID>/<agentName>-<invocation>.stream.jsonl".
//
// O_TRUNC, not O_APPEND, and that is the answer to activity retries.
// Temporal's RetryPolicy (MaximumAttempts: 3) re-runs this activity with
// the same RunID, agent and invocation, so a retry lands on the same
// filename. Appending would splice two attempts' NDJSON into one file: two
// result lines, a UI tail ending on the DEAD attempt's output, and a
// transcript that no longer matches the .raw.json written beside it (which
// writeRaw overwrites wholesale). Truncating keeps that pair consistent.
// Consequence for readers: this file can SHRINK, so a tail poller must
// handle its total size going backwards.
//
// A partial stream file left behind by a failed attempt is kept on purpose
// — it is exactly what a human debugging that failure wants to read.
//
// The error is returned, but every caller must treat it as non-fatal: live
// output is observability bolted onto a paid CLI invocation, and failing
// the activity over it would trip the RetryPolicy and re-invoke — re-pay
// for — the agent.
func (a *Activities) openStream(runID, agentName string, invocation int) (*streamTap, error) {
	dir := filepath.Join(a.ArtifactsDir, runID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create artifacts directory %s: %w", dir, err)
	}

	path := filepath.Join(dir, fmt.Sprintf("%s-%d.stream.jsonl", agentName, invocation))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open stream sink %s: %w", path, err)
	}
	return &streamTap{f: f, agent: agentName}, nil
}

// writeRaw writes raw verbatim to
// "<ArtifactsDir>/<runID>/<agentName>-<invocation>.raw.json", creating
// directories as needed, and returns the file's absolute path.
func (a *Activities) writeRaw(runID, agentName string, invocation int, raw string) (string, error) {
	dir := filepath.Join(a.ArtifactsDir, runID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create artifacts directory %s: %w", dir, err)
	}

	path := filepath.Join(dir, fmt.Sprintf("%s-%d.raw.json", agentName, invocation))
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		return "", fmt.Errorf("write raw output %s: %w", path, err)
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve absolute path for %s: %w", path, err)
	}
	return absPath, nil
}
