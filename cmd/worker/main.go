// Command worker runs the tbot Temporal worker: it registers the workflow
// interpreter and its activities, and serves tasks on workflow.TaskQueue
// until interrupted.
package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/tuanla/tbot/internal/activities"
	"github.com/tuanla/tbot/internal/harness/defaultset"
	"github.com/tuanla/tbot/internal/harness/mock"
	"github.com/tuanla/tbot/internal/temporalclient"
	"github.com/tuanla/tbot/internal/ui"
	"github.com/tuanla/tbot/internal/workflow"
)

// defaultUIAddr is loopback-only on purpose: the UI's signal endpoint is
// unauthenticated, so it must not be reachable off-machine unless the
// operator explicitly rebinds it via TBOT_UI_ADDR.
const defaultUIAddr = "127.0.0.1:8484"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "worker:", err)
		os.Exit(1)
	}
}

func run() error {
	// claude-code, cursor, and codex all need no configuration to register:
	// a missing CLI binary on PATH (or, for codex, the fact that it's a
	// stub with no real implementation at all) only surfaces later, as an
	// activity error on the first run that actually invokes it, not as a
	// startup failure here. defaultset.New builds this exact set from one
	// call shared with internal/harness's KnownHarnesses coverage test, so
	// the two can't independently drift.
	reg, registered, err := defaultset.New()
	if err != nil {
		return fmt.Errorf("register default harnesses: %w", err)
	}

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

	addr := temporalclient.Address()
	c, err := client.Dial(client.Options{HostPort: addr})
	if err != nil {
		return fmt.Errorf("dial temporal at %s: %w", addr, err)
	}
	defer c.Close()

	w := worker.New(c, workflow.TaskQueue, worker.Options{})
	w.RegisterWorkflow(workflow.Run)
	w.RegisterActivity(acts)

	// The embedded web UI shares this worker's client and artifacts dir.
	// A bind failure (port taken — e.g. a second worker) is logged, not
	// fatal: the worker's job is running workflows, the UI is auxiliary.
	uiAddr := os.Getenv("TBOT_UI_ADDR")
	if uiAddr == "" {
		uiAddr = defaultUIAddr
	}
	uiServer := ui.NewServer(c, artifactsDir)
	go func() {
		log.Printf("tbot ui: http://%s", uiAddr)
		if err := http.ListenAndServe(uiAddr, uiServer.Routes()); err != nil {
			log.Printf("tbot ui: listener failed (worker continues): %v", err)
		}
	}()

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
