package worktree_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tuanla/tbot/internal/worktree"
)

// runGit runs git in dir and fails the test on error, returning combined
// stdout+stderr.
func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// newRepo builds a real git repository in a fresh t.TempDir() with one
// commit on its default branch, so tests exercise Prepare/Cleanup against
// real git rather than a fake.
func newRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	runGit(t, dir, "init")
	runGit(t, dir, "-c", "user.email=tbot-test@example.com", "-c", "user.name=tbot-test", "commit", "--allow-empty", "-m", "initial commit")

	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	runGit(t, dir, "add", "README.md")
	runGit(t, dir, "-c", "user.email=tbot-test@example.com", "-c", "user.name=tbot-test", "commit", "-m", "add README")

	return dir
}

// commitFile writes name (with contents) in worktreeDir and commits it on
// whatever branch that worktree currently has checked out.
func commitFile(t *testing.T, worktreeDir, name, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(worktreeDir, name), []byte(contents), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	runGit(t, worktreeDir, "add", name)
	runGit(t, worktreeDir, "-c", "user.email=tbot-test@example.com", "-c", "user.name=tbot-test", "commit", "-m", "add "+name)
}

func TestPrepare_Create(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()

	res, err := worktree.Prepare(ctx, worktree.PrepareRequest{
		RepoPath:   repo,
		ShortRunID: "abcd1234",
		Agent:      "coder",
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	wantPath := filepath.Join(repo, ".tbot", "worktrees", "abcd1234", "coder")
	if res.Path != wantPath {
		t.Fatalf("Path = %q, want %q", res.Path, wantPath)
	}
	wantBranch := "tbot/abcd1234/coder"
	if res.Branch != wantBranch {
		t.Fatalf("Branch = %q, want %q", res.Branch, wantBranch)
	}

	if _, err := os.Stat(res.Path); err != nil {
		t.Fatalf("worktree directory missing: %v", err)
	}

	got := strings.TrimSpace(runGit(t, res.Path, "rev-parse", "--abbrev-ref", "HEAD"))
	if got != wantBranch {
		t.Fatalf("checked-out branch = %q, want %q", got, wantBranch)
	}
}

func TestPrepare_Idempotent(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	req := worktree.PrepareRequest{RepoPath: repo, ShortRunID: "abcd1234", Agent: "coder"}

	first, err := worktree.Prepare(ctx, req)
	if err != nil {
		t.Fatalf("first Prepare: %v", err)
	}

	second, err := worktree.Prepare(ctx, req)
	if err != nil {
		t.Fatalf("second Prepare: %v", err)
	}

	if second != first {
		t.Fatalf("second Prepare = %+v, want same as first %+v", second, first)
	}
}

func TestPrepare_BaseRefChaining(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()

	coder, err := worktree.Prepare(ctx, worktree.PrepareRequest{
		RepoPath:   repo,
		ShortRunID: "abcd1234",
		Agent:      "coder",
	})
	if err != nil {
		t.Fatalf("Prepare coder: %v", err)
	}

	commitFile(t, coder.Path, "feature.txt", "coder's work\n")

	tester, err := worktree.Prepare(ctx, worktree.PrepareRequest{
		RepoPath:   repo,
		ShortRunID: "abcd1234",
		Agent:      "tester",
		BaseRef:    coder.Branch,
	})
	if err != nil {
		t.Fatalf("Prepare tester: %v", err)
	}

	if _, err := os.Stat(filepath.Join(tester.Path, "feature.txt")); err != nil {
		t.Fatalf("tester worktree missing coder's commit: %v", err)
	}
}

func TestPrepare_DefaultBaseIsHead(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()

	wantHead := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))

	res, err := worktree.Prepare(ctx, worktree.PrepareRequest{
		RepoPath:   repo,
		ShortRunID: "abcd1234",
		Agent:      "coder",
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	got := strings.TrimSpace(runGit(t, res.Path, "rev-parse", "HEAD"))
	if got != wantHead {
		t.Fatalf("worktree HEAD = %s, want %s (repo's HEAD)", got, wantHead)
	}
}

func TestCleanup(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()

	coder, err := worktree.Prepare(ctx, worktree.PrepareRequest{RepoPath: repo, ShortRunID: "runid123", Agent: "coder"})
	if err != nil {
		t.Fatalf("Prepare coder: %v", err)
	}
	tester, err := worktree.Prepare(ctx, worktree.PrepareRequest{RepoPath: repo, ShortRunID: "runid123", Agent: "tester", BaseRef: coder.Branch})
	if err != nil {
		t.Fatalf("Prepare tester: %v", err)
	}

	if err := worktree.Cleanup(ctx, repo, "runid123"); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}

	if _, err := os.Stat(coder.Path); !os.IsNotExist(err) {
		t.Fatalf("coder worktree dir still exists after Cleanup: err=%v", err)
	}
	if _, err := os.Stat(tester.Path); !os.IsNotExist(err) {
		t.Fatalf("tester worktree dir still exists after Cleanup: err=%v", err)
	}

	runDir := filepath.Join(repo, ".tbot", "worktrees", "runid123")
	if _, err := os.Stat(runDir); !os.IsNotExist(err) {
		t.Fatalf("run directory still exists after Cleanup: err=%v", err)
	}

	branches := runGit(t, repo, "branch", "--list", "tbot/*")
	if !strings.Contains(branches, "tbot/runid123/coder") || !strings.Contains(branches, "tbot/runid123/tester") {
		t.Fatalf("branches after Cleanup = %q, want both branches kept", branches)
	}

	// Cleanup on an already-cleaned run succeeds.
	if err := worktree.Cleanup(ctx, repo, "runid123"); err != nil {
		t.Fatalf("second Cleanup: %v", err)
	}

	// Cleanup on a run that never existed also succeeds.
	if err := worktree.Cleanup(ctx, repo, "never-existed"); err != nil {
		t.Fatalf("Cleanup on nonexistent run: %v", err)
	}
}

func TestPrepare_ReattachAfterCleanup(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()
	req := worktree.PrepareRequest{RepoPath: repo, ShortRunID: "runid123", Agent: "coder"}

	first, err := worktree.Prepare(ctx, req)
	if err != nil {
		t.Fatalf("first Prepare: %v", err)
	}

	if err := worktree.Cleanup(ctx, repo, "runid123"); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}

	second, err := worktree.Prepare(ctx, req)
	if err != nil {
		t.Fatalf("Prepare after Cleanup (reattach): %v", err)
	}

	if second.Branch != first.Branch {
		t.Fatalf("Branch after reattach = %q, want %q", second.Branch, first.Branch)
	}
	if _, err := os.Stat(second.Path); err != nil {
		t.Fatalf("reattached worktree directory missing: %v", err)
	}
}
