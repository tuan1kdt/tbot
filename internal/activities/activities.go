// Package activities implements the Temporal activities tbot's workflow
// runs on: RunAgent invokes an agent's harness, ValidateOutput checks its
// response against the agent's role JSON Schema, and PrepareWorktree /
// CleanupWorktrees manage each agent's git worktree. The workflow itself
// does no I/O — every side effect lives here.
package activities

import (
	"os"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/tuanla/tbot/internal/harness"
)

// Activity name constants. The workflow refers to activities by these name
// strings so it never holds an *Activities instance (that would drag the
// harness registry and artifacts directory into workflow code, which must
// stay free of I/O). A worker registers an *Activities value's methods,
// which take on these same names by default.
const (
	RunAgentActivity       = "RunAgent"
	ValidateOutputActivity = "ValidateOutput"
)

// Activities bundles the dependencies RunAgent and ValidateOutput need. A
// worker constructs one Activities at startup and registers its methods.
// Temporal runs activities concurrently, so every field accessed after
// construction must be safe for concurrent use: Harnesses is populated
// once by the worker before serving tasks (see harness.Registry), and the
// schema cache below is guarded by its own mutex because ValidateOutput
// populates it lazily, on demand, from any activity goroutine.
type Activities struct {
	Harnesses    *harness.Registry
	ArtifactsDir string // run subdirectories are created beneath this root

	schemasMu sync.Mutex
	schemas   map[string]*jsonschema.Schema // keyed by embedded schema base name, e.g. "coder.json"
}

// New returns an Activities that runs harnesses from reg and writes raw
// agent output beneath artifactsDir.
func New(reg *harness.Registry, artifactsDir string) *Activities {
	return &Activities{
		Harnesses:    reg,
		ArtifactsDir: artifactsDir,
		schemas:      make(map[string]*jsonschema.Schema),
	}
}

// DefaultArtifactsDir returns $TBOT_ARTIFACTS_DIR, or "artifacts" when unset.
func DefaultArtifactsDir() string {
	if dir := os.Getenv("TBOT_ARTIFACTS_DIR"); dir != "" {
		return dir
	}
	return "artifacts"
}
