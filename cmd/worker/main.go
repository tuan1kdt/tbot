// Command worker runs the tbot Temporal worker: it registers the workflow
// interpreter and its activities, and serves tasks on workflow.TaskQueue
// until interrupted.
package main

import (
	"fmt"
	"log"
	"os"
	"strings"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/tuanla/tbot/internal/activities"
	"github.com/tuanla/tbot/internal/harness"
	"github.com/tuanla/tbot/internal/harness/claudecode"
	"github.com/tuanla/tbot/internal/harness/cursor"
	"github.com/tuanla/tbot/internal/harness/mock"
	"github.com/tuanla/tbot/internal/workflow"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "worker:", err)
		os.Exit(1)
	}
}

func run() error {
	reg := harness.NewRegistry()

	var registered []string

	// claude-code needs no configuration to register: a missing `claude`
	// binary on PATH only surfaces later, as an activity error on the first
	// run that actually uses it, not as a startup failure here.
	if err := reg.Register(claudecode.New("")); err != nil {
		return fmt.Errorf("register claude-code harness: %w", err)
	}
	registered = append(registered, "claude-code")

	// cursor needs no configuration to register either: a missing
	// `cursor-agent` binary on PATH (or one that isn't authenticated) only
	// surfaces later, as an activity error on the first run that actually
	// uses it, not as a startup failure here.
	if err := reg.Register(cursor.New("")); err != nil {
		return fmt.Errorf("register cursor harness: %w", err)
	}
	registered = append(registered, "cursor")

	if scriptPath := os.Getenv("TBOT_MOCK_SCRIPT"); scriptPath != "" {
		script, err := mock.LoadScript(scriptPath)
		if err != nil {
			return fmt.Errorf("load TBOT_MOCK_SCRIPT %s: %w", scriptPath, err)
		}
		if err := reg.Register(mock.New(script)); err != nil {
			return fmt.Errorf("register mock harness: %w", err)
		}
		registered = append(registered, "mock")
	}

	artifactsDir := activities.DefaultArtifactsDir()
	acts := activities.New(reg, artifactsDir)

	addr := temporalAddress()
	c, err := client.Dial(client.Options{HostPort: addr})
	if err != nil {
		return fmt.Errorf("dial temporal at %s: %w", addr, err)
	}
	defer c.Close()

	w := worker.New(c, workflow.TaskQueue, worker.Options{})
	w.RegisterWorkflow(workflow.Run)
	w.RegisterActivity(acts)

	harnessesDesc := "none"
	if len(registered) > 0 {
		harnessesDesc = strings.Join(registered, ", ")
	}
	log.Printf("tbot worker starting: address=%s task_queue=%s artifacts_dir=%s harnesses=%s",
		addr, workflow.TaskQueue, artifactsDir, harnessesDesc)

	if err := w.Run(worker.InterruptCh()); err != nil {
		return fmt.Errorf("worker run: %w", err)
	}
	return nil
}

// temporalAddress returns $TEMPORAL_ADDRESS, or "localhost:7233" when unset.
func temporalAddress() string {
	if addr := os.Getenv("TEMPORAL_ADDRESS"); addr != "" {
		return addr
	}
	return "localhost:7233"
}
