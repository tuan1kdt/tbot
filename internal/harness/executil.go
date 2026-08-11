package harness

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// maxStderrInError bounds how much stderr text a non-zero-exit error
// message includes, so a runaway or chatty CLI can't blow up log lines.
const maxStderrInError = 4096

// waitDelay bounds how long cmd.Wait may keep waiting for the child's stdout
// and stderr pipes to reach EOF after the child itself has exited.
//
// Without it, RunProcess can hang indefinitely, and it is not a theoretical
// hazard — it reproduces roughly half the time in
// TestRunProcess_TimeoutWithStreamStillKillsGroup. The chain:
//
//  1. killGroup signals the child's process group, but a kill CANNOT reach a
//     process that is not in the group when it fires. A grandchild forked at
//     the instant of the kill can be missed, and one that called setsid (any
//     daemonizing tool a coding agent shells out to) is permanently out of
//     reach.
//  2. That escapee inherited the child's fd 1 and fd 2 — os/exec's stdout and
//     stderr pipes, because cmd.Stdout/cmd.Stderr are buffers rather than
//     *os.Files.
//  3. cmd.Wait joins the copy goroutines draining those pipes, and they only
//     see EOF when EVERY write end closes. So Wait blocks on the survivor
//     forever, and `<-waitDone` below never fires.
//
// In production that is an activity stuck until the 30m StartToCloseTimeout,
// holding a worker slot, long after the CLI it was running is dead.
//
// WaitDelay is the stdlib answer (Go 1.20+): once the process has exited, Wait
// waits at most this long for the pipes, then closes them itself, joins the
// copiers and returns. The happy path never reaches the delay — a child that
// exits with no stray descendants closes its pipes immediately.
//
// 5s, not milliseconds: this must not truncate a slow-but-legitimate final
// flush, and it is only ever paid on the pathological path.
const waitDelay = 5 * time.Second

// ProcessSpec describes one child process invocation for RunProcess.
type ProcessSpec struct {
	Name    string
	Args    []string
	Dir     string        // working directory; "" = inherit
	Env     []string      // extra "KEY=value" entries appended to os.Environ()
	Stdin   string        // written to the child's stdin, then closed
	Timeout time.Duration // zero = bounded only by ctx
	// Stream, when non-nil, receives a copy of the child's stdout as it
	// arrives, in addition to the buffer RunProcess returns. See
	// RunRequest.Stream for why this is an io.Writer, and the comments in
	// RunProcess for why the delivery is genuinely incremental. stderr is
	// deliberately NOT streamed: it stays buffered so a non-zero exit can
	// still report it in one error message.
	Stream io.Writer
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
	// A process that escapes that group kill must not be able to wedge Wait
	// on the inherited stdout/stderr pipes. See waitDelay.
	cmd.WaitDelay = waitDelay

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	// Fan stdout out to the caller's sink as well as the buffer.
	//
	// Incremental delivery is free, and was always available: because
	// cmd.Stdout is not an *os.File, os/exec already allocates an os.Pipe
	// for the child and runs a copy goroutine that drains it into the
	// destination as bytes arrive. The only reason nothing was ever visible
	// before is that the destination was memory. Handing that goroutine an
	// io.MultiWriter makes every chunk it copies land in the sink at the
	// same moment it lands in the buffer.
	//
	// cmd.Wait joins that copy goroutine, so every byte has reached the
	// sink before waitDone fires — including on the timeout path:
	// killGroup closes the child's end of the pipe, the copier hits EOF and
	// returns, and only then does the <-waitDone receive below complete.
	// There is therefore no window where RunProcess returns while a write
	// to the sink is still in flight. (WaitDelay does not weaken that: when
	// it fires, Wait closes the pipes and still joins the copiers before
	// returning.)
	if spec.Stream != nil {
		cmd.Stdout = io.MultiWriter(&stdout, &nonFatalWriter{w: spec.Stream})
	}

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("harness: start %s: %w", spec.Name, err)
	}

	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()

	select {
	case err := <-waitDone:
		// ErrWaitDelay means the process itself succeeded and only its pipes
		// outlived it (see waitDelay), so the child's own output is complete
		// and in the buffer. Failing here would throw away a paid CLI
		// invocation because some descendant it spawned lingered.
		if err == nil || errors.Is(err, exec.ErrWaitDelay) {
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

// nonFatalWriter forwards to w but never reports an error, swallowing
// whatever w returns and always claiming the full write succeeded.
//
// Two separate defences, both load-bearing:
//
//  1. A stream sink is observability. A failing sink (full disk, a closed
//     file, a caller bug) must never turn a paid CLI invocation that
//     already ran to completion into a harness error — that would discard
//     real agent work and, at the activity layer, trip Temporal's
//     RetryPolicy into invoking the CLI again.
//
//  2. More subtly, an error returned to os/exec's stdout copy goroutine
//     makes it stop draining the pipe. The child then blocks on a full
//     pipe buffer and hangs — not until some quick failure, but until the
//     activity's 30m StartToCloseTimeout. Returning (len(p), nil)
//     unconditionally keeps the drain running whatever the sink does.
//
// No mutex: os/exec drives a command's stdout writer from exactly one
// goroutine.
//
// This type is deliberately kept even though a sink may separately promise
// never to fail (internal/activities' stream tap does). This one belongs to
// *any* sink RunProcess is handed, including a test's or a future caller's;
// do not delete it as redundant.
type nonFatalWriter struct {
	w io.Writer
}

// Write forwards p to the underlying writer and always reports success.
func (n *nonFatalWriter) Write(p []byte) (int, error) {
	_, _ = n.w.Write(p)
	return len(p), nil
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
