package activities

import "github.com/tuanla/tbot/internal/config"

// BranchResult is one fan-out branch's outcome.
//
// It lives here, in the layer both the workflow and the prompt-rendering side
// already depend on, and is reused verbatim in three places — PromptParams (so
// a join agent's template can range over its branches), workflow State (so a
// GetState query sees a running fan-out's results) and RunResult (so they
// survive the run closing). One type, not three near-identical ones.
//
// Status/Message/Artifacts come from the branch's validated envelope, with
// Artifacts already rewritten by PublishArtifact out of the branch's
// disposable worktree. Error is non-empty INSTEAD when the branch failed at
// the activity or validation level, in which case the join never ran.
type BranchResult struct {
	Agent     string
	Status    string
	Message   string
	Branch    string               // git branch holding this branch's work; "" when worktrees are off
	Artifacts []config.ArtifactRef // already rewritten by PublishArtifact
	Error     string
}
