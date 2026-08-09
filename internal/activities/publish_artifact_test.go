package activities_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tuanla/tbot/internal/activities"
	"github.com/tuanla/tbot/internal/config"
	"github.com/tuanla/tbot/internal/harness"
)

// newPublishEnv returns an Activities wired to artifactsDir and a
// TestActivityEnvironment with PublishArtifact registered.
func newPublishEnv(t *testing.T, artifactsDir string) (*activities.Activities, func(in activities.PublishArtifactInput) (activities.PublishArtifactOutput, error)) {
	t.Helper()
	reg := harness.NewRegistry()
	a := activities.New(reg, artifactsDir)
	env := newTestEnv(t)
	env.RegisterActivity(a.PublishArtifact)

	exec := func(in activities.PublishArtifactInput) (activities.PublishArtifactOutput, error) {
		val, err := env.ExecuteActivity(a.PublishArtifact, in)
		if err != nil {
			return activities.PublishArtifactOutput{}, err
		}
		var out activities.PublishArtifactOutput
		if decodeErr := val.Get(&out); decodeErr != nil {
			t.Fatalf("decode result: %v", decodeErr)
		}
		return out, nil
	}
	return a, exec
}

func TestPublishArtifact_EmptyInput(t *testing.T) {
	_, exec := newPublishEnv(t, t.TempDir())

	out, err := exec(activities.PublishArtifactInput{RunID: "run-1", AgentName: "coder"})
	if err != nil {
		t.Fatalf("PublishArtifact returned activity error: %v", err)
	}
	if len(out.Artifacts) != 0 {
		t.Fatalf("Artifacts = %+v, want empty", out.Artifacts)
	}
	if len(out.Skipped) != 0 {
		t.Fatalf("Skipped = %+v, want empty", out.Skipped)
	}
}

func TestPublishArtifact_BranchPassesThroughUnchanged(t *testing.T) {
	_, exec := newPublishEnv(t, t.TempDir())

	in := activities.PublishArtifactInput{
		RunID:     "run-1",
		AgentName: "coder",
		Workdir:   t.TempDir(),
		Artifacts: []config.ArtifactRef{
			{Type: "branch", Ref: "tbot/abc123/coder"},
		},
	}

	out, err := exec(in)
	if err != nil {
		t.Fatalf("PublishArtifact returned activity error: %v", err)
	}
	if len(out.Artifacts) != 1 || out.Artifacts[0] != in.Artifacts[0] {
		t.Fatalf("Artifacts = %+v, want branch ref unchanged: %+v", out.Artifacts, in.Artifacts)
	}
	if len(out.Skipped) != 0 {
		t.Fatalf("Skipped = %+v, want empty for a branch ref", out.Skipped)
	}
}

func TestPublishArtifact_ReportCopiedAndRewritten(t *testing.T) {
	workdir := t.TempDir()
	artifactsDir := t.TempDir()

	content := "# report\n\nall good\n"
	if err := os.WriteFile(filepath.Join(workdir, "report.md"), []byte(content), 0o644); err != nil {
		t.Fatalf("write source report: %v", err)
	}

	_, exec := newPublishEnv(t, artifactsDir)
	in := activities.PublishArtifactInput{
		RunID:     "run-42",
		AgentName: "tester",
		Workdir:   workdir,
		Artifacts: []config.ArtifactRef{
			{Type: "report", Ref: "report.md"},
		},
	}

	out, err := exec(in)
	if err != nil {
		t.Fatalf("PublishArtifact returned activity error: %v", err)
	}
	if len(out.Skipped) != 0 {
		t.Fatalf("Skipped = %+v, want empty", out.Skipped)
	}
	if len(out.Artifacts) != 1 {
		t.Fatalf("Artifacts = %+v, want 1 entry", out.Artifacts)
	}

	wantPath, err := filepath.Abs(filepath.Join(artifactsDir, "run-42", "tester-report.md"))
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}
	got := out.Artifacts[0]
	if got.Type != "report" || got.Ref != wantPath {
		t.Fatalf("Artifacts[0] = %+v, want Type=report Ref=%q", got, wantPath)
	}

	gotBytes, err := os.ReadFile(got.Ref)
	if err != nil {
		t.Fatalf("read published report: %v", err)
	}
	if string(gotBytes) != content {
		t.Fatalf("published content = %q, want %q", gotBytes, content)
	}
}

func TestPublishArtifact_MissingDiffIsSkippedNotErrored(t *testing.T) {
	workdir := t.TempDir()
	artifactsDir := t.TempDir()

	_, exec := newPublishEnv(t, artifactsDir)
	in := activities.PublishArtifactInput{
		RunID:     "run-1",
		AgentName: "coder",
		Workdir:   workdir,
		Artifacts: []config.ArtifactRef{
			{Type: "diff", Ref: "does-not-exist.diff"},
		},
	}

	out, err := exec(in)
	if err != nil {
		t.Fatalf("PublishArtifact returned activity error, want a normal skipped result: %v", err)
	}
	if len(out.Artifacts) != 1 || out.Artifacts[0] != in.Artifacts[0] {
		t.Fatalf("Artifacts = %+v, want the original ref unchanged: %+v", out.Artifacts, in.Artifacts)
	}
	if len(out.Skipped) != 1 {
		t.Fatalf("Skipped = %+v, want exactly one entry", out.Skipped)
	}
	if !strings.Contains(out.Skipped[0], "does-not-exist.diff") {
		t.Fatalf("Skipped[0] = %q, want it to name the missing ref", out.Skipped[0])
	}

	entries, err := os.ReadDir(artifactsDir)
	if err != nil {
		t.Fatalf("read artifacts dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("artifacts dir has %d entries, want 0 (nothing should have been created)", len(entries))
	}
}

func TestPublishArtifact_TraversalRefIsSkippedNotCopied(t *testing.T) {
	root := t.TempDir()
	workdir := filepath.Join(root, "workdir")
	if err := os.Mkdir(workdir, 0o755); err != nil {
		t.Fatalf("mkdir workdir: %v", err)
	}
	secretPath := filepath.Join(root, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("secret data"), 0o644); err != nil {
		t.Fatalf("write secret file: %v", err)
	}

	artifactsDir := t.TempDir()
	_, exec := newPublishEnv(t, artifactsDir)
	in := activities.PublishArtifactInput{
		RunID:     "run-1",
		AgentName: "coder",
		Workdir:   workdir,
		Artifacts: []config.ArtifactRef{
			{Type: "diff", Ref: "../secret.txt"},
		},
	}

	out, err := exec(in)
	if err != nil {
		t.Fatalf("PublishArtifact returned activity error, want a normal skipped result: %v", err)
	}
	if len(out.Artifacts) != 1 || out.Artifacts[0] != in.Artifacts[0] {
		t.Fatalf("Artifacts = %+v, want the original traversal ref unchanged: %+v", out.Artifacts, in.Artifacts)
	}
	if len(out.Skipped) != 1 {
		t.Fatalf("Skipped = %+v, want exactly one entry", out.Skipped)
	}

	entries, err := os.ReadDir(artifactsDir)
	if err != nil {
		t.Fatalf("read artifacts dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("artifacts dir has %d entries, want 0 (traversal ref must not be copied anywhere)", len(entries))
	}

	// The secret file itself must be untouched.
	gotBytes, err := os.ReadFile(secretPath)
	if err != nil || string(gotBytes) != "secret data" {
		t.Fatalf("secret file was modified or removed: %v, %q", err, gotBytes)
	}
}

// TestPublishArtifact_AbsoluteRefOutsideWorkdirIsSkipped covers the other
// half of the brief's escape wording ("a '..' traversal or an absolute path
// outside it") — TestPublishArtifact_TraversalRefIsSkippedNotCopied above
// only exercises the relative ".." form.
func TestPublishArtifact_AbsoluteRefOutsideWorkdirIsSkipped(t *testing.T) {
	root := t.TempDir()
	workdir := filepath.Join(root, "workdir")
	if err := os.Mkdir(workdir, 0o755); err != nil {
		t.Fatalf("mkdir workdir: %v", err)
	}
	secretPath := filepath.Join(root, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("secret data"), 0o644); err != nil {
		t.Fatalf("write secret file: %v", err)
	}

	artifactsDir := t.TempDir()
	_, exec := newPublishEnv(t, artifactsDir)
	in := activities.PublishArtifactInput{
		RunID:     "run-1",
		AgentName: "coder",
		Workdir:   workdir,
		Artifacts: []config.ArtifactRef{
			{Type: "diff", Ref: secretPath}, // absolute, outside workdir
		},
	}

	out, err := exec(in)
	if err != nil {
		t.Fatalf("PublishArtifact returned activity error, want a normal skipped result: %v", err)
	}
	if len(out.Artifacts) != 1 || out.Artifacts[0] != in.Artifacts[0] {
		t.Fatalf("Artifacts = %+v, want the original absolute ref unchanged: %+v", out.Artifacts, in.Artifacts)
	}
	if len(out.Skipped) != 1 {
		t.Fatalf("Skipped = %+v, want exactly one entry", out.Skipped)
	}

	entries, err := os.ReadDir(artifactsDir)
	if err != nil {
		t.Fatalf("read artifacts dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("artifacts dir has %d entries, want 0 (an absolute ref outside workdir must not be copied anywhere)", len(entries))
	}
}

// TestPublishArtifact_SymlinkEscapeIsSkippedNotCopied covers the Critical
// review finding: an agent has unrestricted shell access inside its own
// worktree (that's what the headless full-auto harness flags grant it), so
// it can create a symlink that is lexically inside workdir but resolves
// outside it. The lexical containment check alone would miss this; the ref
// must still be skipped, not copied, once symlinks are resolved.
func TestPublishArtifact_SymlinkEscapeIsSkippedNotCopied(t *testing.T) {
	root := t.TempDir()
	workdir := filepath.Join(root, "workdir")
	if err := os.Mkdir(workdir, 0o755); err != nil {
		t.Fatalf("mkdir workdir: %v", err)
	}
	secretPath := filepath.Join(root, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("secret data"), 0o644); err != nil {
		t.Fatalf("write secret file: %v", err)
	}

	linkPath := filepath.Join(workdir, "leak.txt")
	if err := os.Symlink(secretPath, linkPath); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	artifactsDir := t.TempDir()
	_, exec := newPublishEnv(t, artifactsDir)
	in := activities.PublishArtifactInput{
		RunID:     "run-1",
		AgentName: "coder",
		Workdir:   workdir,
		Artifacts: []config.ArtifactRef{
			{Type: "report", Ref: "leak.txt"}, // lexically inside workdir, resolves outside it
		},
	}

	out, err := exec(in)
	if err != nil {
		t.Fatalf("PublishArtifact returned activity error, want a normal skipped result: %v", err)
	}
	if len(out.Artifacts) != 1 || out.Artifacts[0] != in.Artifacts[0] {
		t.Fatalf("Artifacts = %+v, want the original symlink ref unchanged: %+v", out.Artifacts, in.Artifacts)
	}
	if len(out.Skipped) != 1 {
		t.Fatalf("Skipped = %+v, want exactly one entry", out.Skipped)
	}

	entries, err := os.ReadDir(artifactsDir)
	if err != nil {
		t.Fatalf("read artifacts dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("artifacts dir has %d entries, want 0 (a symlink escape must not be copied anywhere)", len(entries))
	}

	// The secret file itself must be untouched.
	gotBytes, err := os.ReadFile(secretPath)
	if err != nil || string(gotBytes) != "secret data" {
		t.Fatalf("secret file was modified or removed: %v, %q", err, gotBytes)
	}
}

func TestPublishArtifact_UnknownTypeIsSkipped(t *testing.T) {
	_, exec := newPublishEnv(t, t.TempDir())

	in := activities.PublishArtifactInput{
		RunID:     "run-1",
		AgentName: "coder",
		Workdir:   t.TempDir(),
		Artifacts: []config.ArtifactRef{
			{Type: "screenshot", Ref: "shot.png"},
		},
	}

	out, err := exec(in)
	if err != nil {
		t.Fatalf("PublishArtifact returned activity error, want a normal skipped result: %v", err)
	}
	if len(out.Artifacts) != 1 || out.Artifacts[0] != in.Artifacts[0] {
		t.Fatalf("Artifacts = %+v, want the original ref unchanged: %+v", out.Artifacts, in.Artifacts)
	}
	if len(out.Skipped) != 1 {
		t.Fatalf("Skipped = %+v, want exactly one entry", out.Skipped)
	}
	if !strings.Contains(out.Skipped[0], "screenshot") {
		t.Fatalf("Skipped[0] = %q, want it to name the unknown type", out.Skipped[0])
	}
}

func TestPublishArtifact_OrderAndLengthPreservedAcrossMixedRefs(t *testing.T) {
	workdir := t.TempDir()
	artifactsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "patch.diff"), []byte("diff content"), 0o644); err != nil {
		t.Fatalf("write diff: %v", err)
	}

	_, exec := newPublishEnv(t, artifactsDir)
	in := activities.PublishArtifactInput{
		RunID:     "run-9",
		AgentName: "coder",
		Workdir:   workdir,
		Artifacts: []config.ArtifactRef{
			{Type: "branch", Ref: "tbot/x/coder"},
			{Type: "diff", Ref: "patch.diff"},
			{Type: "diff", Ref: "missing.diff"},
			{Type: "weird", Ref: "whatever"},
		},
	}

	out, err := exec(in)
	if err != nil {
		t.Fatalf("PublishArtifact returned activity error: %v", err)
	}
	if len(out.Artifacts) != len(in.Artifacts) {
		t.Fatalf("Artifacts length = %d, want %d", len(out.Artifacts), len(in.Artifacts))
	}
	if out.Artifacts[0] != in.Artifacts[0] {
		t.Fatalf("Artifacts[0] = %+v, want branch ref unchanged: %+v", out.Artifacts[0], in.Artifacts[0])
	}
	wantDiffPath, _ := filepath.Abs(filepath.Join(artifactsDir, "run-9", "coder-patch.diff"))
	if out.Artifacts[1].Ref != wantDiffPath {
		t.Fatalf("Artifacts[1].Ref = %q, want %q", out.Artifacts[1].Ref, wantDiffPath)
	}
	if out.Artifacts[2] != in.Artifacts[2] {
		t.Fatalf("Artifacts[2] = %+v, want missing diff ref unchanged: %+v", out.Artifacts[2], in.Artifacts[2])
	}
	if out.Artifacts[3] != in.Artifacts[3] {
		t.Fatalf("Artifacts[3] = %+v, want unknown-type ref unchanged: %+v", out.Artifacts[3], in.Artifacts[3])
	}
	if len(out.Skipped) != 2 {
		t.Fatalf("Skipped = %+v, want 2 entries (missing diff, unknown type)", out.Skipped)
	}
}

func TestPublishArtifact_IOFailureIsActivityError(t *testing.T) {
	workdir := t.TempDir()

	// artifactsDir names a path where a plain file already sits, so
	// os.MkdirAll(artifactsDir/run-1, ...) fails: a genuine I/O failure,
	// distinct from an agent's sloppy ref.
	root := t.TempDir()
	blockedArtifactsDir := filepath.Join(root, "blocked")
	if err := os.WriteFile(blockedArtifactsDir, []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("write blocking file: %v", err)
	}

	if err := os.WriteFile(filepath.Join(workdir, "patch.diff"), []byte("diff content"), 0o644); err != nil {
		t.Fatalf("write diff: %v", err)
	}

	_, exec := newPublishEnv(t, blockedArtifactsDir)
	in := activities.PublishArtifactInput{
		RunID:     "run-1",
		AgentName: "coder",
		Workdir:   workdir,
		Artifacts: []config.ArtifactRef{
			{Type: "diff", Ref: "patch.diff"},
		},
	}

	_, err := exec(in)
	if err == nil {
		t.Fatal("PublishArtifact succeeded, want activity error when the artifacts directory can't be created")
	}
}
