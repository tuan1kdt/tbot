// Command signal delivers a human's answer to a workflow run that is parked
// waiting for it (State.Phase == "waiting_human"), by sending the
// workflow.HumanAnswerSignal signal.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"go.temporal.io/sdk/client"

	"github.com/tuanla/tbot/internal/workflow"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "signal:", err)
		os.Exit(1)
	}
}

func run() error {
	workflowID := flag.String("w", "", "workflow ID to signal (required)")
	answer := flag.String("answer", "", "answer text to deliver (required)")
	flag.Parse()

	if *workflowID == "" {
		return fmt.Errorf("-w is required")
	}
	if *answer == "" {
		return fmt.Errorf("-answer is required")
	}

	addr := temporalAddress()
	c, err := client.Dial(client.Options{HostPort: addr})
	if err != nil {
		return fmt.Errorf("dial temporal at %s: %w", addr, err)
	}
	defer c.Close()

	ctx := context.Background()
	// Empty run ID means "the latest run of this workflow ID".
	if err := c.SignalWorkflow(ctx, *workflowID, "", workflow.HumanAnswerSignal, *answer); err != nil {
		return fmt.Errorf("signal workflow %s: %w", *workflowID, err)
	}

	fmt.Printf("signal sent: workflow=%s signal=%s\n", *workflowID, workflow.HumanAnswerSignal)
	return nil
}

// temporalAddress returns $TEMPORAL_ADDRESS, or "localhost:7233" when unset.
func temporalAddress() string {
	if addr := os.Getenv("TEMPORAL_ADDRESS"); addr != "" {
		return addr
	}
	return "localhost:7233"
}
