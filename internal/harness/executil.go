package harness

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// maxStderrInError bounds how much stderr text a non-zero-exit error
// message includes, so a runaway or chatty CLI can't blow up log lines.
const maxStderrInError = 4096

// ProcessSpec describes one child process invocation for RunProcess.
type ProcessSpec struct {
	Name    string
	Args    []string
	Dir     string        // working directory; "" = inherit
	Env     []string      // extra "KEY=value" entries appended to os.Environ()
	Stdin   string        // written to the child's stdin, then closed
	Timeout time.Duration // zero = bounded only by ctx
}

// RunProcess executes spec.Name with spec.Args, feeding spec.Stdin, and
// returns stdout verbatim on success.
//
// The child runs in its own process group (SysProcAttr.Setpgid), so a
// timeout or ctx cancellation kills the whole process tree — not just the
// direct child — which is what stops orphaned CLI subprocesses (e.g. tools
// a coding agent shelled out to) from surviving a killed worker. This
// relies on POSIX process groups and is macOS/Linux only.
//
// RunProcess is exported (rather than kept package-private) because it is
// shared by every real harness adapter, each living in its own
// sub-package; exporting it once is simpler than duplicating the process
// bookkeeping in each adapter.
func RunProcess(ctx context.Context, spec ProcessSpec) (string, error) {
	runCtx := ctx
	if spec.Timeout > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, spec.Timeout)
		defer cancel()
	}

	cmd := exec.Command(spec.Name, spec.Args...)
	cmd.Dir = spec.Dir
	if len(spec.Env) > 0 {
		cmd.Env = append(os.Environ(), spec.Env...)
	}
	if spec.Stdin != "" {
		cmd.Stdin = strings.NewReader(spec.Stdin)
	}
	// Setpgid makes the child the leader of a new process group (its pgid
	// equals its pid), so killGroup below can signal the whole tree at
	// once instead of only the direct child.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("harness: start %s: %w", spec.Name, err)
	}

	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	select {
	case err := <-waitDone:
		if err == nil {
			return stdout.String(), nil
		}
		return "", fmt.Errorf("harness: %s %s (stderr: %s)", spec.Name, exitDesc(err), truncate(stderr.String(), maxStderrInError))

	case <-runCtx.Done():
		killGroup(cmd)
		<-waitDone // reap the child so it doesn't linger as a zombie

		if errors.Is(runCtx.Err(), context.DeadlineExceeded) && spec.Timeout > 0 {
			return "", fmt.Errorf("harness: %s timed out after %s", spec.Name, spec.Timeout)
		}
		return "", fmt.Errorf("harness: %s: %w", spec.Name, ctx.Err())
	}
}

// killGroup sends SIGKILL to cmd's entire process group. Because the child
// was started with Setpgid, its pgid equals its pid, so signalling
// -pid reaches the child and every process it spawned.
func killGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
}

// exitDesc formats err (the result of cmd.Wait on a failed process) for use
// in an error message, naming the exit code when available. A process
// killed by a signal (e.g. SIGKILL, SIGSEGV) reports ExitCode() == -1,
// which alone would read as the unhelpful "exited with code -1"; exitDesc
// detects that case and names the signal instead.
func exitDesc(err error) string {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			sig := ws.Signal()
			return fmt.Sprintf("was killed by signal %d (%s)", int(sig), sig)
		}
		return fmt.Sprintf("exited with code %d", exitErr.ExitCode())
	}
	return fmt.Sprintf("failed: %v", err)
}

// truncate trims s and, if it exceeds max bytes, cuts it to max and marks
// it as truncated.
func truncate(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "...(truncated)"
}
