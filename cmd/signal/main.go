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

	"github.com/tuanla/tbot/internal/temporalclient"
	"github.com/tuanla/tbot/internal/workflow"
)

type options struct {
	workflowID string
	signalName string
	payload    string
}

type signalSender func(ctx context.Context, workflowID, signalName, payload string) error

func main() {
	if err := run(os.Args[1:], sendSignal); err != nil {
		fmt.Fprintln(os.Stderr, "signal:", err)
		os.Exit(1)
	}
}

func run(args []string, send signalSender) error {
	opts, err := parseOptions(args)
	if err != nil {
		return err
	}
	if opts.workflowID == "" {
		return fmt.Errorf("-w is required")
	}
	if opts.payload == "" {
		return fmt.Errorf("-answer/-payload is required")
	}

	ctx := context.Background()
	// Empty run ID means "the latest run of this workflow ID".
	if err := send(ctx, opts.workflowID, opts.signalName, opts.payload); err != nil {
		return fmt.Errorf("signal workflow %s: %w", opts.workflowID, err)
	}

	fmt.Printf("signal sent: workflow=%s signal=%s\n", opts.workflowID, opts.signalName)
	return nil
}

func parseOptions(args []string) (options, error) {
	opts := options{signalName: workflow.HumanAnswerSignal}

	fs := flag.NewFlagSet("signal", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&opts.workflowID, "w", "", "workflow ID to signal (required)")
	fs.StringVar(&opts.signalName, "name", workflow.HumanAnswerSignal, "signal name to deliver")
	fs.StringVar(&opts.payload, "answer", "", "signal payload to deliver (required)")
	fs.StringVar(&opts.payload, "payload", "", "signal payload to deliver (required)")

	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	return opts, nil
}

func sendSignal(ctx context.Context, workflowID, signalName, payload string) error {
	addr := temporalclient.Address()
	c, err := client.Dial(client.Options{HostPort: addr})
	if err != nil {
		return fmt.Errorf("dial temporal at %s: %w", addr, err)
	}
	defer c.Close()

	// Empty run ID means "the latest run of this workflow ID".
	return c.SignalWorkflow(ctx, workflowID, "", signalName, payload)
}
