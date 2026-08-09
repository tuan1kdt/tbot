package activities

import (
	"context"
	"fmt"

	"github.com/tuanla/tbot/internal/worktree"
)

// Activity name constants for the worktree activities. See the comment on
// RunAgentActivity/ValidateOutputActivity above for why the workflow refers
// to activities by name rather than holding an *Activities value.
const (
	PrepareWorktreeActivity  = "PrepareWorktree"
	CleanupWorktreesActivity = "CleanupWorktrees"
)

// PrepareWorktreeInput is the input to the PrepareWorktree activity.
type PrepareWorktreeInput struct {
	RepoPath, ShortRunID, Agent, BaseRef string
}

// PrepareWorktreeOutput is the result of the PrepareWorktree activity.
type PrepareWorktreeOutput struct {
	Path, Branch string
}

// CleanupWorktreesInput is the input to the CleanupWorktrees activity.
type CleanupWorktreesInput struct {
	RepoPath, ShortRunID string
}

// PrepareWorktree creates (or reattaches) in.Agent's git worktree and
// branch for this run. It is a thin translation over
// internal/worktree.Prepare: it holds no policy of its own, including
// idempotency, which worktree.Prepare implements.
func (a *Activities) PrepareWorktree(ctx context.Context, in PrepareWorktreeInput) (PrepareWorktreeOutput, error) {
	res, err := worktree.Prepare(ctx, worktree.PrepareRequest{
		RepoPath:   in.RepoPath,
		ShortRunID: in.ShortRunID,
		Agent:      in.Agent,
		BaseRef:    in.BaseRef,
	})
	if err != nil {
		return PrepareWorktreeOutput{}, fmt.Errorf("activities: PrepareWorktree: %w", err)
	}
	return PrepareWorktreeOutput{Path: res.Path, Branch: res.Branch}, nil
}

// CleanupWorktrees removes every worktree belonging to in.ShortRunID,
// keeping their branches. It is a thin translation over
// internal/worktree.Cleanup.
func (a *Activities) CleanupWorktrees(ctx context.Context, in CleanupWorktreesInput) error {
	if err := worktree.Cleanup(ctx, in.RepoPath, in.ShortRunID); err != nil {
		return fmt.Errorf("activities: CleanupWorktrees: %w", err)
	}
	return nil
}
