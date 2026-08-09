// Package worktree gives each agent in a run its own git worktree and
// branch, so agents never stomp on each other's working directory and a
// downstream agent (e.g. a tester) can see an upstream agent's (e.g. a
// coder's) commits by basing its branch on them. It is a thin wrapper over
// `git worktree`, invoked with plain os/exec.
package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// PrepareRequest is the input to Prepare.
type PrepareRequest struct {
	RepoPath   string
	ShortRunID string
	Agent      string
	// BaseRef is the ref the agent's branch starts from — the previous
	// agent's branch, so the tester sees the coder's commits. Empty means
	// the repository's current HEAD.
	BaseRef string
}

// PrepareResult is the result of Prepare.
type PrepareResult struct {
	Path   string // absolute worktree path
	Branch string // the branch created or reused
}

// branchName returns the branch Prepare creates or reuses for agent in the
// run identified by shortRunID.
func branchName(shortRunID, agent string) string {
	return fmt.Sprintf("tbot/%s/%s", shortRunID, agent)
}

// worktreePath returns the absolute worktree path Prepare creates or reuses
// for agent in the run identified by shortRunID, rooted at repoPath.
func worktreePath(repoPath, shortRunID, agent string) (string, error) {
	path := filepath.Join(repoPath, ".tbot", "worktrees", shortRunID, agent)
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("worktree: resolve path %s: %w", path, err)
	}
	return abs, nil
}

// Prepare creates the agent's worktree, or returns the existing one. It is
// idempotent: calling it again for the same run and agent is a no-op that
// returns the same result, which makes it safe to call from a workflow's
// activity-retry or loop-back path.
func Prepare(ctx context.Context, req PrepareRequest) (PrepareResult, error) {
	branch := branchName(req.ShortRunID, req.Agent)
	path, err := worktreePath(req.RepoPath, req.ShortRunID, req.Agent)
	if err != nil {
		return PrepareResult{}, err
	}

	// Loop-back / activity-retry case: the worktree already exists and git
	// already knows about it. Return it unchanged rather than erroring.
	if _, err := os.Stat(path); err == nil {
		registered, err := isRegisteredWorktree(ctx, req.RepoPath, path)
		if err != nil {
			return PrepareResult{}, err
		}
		if registered {
			return PrepareResult{Path: path, Branch: branch}, nil
		}
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return PrepareResult{}, fmt.Errorf("worktree: create parent directories for %s: %w", path, err)
	}

	exists, err := branchExists(ctx, req.RepoPath, branch)
	if err != nil {
		return PrepareResult{}, err
	}

	if exists {
		// A worktree that was removed (Cleanup) but whose branch was kept:
		// reattach rather than trying (and failing) to recreate the branch.
		if _, err := runGit(ctx, "-C", req.RepoPath, "worktree", "add", path, branch); err != nil {
			return PrepareResult{}, err
		}
		return PrepareResult{Path: path, Branch: branch}, nil
	}

	base := req.BaseRef
	if base == "" {
		base = "HEAD"
	}
	if _, err := runGit(ctx, "-C", req.RepoPath, "worktree", "add", "-b", branch, path, base); err != nil {
		return PrepareResult{}, err
	}
	return PrepareResult{Path: path, Branch: branch}, nil
}

// Cleanup removes every worktree belonging to one run and prunes git's
// worktree metadata. Branches are deliberately KEPT — they are the run's
// `branch` artifacts. Cleanup is best-effort and idempotent: a missing run
// directory is success, not an error.
func Cleanup(ctx context.Context, repoPath, shortRunID string) error {
	runDir := filepath.Join(repoPath, ".tbot", "worktrees", shortRunID)
	absRunDir, err := filepath.Abs(runDir)
	if err != nil {
		return fmt.Errorf("worktree: resolve run directory %s: %w", runDir, err)
	}

	entries, err := os.ReadDir(absRunDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("worktree: read run directory %s: %w", absRunDir, err)
	}

	var errs []error
	for _, entry := range entries {
		agentPath := filepath.Join(absRunDir, entry.Name())
		if _, err := runGit(ctx, "-C", repoPath, "worktree", "remove", "--force", agentPath); err != nil {
			errs = append(errs, err)
		}
	}

	if _, err := runGit(ctx, "-C", repoPath, "worktree", "prune"); err != nil {
		errs = append(errs, err)
	}

	if err := os.Remove(absRunDir); err != nil && !os.IsNotExist(err) {
		errs = append(errs, fmt.Errorf("worktree: remove run directory %s: %w", absRunDir, err))
	}

	return errors.Join(errs...)
}

// isRegisteredWorktree reports whether git, run against repoPath, already
// lists absPath as one of its worktrees.
func isRegisteredWorktree(ctx context.Context, repoPath, absPath string) (bool, error) {
	out, err := runGit(ctx, "-C", repoPath, "worktree", "list", "--porcelain")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(out, "\n") {
		p, ok := strings.CutPrefix(line, "worktree ")
		if !ok {
			continue
		}
		if samePath(p, absPath) {
			return true, nil
		}
	}
	return false, nil
}

// samePath reports whether a and b name the same filesystem location,
// tolerating the symlink resolution git worktree list applies to paths
// (e.g. macOS's /tmp -> /private/tmp) that a plain string compare would
// miss.
func samePath(a, b string) bool {
	if a == b {
		return true
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

// branchExists reports whether repoPath has a local branch named branch.
func branchExists(ctx context.Context, repoPath, branch string) (bool, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			// git show-ref exits 1 when the ref doesn't exist; that's a
			// normal "no" here, not a failure.
			return false, nil
		}
		return false, fmt.Errorf("git show-ref --verify refs/heads/%s: %w", branch, err)
	}
	return true, nil
}

// runGit runs git with args against no particular working directory
// (callers pass "-C <repo>" themselves), returning its combined
// stdout+stderr. A failure is wrapped with the full command line and that
// output — an opaque "exit status 128" is useless in an activity error.
func runGit(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}
