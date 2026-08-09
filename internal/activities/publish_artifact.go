package activities

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.temporal.io/sdk/activity"

	"github.com/tuanla/tbot/internal/config"
)

// PublishArtifactActivity is the activity name constant. See the comment on
// RunAgentActivity/ValidateOutputActivity for why the workflow refers to
// activities by name rather than holding an *Activities value.
const PublishArtifactActivity = "PublishArtifact"

// PublishArtifactInput is the input to the PublishArtifact activity.
type PublishArtifactInput struct {
	RunID     string
	AgentName string
	Workdir   string // the agent's worktree; "" when worktrees are off
	Artifacts []config.ArtifactRef
}

// PublishArtifactOutput is the result of the PublishArtifact activity.
type PublishArtifactOutput struct {
	Artifacts []config.ArtifactRef // same order and length as the input, refs rewritten where applicable
	Skipped   []string             // one human-readable line per ref left unchanged, and why
}

// PublishArtifact copies an agent's diff/report artifacts out of its
// (disposable) worktree and into "<ArtifactsDir>/<RunID>/", rewriting their
// refs to the copy's absolute path so they survive worktree cleanup. branch
// refs need no such rescue — worktree cleanup deliberately keeps branches —
// so they pass through unchanged.
//
// A ref that names a file that doesn't exist, that escapes in.Workdir (a
// ".." traversal or an absolute path outside it), or whose Type is unknown,
// is not an activity error: it would fail a whole run over an agent's sloppy
// output. Such refs are left unchanged, logged, and recorded in the result's
// Skipped slice. Only genuine I/O failures — the artifacts directory can't
// be created, or the destination file can't be written — are activity
// errors.
func (a *Activities) PublishArtifact(ctx context.Context, in PublishArtifactInput) (PublishArtifactOutput, error) {
	out := PublishArtifactOutput{Artifacts: make([]config.ArtifactRef, len(in.Artifacts))}

	base, err := workdirBase(in.Workdir)
	if err != nil {
		return PublishArtifactOutput{}, fmt.Errorf("activities: PublishArtifact: %w", err)
	}

	logger := activity.GetLogger(ctx)

	for i, ref := range in.Artifacts {
		switch ref.Type {
		case "branch":
			out.Artifacts[i] = ref

		case "diff", "report":
			resolved, skipReason := resolveArtifactRef(base, ref.Ref)
			if skipReason != "" {
				out.Artifacts[i] = ref
				out.Skipped = append(out.Skipped, fmt.Sprintf("artifact %d (%s %q): %s", i, ref.Type, ref.Ref, skipReason))
				logger.Warn("PublishArtifact: skipped ref", "index", i, "type", ref.Type, "ref", ref.Ref, "reason", skipReason)
				continue
			}

			destPath, err := a.copyArtifact(in.RunID, in.AgentName, resolved)
			if err != nil {
				return PublishArtifactOutput{}, fmt.Errorf("activities: PublishArtifact: %w", err)
			}
			out.Artifacts[i] = config.ArtifactRef{Type: ref.Type, Ref: destPath}

		default:
			out.Artifacts[i] = ref
			out.Skipped = append(out.Skipped, fmt.Sprintf("artifact %d: unknown type %q", i, ref.Type))
			logger.Warn("PublishArtifact: skipped ref", "index", i, "type", ref.Type, "ref", ref.Ref, "reason", "unknown type")
		}
	}

	return out, nil
}

// workdirBase returns the absolute directory diff/report refs resolve
// against: workdir itself when non-empty, or the process's current working
// directory when it is empty (worktrees off).
func workdirBase(workdir string) (string, error) {
	if workdir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve process working directory: %w", err)
		}
		return cwd, nil
	}
	abs, err := filepath.Abs(workdir)
	if err != nil {
		return "", fmt.Errorf("resolve workdir %s: %w", workdir, err)
	}
	return abs, nil
}

// resolveArtifactRef resolves ref against base (an already-absolute
// directory): a relative ref is joined onto base; an absolute ref is used
// as-is. Either way the result must land inside base — a ".." traversal or
// an absolute path elsewhere is untrusted agent output, not a path tbot
// trusts to copy from. On success it returns the resolved absolute path to
// an existing, readable file and an empty skip reason. Otherwise it returns
// ("", reason) describing why the ref cannot be published.
//
// The containment check runs twice: once lexically (cheap, and gives a
// clear "escapes workdir" reason for a plain ".." or absolute-elsewhere
// ref before touching the filesystem at all), and again after resolving
// every symlink in both base and the candidate with filepath.EvalSymlinks.
// The second pass exists because the agent that produced ref has
// unrestricted shell access inside its own worktree — that's exactly what
// the headless full-auto flags grant it (see the claude-code/cursor
// harness doc comments) — so it can create a symlink inside base pointing
// anywhere on disk (workdir/leak.txt -> /etc/passwd, or into another
// agent's worktree) and report a ref that is lexically inside base but
// whose bytes come from wherever the link resolves. Skipping the symlink
// check here would let a copy step (which follows symlinks, like any
// os.ReadFile) smuggle those bytes into the durable artifacts directory.
// A broken symlink, or any other EvalSymlinks failure, is treated as a
// skip like a missing file — not a crash.
func resolveArtifactRef(base, ref string) (resolved, skipReason string) {
	candidate := ref
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(base, candidate)
	}
	candidate, err := filepath.Abs(candidate)
	if err != nil {
		return "", fmt.Sprintf("resolve path: %v", err)
	}

	if !withinDir(base, candidate) {
		return "", fmt.Sprintf("escapes workdir %s", base)
	}

	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "", fmt.Sprintf("resolve workdir: %v", err)
	}
	realCandidate, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", fmt.Sprintf("not found (or a broken symlink): %v", err)
	}
	if !withinDir(realBase, realCandidate) {
		return "", fmt.Sprintf("escapes workdir %s (via symlink)", base)
	}

	info, err := os.Stat(realCandidate)
	if err != nil {
		return "", fmt.Sprintf("not found: %v", err)
	}
	if info.IsDir() {
		return "", "is a directory, not a file"
	}

	return realCandidate, ""
}

// withinDir reports whether path is dir itself or lies somewhere beneath it.
// Both arguments must already be absolute and clean (filepath.Abs
// guarantees this for its result).
func withinDir(dir, path string) bool {
	if path == dir {
		return true
	}
	return strings.HasPrefix(path, dir+string(filepath.Separator))
}

// copyArtifact copies the file at srcPath into
// "<ArtifactsDir>/<runID>/<agentName>-<basename(srcPath)>", creating
// directories as needed, and returns that destination's absolute path.
func (a *Activities) copyArtifact(runID, agentName, srcPath string) (string, error) {
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return "", fmt.Errorf("read artifact %s: %w", srcPath, err)
	}

	dir := filepath.Join(a.ArtifactsDir, runID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create artifacts directory %s: %w", dir, err)
	}

	destPath := filepath.Join(dir, fmt.Sprintf("%s-%s", agentName, filepath.Base(srcPath)))
	if err := os.WriteFile(destPath, data, 0o644); err != nil {
		return "", fmt.Errorf("write artifact %s: %w", destPath, err)
	}

	absDest, err := filepath.Abs(destPath)
	if err != nil {
		return "", fmt.Errorf("resolve absolute path for %s: %w", destPath, err)
	}
	return absDest, nil
}
