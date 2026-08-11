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
	// ResetToBase changes what reuse of an existing worktree MEANS, and only
	// fork-shaped callers may set it: a fan-out branch agent, whose branch is
	// a dead end nothing ever merges and whose next round must fork from the
	// same (by then advanced) base as its siblings and the join. For those,
	// "prepare me again from this base" means "be exactly this base", so
	// reuse re-points the branch and its worktree at BaseRef
	// (git reset --hard) instead of fast-forwarding onto it.
	//
	// Chain-shaped callers — the sequential path, where each agent's branch is
	// a link every later agent inherits — leave it false and keep the
	// never-discard-commits guarantee: reuse fast-forwards and a diverged
	// branch is a hard error.
	//
	// A branch agent's round-1 commits are therefore discarded on its round-2
	// visit. That is the cost of the alternative being a guaranteed hard
	// failure of the whole round: --ff-only cannot fast-forward a fork's own
	// commits onto a base that moved past them, and the branch's reportable
	// output (published artifacts, and the branch name in State.Branches,
	// which keeps only the most recent round anyway) is produced per round.
	// Ignored when BaseRef is empty and when the worktree is being created.
	ResetToBase bool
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

// Prepare creates the agent's worktree, or returns the existing one.
//
// It is idempotent on identity: a second call for the same run and agent
// reuses the same worktree path and branch rather than recreating them. It
// is deliberately not idempotent on content: when reusing an existing
// worktree and req.BaseRef is non-empty, Prepare fast-forwards the agent's
// branch onto req.BaseRef (git merge --ff-only) before returning, so a
// downstream agent's loop-back visit (the tester's second turn, say) picks
// up commits an upstream agent (the coder) made since the worktree was
// first created — a plain short-circuit would otherwise leave it testing
// stale code. A non-fast-forwardable base (the agent's branch has
// diverged from it) is a hard error: Prepare never falls back to a real
// merge or discards the agent's own commits. A no-op fast-forward (already
// up to date) is success. When req.BaseRef is empty, reuse stays a pure
// short-circuit.
//
// req.ResetToBase inverts that last rule for fork-shaped callers only (fan-out
// branch agents): reuse re-points the branch at req.BaseRef with
// `git reset --hard`, discarding commits the branch made in an earlier round.
// See the field's comment for why a fork must not be fast-forwarded.
func Prepare(ctx context.Context, req PrepareRequest) (PrepareResult, error) {
	branch := branchName(req.ShortRunID, req.Agent)
	path, err := worktreePath(req.RepoPath, req.ShortRunID, req.Agent)
	if err != nil {
		return PrepareResult{}, err
	}

	// Loop-back / activity-retry case: the worktree already exists and git
	// already knows about it. Reuse it (refreshing its base first, if
	// asked) rather than recreating it.
	if _, err := os.Stat(path); err == nil {
		registered, err := isRegisteredWorktree(ctx, req.RepoPath, path)
		if err != nil {
			return PrepareResult{}, err
		}
		if !registered {
			return PrepareResult{}, fmt.Errorf("worktree: path %s already exists but is not a registered git worktree (stale directory from an interrupted attempt); remove it manually before retrying", path)
		}
		if req.BaseRef != "" {
			if req.ResetToBase {
				if _, err := runGit(ctx, "-C", path, "reset", "--hard", req.BaseRef); err != nil {
					return PrepareResult{}, fmt.Errorf("worktree: re-point %s at %s: %w", branch, req.BaseRef, err)
				}
			} else if _, err := runGit(ctx, "-C", path, "merge", "--ff-only", req.BaseRef); err != nil {
				return PrepareResult{}, fmt.Errorf("worktree: fast-forward %s onto %s: %w", branch, req.BaseRef, err)
			}
		}
		return PrepareResult{Path: path, Branch: branch}, nil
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
	args := []string{"-C", repoPath, "show-ref", "--verify", "--quiet", "refs/heads/" + branch}
	cmd := exec.CommandContext(ctx, "git", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			// git show-ref documents exit code 1 for "ref not found"; that's
			// a normal "no" here, not a failure. Any other exit code (a bad
			// -C path, a corrupted repo, ...) is a real error and must
			// surface as one rather than being misread as "no such branch".
			return false, nil
		}
		return false, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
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
