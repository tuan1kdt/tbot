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

// TestPrepare_RefreshesBaseOnReuse proves the fix for the "reused worktree
// never picks up the new base" gap: a critic-loop iteration 2+ re-Prepares
// the tester against the same worktree (the idempotent short-circuit), but
// the coder has moved its branch forward in the meantime, and the tester
// must genuinely see that new commit rather than staying forked from
// iteration 1.
func TestPrepare_RefreshesBaseOnReuse(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()

	coder, err := worktree.Prepare(ctx, worktree.PrepareRequest{RepoPath: repo, ShortRunID: "abcd1234", Agent: "coder"})
	if err != nil {
		t.Fatalf("Prepare coder: %v", err)
	}
	commitFile(t, coder.Path, "first.txt", "first commit\n")

	tester, err := worktree.Prepare(ctx, worktree.PrepareRequest{RepoPath: repo, ShortRunID: "abcd1234", Agent: "tester", BaseRef: coder.Branch})
	if err != nil {
		t.Fatalf("Prepare tester (1st turn): %v", err)
	}
	if _, err := os.Stat(filepath.Join(tester.Path, "first.txt")); err != nil {
		t.Fatalf("tester worktree missing coder's first commit: %v", err)
	}

	// Loop-back: the coder makes another commit on its own branch...
	commitFile(t, coder.Path, "second.txt", "second commit\n")

	// ...and the tester is re-Prepared for its second turn with the same
	// BaseRef (the coder's branch, now ahead). This hits the reuse
	// short-circuit (same path, same branch) — the point of this test is
	// that it must still refresh onto the new base.
	tester2, err := worktree.Prepare(ctx, worktree.PrepareRequest{RepoPath: repo, ShortRunID: "abcd1234", Agent: "tester", BaseRef: coder.Branch})
	if err != nil {
		t.Fatalf("Prepare tester (2nd turn): %v", err)
	}
	if tester2.Path != tester.Path || tester2.Branch != tester.Branch {
		t.Fatalf("reuse changed identity: got %+v, want same Path/Branch as %+v", tester2, tester)
	}
	if _, err := os.Stat(filepath.Join(tester2.Path, "second.txt")); err != nil {
		t.Fatalf("reused tester worktree missing coder's second commit — reuse did not refresh the base: %v", err)
	}
}

// TestPrepare_DivergedBaseErrors proves that when a reused worktree's
// branch has diverged from req.BaseRef, Prepare fails loudly instead of
// silently performing a real merge (which would fabricate a merge commit)
// or discarding the agent's own commits.
func TestPrepare_DivergedBaseErrors(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()

	coder, err := worktree.Prepare(ctx, worktree.PrepareRequest{RepoPath: repo, ShortRunID: "abcd1234", Agent: "coder"})
	if err != nil {
		t.Fatalf("Prepare coder: %v", err)
	}
	tester, err := worktree.Prepare(ctx, worktree.PrepareRequest{RepoPath: repo, ShortRunID: "abcd1234", Agent: "tester", BaseRef: coder.Branch})
	if err != nil {
		t.Fatalf("Prepare tester: %v", err)
	}

	// The tester's branch gets a commit of its own the coder doesn't have,
	// and the coder's branch also moves forward independently: the two
	// branches have now diverged, so no fast-forward exists in either
	// direction.
	commitFile(t, tester.Path, "tester-only.txt", "tester's own commit\n")
	commitFile(t, coder.Path, "coder-only.txt", "coder's own commit\n")

	_, err = worktree.Prepare(ctx, worktree.PrepareRequest{RepoPath: repo, ShortRunID: "abcd1234", Agent: "tester", BaseRef: coder.Branch})
	if err == nil {
		t.Fatal("Prepare with a diverged base = nil error, want a fast-forward failure")
	}
	if !strings.Contains(err.Error(), "merge") {
		t.Fatalf("Prepare error = %q, want it to name the merge command", err.Error())
	}

	// The tester's own commit must still be there: a failed --ff-only
	// merge touches nothing, unlike a real merge or a reset would.
	if _, err := os.Stat(filepath.Join(tester.Path, "tester-only.txt")); err != nil {
		t.Fatalf("tester's own commit was discarded by the failed refresh attempt: %v", err)
	}
}

// TestPrepare_ResetToBaseRepointsDivergedForkBranch reproduces, against real
// git, the exact call sequence a SECOND traversal of a fan-out edge makes for
// a branch agent, and proves ResetToBase makes it survive.
//
// A fan-out branch is a fork, not a chain link: nothing ever merges its
// commits, and the join forks from the same base the branch did. So on the
// branch's next round the honest meaning of "prepare me again from this base"
// is "be exactly this base" — `git merge --ff-only` is the wrong primitive
// there and hard-errors the moment the branch committed anything of its own,
// killing the whole round. ResetToBase is what the chain path must NOT use:
// TestPrepare_DivergedBaseErrors pins that default.
func TestPrepare_ResetToBaseRepointsDivergedForkBranch(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()

	// Round 1: the fan-out source commits, then a branch agent forks from it
	// and commits work of its own.
	coder, err := worktree.Prepare(ctx, worktree.PrepareRequest{RepoPath: repo, ShortRunID: "abcd1234", Agent: "coder"})
	if err != nil {
		t.Fatalf("Prepare coder: %v", err)
	}
	commitFile(t, coder.Path, "round1.txt", "coder round 1\n")

	forkReq := worktree.PrepareRequest{RepoPath: repo, ShortRunID: "abcd1234", Agent: "linter", BaseRef: coder.Branch, ResetToBase: true}
	linter, err := worktree.Prepare(ctx, forkReq)
	if err != nil {
		t.Fatalf("Prepare linter (round 1): %v", err)
	}
	commitFile(t, linter.Path, "lint-report.txt", "linter round 1\n")

	// The join and the loop-back then advance the source's branch, so the
	// branch's own commit is now diverged from the new fork base.
	commitFile(t, coder.Path, "round2.txt", "coder round 2\n")

	// Round 2: the same branch agent is prepared again from the advanced fork
	// base. This is the reuse path (same run, same agent), and it must not
	// fail.
	linter2, err := worktree.Prepare(ctx, forkReq)
	if err != nil {
		t.Fatalf("Prepare linter (round 2) with ResetToBase: %v", err)
	}
	if linter2 != linter {
		t.Fatalf("reuse changed identity: got %+v, want same Path/Branch as %+v", linter2, linter)
	}

	if _, err := os.Stat(filepath.Join(linter2.Path, "round2.txt")); err != nil {
		t.Fatalf("re-pointed worktree missing the new fork base's commit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(linter2.Path, "lint-report.txt")); !os.IsNotExist(err) {
		t.Fatalf("round-1 branch commit survived the re-point (err=%v): ResetToBase must make the worktree exactly the fork base", err)
	}

	got := strings.TrimSpace(runGit(t, repo, "rev-parse", linter.Branch))
	want := strings.TrimSpace(runGit(t, repo, "rev-parse", coder.Branch))
	if got != want {
		t.Fatalf("%s = %s, want it re-pointed at %s = %s", linter.Branch, got, coder.Branch, want)
	}
}

// TestPrepare_ResetToBaseRemovesUntrackedFiles closes the gap the test above
// leaves open: `git reset --hard` moves the branch and the index but does NOT
// touch untracked files. A fan-out branch agent is typically a read-mostly
// inspector that writes a report file without committing it — exactly the file
// that must NOT survive into the next round, or a round-2 agent that fails to
// regenerate it silently republishes round 1's content as its artifact.
// "Be exactly this base" therefore includes removing untracked files.
func TestPrepare_ResetToBaseRemovesUntrackedFiles(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()

	coder, err := worktree.Prepare(ctx, worktree.PrepareRequest{RepoPath: repo, ShortRunID: "abcd1234", Agent: "coder"})
	if err != nil {
		t.Fatalf("Prepare coder: %v", err)
	}
	commitFile(t, coder.Path, "round1.txt", "coder round 1\n")

	forkReq := worktree.PrepareRequest{RepoPath: repo, ShortRunID: "abcd1234", Agent: "linter", BaseRef: coder.Branch, ResetToBase: true}
	linter, err := worktree.Prepare(ctx, forkReq)
	if err != nil {
		t.Fatalf("Prepare linter (round 1): %v", err)
	}
	// Round 1's report is written but never committed — the common case for a
	// branch agent.
	if err := os.WriteFile(filepath.Join(linter.Path, "lint-report.txt"), []byte("linter round 1\n"), 0o644); err != nil {
		t.Fatalf("write lint-report.txt: %v", err)
	}

	commitFile(t, coder.Path, "round2.txt", "coder round 2\n")

	if _, err := worktree.Prepare(ctx, forkReq); err != nil {
		t.Fatalf("Prepare linter (round 2) with ResetToBase: %v", err)
	}

	if _, err := os.Stat(filepath.Join(linter.Path, "lint-report.txt")); !os.IsNotExist(err) {
		t.Fatalf("round-1 UNTRACKED file survived the re-point (err=%v): ResetToBase must make the worktree exactly the fork base, and reset --hard alone does not remove untracked files", err)
	}
	if _, err := os.Stat(filepath.Join(linter.Path, "round2.txt")); err != nil {
		t.Fatalf("re-pointed worktree missing the new fork base's commit: %v", err)
	}
}

// TestPrepare_ReattachHonorsResetToBase covers the reuse path where the
// worktree DIRECTORY is gone but the branch survived (an activity retry after
// a partial removal, `make clean-worktrees` mid-run, a worker whose
// .tbot/worktrees was wiped). Reattaching a fork must not resurrect it at its
// stale round-1 tip: ResetToBase applies to any reuse of an existing branch,
// not only reuse of an existing directory, or the star invariant — every
// branch forks from the same base as its siblings and the join — silently
// breaks on exactly the runs that already had infrastructure trouble.
func TestPrepare_ReattachHonorsResetToBase(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()

	coder, err := worktree.Prepare(ctx, worktree.PrepareRequest{RepoPath: repo, ShortRunID: "abcd1234", Agent: "coder"})
	if err != nil {
		t.Fatalf("Prepare coder: %v", err)
	}
	commitFile(t, coder.Path, "round1.txt", "coder round 1\n")

	forkReq := worktree.PrepareRequest{RepoPath: repo, ShortRunID: "abcd1234", Agent: "linter", BaseRef: coder.Branch, ResetToBase: true}
	linter, err := worktree.Prepare(ctx, forkReq)
	if err != nil {
		t.Fatalf("Prepare linter (round 1): %v", err)
	}
	commitFile(t, linter.Path, "lint-committed.txt", "linter round 1\n")

	// The worktree directory disappears; the branch — with its round-1 commit —
	// stays, as Cleanup and clean-worktrees deliberately keep branches.
	runGit(t, repo, "worktree", "remove", "--force", linter.Path)

	commitFile(t, coder.Path, "round2.txt", "coder round 2\n")

	linter2, err := worktree.Prepare(ctx, forkReq)
	if err != nil {
		t.Fatalf("Prepare linter (reattach) with ResetToBase: %v", err)
	}
	if linter2 != linter {
		t.Fatalf("reattach changed identity: got %+v, want same Path/Branch as %+v", linter2, linter)
	}

	got := strings.TrimSpace(runGit(t, repo, "rev-parse", linter.Branch))
	want := strings.TrimSpace(runGit(t, repo, "rev-parse", coder.Branch))
	if got != want {
		t.Fatalf("%s = %s after reattach, want it re-pointed at %s = %s: a reattached fork must not resurrect its stale tip", linter.Branch, got, coder.Branch, want)
	}
	if _, err := os.Stat(filepath.Join(linter2.Path, "lint-committed.txt")); !os.IsNotExist(err) {
		t.Fatalf("round-1 branch commit survived the reattach (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(linter2.Path, "round2.txt")); err != nil {
		t.Fatalf("reattached worktree missing the new fork base's commit: %v", err)
	}
}

// TestPrepare_ExistingUnregisteredPathErrors proves that a path which
// exists on disk but isn't a git-registered worktree (e.g. a leftover from
// an interrupted attempt) is reported as a clear error instead of being
// handed to `git worktree add`, which would reject it with an opaque
// message about a non-empty directory.
func TestPrepare_ExistingUnregisteredPathErrors(t *testing.T) {
	repo := newRepo(t)
	ctx := context.Background()

	path := filepath.Join(repo, ".tbot", "worktrees", "abcd1234", "coder")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(path, "leftover.txt"), []byte("stale\n"), 0o644); err != nil {
		t.Fatalf("write leftover file: %v", err)
	}

	_, err := worktree.Prepare(ctx, worktree.PrepareRequest{RepoPath: repo, ShortRunID: "abcd1234", Agent: "coder"})
	if err == nil {
		t.Fatal("Prepare over an unregistered leftover directory = nil error, want a clear error")
	}
	if !strings.Contains(err.Error(), "not a registered git worktree") {
		t.Fatalf("Prepare error = %q, want it to name the stale-directory situation", err.Error())
	}

	if _, err := os.Stat(filepath.Join(path, "leftover.txt")); err != nil {
		t.Fatalf("Prepare touched the leftover directory: %v", err)
	}
}
