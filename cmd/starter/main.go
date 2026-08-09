// Command starter loads a tbot workflow config, starts a run against a
// Temporal server, and blocks until it completes.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"go.temporal.io/sdk/client"

	"github.com/tuanla/tbot/internal/config"
	"github.com/tuanla/tbot/internal/workflow"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "starter:", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "", "path to the workflow config (required)")
	task := flag.String("task", "", "task text handed to the agents (required)")
	repo := flag.String("repo", "", "git repo the agents work in (optional; empty disables worktrees)")
	flag.Parse()

	if *configPath == "" {
		return fmt.Errorf("-config is required")
	}
	if *task == "" {
		return fmt.Errorf("-task is required")
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("load config %s: %w", *configPath, err)
	}

	addr := temporalAddress()
	c, err := client.Dial(client.Options{HostPort: addr})
	if err != nil {
		return fmt.Errorf("dial temporal at %s: %w", addr, err)
	}
	defer c.Close()

	ctx := context.Background()
	opts := client.StartWorkflowOptions{
		ID:        fmt.Sprintf("tbot-%d", time.Now().UnixNano()),
		TaskQueue: workflow.TaskQueue,
	}
	we, err := c.ExecuteWorkflow(ctx, opts, workflow.Run, workflow.RunInput{
		Config:   *cfg,
		Task:     *task,
		RepoPath: *repo,
	})
	if err != nil {
		return fmt.Errorf("start workflow: %w", err)
	}

	fmt.Printf("workflow started: id=%s run_id=%s\n", we.GetID(), we.GetRunID())
	fmt.Printf("query state:       temporal workflow query -w %s --type %s\n", we.GetID(), workflow.GetStateQuery)

	var result workflow.RunResult
	if err := we.Get(ctx, &result); err != nil {
		return fmt.Errorf("workflow run failed: %w", err)
	}

	fmt.Println()
	fmt.Printf("outcome:      %s\n", result.Outcome)
	fmt.Printf("final agent:  %s\n", result.FinalAgent)
	fmt.Printf("final status: %s\n", result.FinalStatus)
	fmt.Printf("message:      %s\n", result.Message)
	if len(result.Artifacts) == 0 {
		fmt.Println("artifacts:    (none)")
	} else {
		fmt.Println("artifacts:")
		for _, a := range result.Artifacts {
			fmt.Printf("  - %s: %s\n", a.Type, a.Ref)
		}
	}

	if result.Outcome != workflow.OutcomeCompleted {
		return fmt.Errorf("run did not complete: outcome=%s", result.Outcome)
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
