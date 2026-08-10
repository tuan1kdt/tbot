package activities

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"text/template"
	"time"

	"go.temporal.io/sdk/activity"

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
}

// RunAgentOutput is the result of the RunAgent activity.
type RunAgentOutput struct {
	RawPath string // absolute path to the raw output file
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

	prompt, err := renderPrompt(in.PromptTemplate, in.Params)
	if err != nil {
		return RunAgentOutput{}, fmt.Errorf("activities: RunAgent: %w", err)
	}

	req := harness.RunRequest{
		Prompt:     prompt,
		Workdir:    in.Workdir,
		AgentName:  in.AgentName,
		Invocation: in.Invocation,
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
	return RunAgentOutput{RawPath: rawPath}, nil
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
