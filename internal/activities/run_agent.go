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
const heartbeatInterval = 30 * time.Second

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
// A harness error (unknown harness, template failure, or the harness
// itself failing) is returned as an activity error, so Temporal's retry
// policy handles it. The raw file is written only once the harness
// succeeds.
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
		AgentName:  in.AgentName,
		Invocation: in.Invocation,
		SessionID:  in.SessionID,
	}
	if deadline, ok := ctx.Deadline(); ok {
		req.Timeout = time.Until(deadline)
	}

	stopHeartbeat := startHeartbeat(ctx)
	raw, err := h.Run(ctx, req)
	stopHeartbeat()
	if err != nil {
		return RunAgentOutput{}, fmt.Errorf("activities: RunAgent: harness %q: %w", in.Harness, err)
	}

	rawPath, err := a.writeRaw(in.RunID, in.AgentName, in.Invocation, raw)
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
// done, whichever comes first).
func startHeartbeat(ctx context.Context) (stop func()) {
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
				activity.RecordHeartbeat(ctx)
			}
		}
	}()
	return func() { close(done) }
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
