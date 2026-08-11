package harness

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// writeFakeCLI writes script (a #!-prefixed shell script) to an executable
// file in a fresh temp dir and returns its path. This package cannot use
// internal/harness/harnesstest (that package imports nothing from here, but
// keeping the dependency one-way avoids a test-only import cycle risk), and
// the helper is three lines.
func writeFakeCLI(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fakecli")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake CLI: %v", err)
	}
	return path
}

// signalWriter closes fired on its first Write, recording what it saw. It
// lets a test observe *when* the first byte reached the sink relative to
// the child's lifetime.
type signalWriter struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	once  sync.Once
	fired chan struct{}
}

func newSignalWriter() *signalWriter {
	return &signalWriter{fired: make(chan struct{})}
}

func (s *signalWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	s.buf.Write(p)
	s.mu.Unlock()
	s.once.Do(func() { close(s.fired) })
	return len(p), nil
}

func (s *signalWriter) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// errWriter fails every Write, standing in for a full disk or a closed
// file.
type errWriter struct {
	mu sync.Mutex
	n  int
}

func (e *errWriter) Write(p []byte) (int, error) {
	e.mu.Lock()
	e.n++
	e.mu.Unlock()
	return 0, errors.New("sink is broken")
}

func (e *errWriter) calls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.n
}

// TestRunProcess_StreamReceivesOutputBeforeExit is THE test that proves the
// buffering is gone: the sink must see the child's first line while the
// child is still running, not when RunProcess finally returns.
//
// The proof is causal, not clock-based. The fake CLI prints one line, then
// blocks until the TEST creates a release file, then prints a second line
// and exits. So the child provably cannot have exited while the test is
// waiting on sink.fired — no timing assumption to flake under `-race` or a
// loaded CI box. If stdout were still fully buffered, sink.fired would
// never fire, the test would sit on its safety timeout, and the failure
// message says exactly what regressed.
//
// Before ProcessSpec.Stream existed, everything a long agent invocation
// printed stayed invisible in a bytes.Buffer for up to the activity's 30m
// StartToCloseTimeout. The most likely way to regress this is pointing
// cmd.Stdout at an *os.File: os/exec then hands that fd to the child
// directly and runs no copy goroutine at all, so no MultiWriter can see the
// bytes.
func TestRunProcess_StreamReceivesOutputBeforeExit(t *testing.T) {
	// The child blocks in `cat` on a FIFO, so releasing it is a single
	// open+close from the test — no polling loop, and no `sleep` forked
	// every few milliseconds. That matters beyond tidiness: the adapter
	// packages' timeout tests run concurrently with this one under
	// `go test ./...` and are already documented as flaking under
	// contention, so a test that idles must genuinely idle.
	release := filepath.Join(t.TempDir(), "release.fifo")
	if err := syscall.Mkfifo(release, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	bin := writeFakeCLI(t, fmt.Sprintf(
		"#!/bin/sh\necho first\ncat %q > /dev/null\necho second\n", release))

	sink := newSignalWriter()
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := RunProcess(context.Background(), ProcessSpec{Name: bin, Stream: sink})
		done <- result{out, err}
	}()

	select {
	case <-sink.fired:
		// The child is still blocked on the release file, so this write
		// necessarily happened mid-process.
	case got := <-done:
		t.Fatalf("RunProcess returned (out=%q err=%v) before the sink saw a single byte; stdout is still fully buffered", got.out, got.err)
	case <-time.After(30 * time.Second):
		t.Fatal("sink never received a write; stdout is still fully buffered")
	}

	// Opening the FIFO for writing and closing it gives the child's `cat`
	// an EOF, letting it run to completion.
	w, err := os.OpenFile(release, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open release fifo: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close release fifo: %v", err)
	}

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("RunProcess: %v", got.err)
		}
		const want = "first\nsecond\n"
		if got.out != want {
			t.Errorf("RunProcess = %q, want %q", got.out, want)
		}
		// cmd.Wait joins os/exec's copy goroutine, so by the time
		// RunProcess returns the sink has every byte too — no trailing
		// write is still in flight.
		if s := sink.String(); s != got.out {
			t.Errorf("sink got %q, want the same bytes RunProcess returned (%q)", s, got.out)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("RunProcess never returned after the child was released")
	}
}

// TestRunProcess_StreamDoesNotChangeReturn pins the "purely observational"
// promise: whatever the sink is, RunProcess returns the child's stdout
// byte-for-byte, and a non-nil sink receives exactly those same bytes.
func TestRunProcess_StreamDoesNotChangeReturn(t *testing.T) {
	tests := []struct {
		name    string
		script  string
		want    string
		useSink bool
	}{
		{
			name:   "nil sink single line",
			script: "#!/bin/sh\necho '{\"type\":\"result\"}'\n",
			want:   "{\"type\":\"result\"}\n",
		},
		{
			name:    "buffer sink single line",
			script:  "#!/bin/sh\necho '{\"type\":\"result\"}'\n",
			want:    "{\"type\":\"result\"}\n",
			useSink: true,
		},
		{
			name:    "buffer sink multi line ndjson",
			script:  "#!/bin/sh\necho '{\"type\":\"system\"}'\necho '{\"type\":\"assistant\"}'\necho '{\"type\":\"result\"}'\n",
			want:    "{\"type\":\"system\"}\n{\"type\":\"assistant\"}\n{\"type\":\"result\"}\n",
			useSink: true,
		},
		{
			name:    "buffer sink no trailing newline",
			script:  "#!/bin/sh\nprintf 'no-newline'\n",
			want:    "no-newline",
			useSink: true,
		},
		{
			name:    "buffer sink empty output",
			script:  "#!/bin/sh\nexit 0\n",
			want:    "",
			useSink: true,
		},
		{
			name:    "buffer sink non-json garbage",
			script:  "#!/bin/sh\necho 'not json at all { garbled'\n",
			want:    "not json at all { garbled\n",
			useSink: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bin := writeFakeCLI(t, tt.script)

			spec := ProcessSpec{Name: bin}
			var sink *bytes.Buffer
			if tt.useSink {
				sink = &bytes.Buffer{}
				spec.Stream = sink
			}

			out, err := RunProcess(context.Background(), spec)
			if err != nil {
				t.Fatalf("RunProcess: %v", err)
			}
			if out != tt.want {
				t.Errorf("RunProcess = %q, want %q", out, tt.want)
			}
			if sink != nil && sink.String() != tt.want {
				t.Errorf("sink = %q, want %q", sink.String(), tt.want)
			}
		})
	}
}

// TestRunProcess_FailingSinkIsNonFatal covers both halves of
// nonFatalWriter's job. The child emits ~1MB, far more than a pipe buffer
// holds, so if a sink error stopped os/exec's copy goroutine from draining,
// the child would block on a full pipe and this test would hang rather than
// fail. It must instead finish promptly, return the complete stdout, and
// report no error — a broken observability sink cannot be allowed to
// invalidate a paid CLI invocation that already succeeded.
func TestRunProcess_FailingSinkIsNonFatal(t *testing.T) {
	// 8192 lines * 64 bytes = 512KB: 8x a 64KB pipe buffer, so the child
	// must block if nobody drains, while staying cheap enough not to load
	// the box (the adapter packages' timeout tests share this machine and
	// already flake under contention). awk emits it in one fast process
	// rather than thousands of shell iterations.
	const lines = 8192
	script := fmt.Sprintf("#!/bin/sh\nawk 'BEGIN{for(i=0;i<%d;i++) print \"%s\"}'\n",
		lines, strings.Repeat("x", 63))
	bin := writeFakeCLI(t, script)

	sink := &errWriter{}
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := RunProcess(context.Background(), ProcessSpec{Name: bin, Stream: sink})
		done <- result{out, err}
	}()

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("RunProcess: %v, want nil — a failing sink must never fail the invocation", got.err)
		}
		if want := lines * 64; len(got.out) != want {
			t.Errorf("RunProcess returned %d bytes, want %d — stdout was lost", len(got.out), want)
		}
		if sink.calls() == 0 {
			t.Error("sink was never written to; the test proves nothing")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("RunProcess hung: the child is blocked on a pipe nobody is draining")
	}
}

// TestRunProcess_TimeoutWithStreamStillKillsGroup asserts the MultiWriter
// does not interfere with the abort path: RunProcess still returns
// promptly, still reports a timeout as a timeout, and the whole child
// process tree is still dead afterward.
//
// The process-group half is driven by ctx cancellation rather than
// spec.Timeout, on purpose. Both paths funnel through the same
// `case <-runCtx.Done(): killGroup(cmd)` arm, but cancelling only after the
// sink has proved the child is alive makes the assertion causal — no
// deadline for the child's fork+exec to beat. The adapter packages'
// equivalent tests do race a 1s deadline and their comments record that
// this flakes under `go test ./...` contention; adding a third such race
// here made them flake reliably, which is a real cost paid for no extra
// coverage.
//
// The waits below are safety nets that turn a hang into a readable failure,
// not assertions about speed. They used to be 30s, and that WAS too short —
// but only because it hid a real bug: about half the time the `cat` this
// script forks escaped the group kill (a kill cannot reach a process that
// joined the group after it fired), kept the inherited stderr pipe open, and
// so wedged cmd.Wait forever. RunProcess now sets cmd.WaitDelay for exactly
// that case; see waitDelay. If this subtest ever stalls again, suspect the
// same thing rather than the machine.
func TestRunProcess_TimeoutWithStreamStillKillsGroup(t *testing.T) {
	const safetyNet = 60 * time.Second
	t.Run("cancellation kills the whole process group", func(t *testing.T) {
		dir := t.TempDir()
		pidFile := filepath.Join(dir, "pid.txt")
		block := filepath.Join(dir, "block.fifo")
		if err := syscall.Mkfifo(block, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		// Write the pid, then print, then block forever on a FIFO nobody
		// ever opens for writing. Printing last means a fired sink proves
		// the pid file is already on disk.
		script := fmt.Sprintf("#!/bin/sh\necho $$ > %q\necho started\ncat %q > /dev/null\n", pidFile, block)
		bin := writeFakeCLI(t, script)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		sink := newSignalWriter()
		type result struct{ err error }
		done := make(chan result, 1)
		go func() {
			_, err := RunProcess(ctx, ProcessSpec{Name: bin, Stream: sink})
			done <- result{err}
		}()

		select {
		case <-sink.fired:
		case got := <-done:
			t.Fatalf("RunProcess returned early (err=%v) before the sink saw anything", got.err)
		case <-time.After(safetyNet):
			t.Fatal("sink never received a write")
		}

		cancel()

		var got result
		select {
		case got = <-done:
		case <-time.After(safetyNet):
			t.Fatal("RunProcess did not return after cancellation (a descendant that escaped the group kill is probably holding a pipe: see waitDelay)")
		}
		if got.err == nil {
			t.Fatal("RunProcess: want a cancellation error, got nil")
		}
		// cmd.Wait joins os/exec's copy goroutine, so everything the
		// child managed to print has reached the sink by the time
		// RunProcess returns — even when the child was killed.
		if s := sink.String(); s != "started\n" {
			t.Errorf("sink = %q, want %q: output written before the kill must still have been delivered", s, "started\n")
		}

		pidData, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("read pid file: %v", err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(pidData)))
		if err != nil {
			t.Fatalf("parse pid %q: %v", pidData, err)
		}
		// Re-signal the group on the way out. A `cat` forked at the instant
		// killGroup fired can miss it, and it blocks forever on a FIFO
		// nobody will ever open — one stray process per test run, kept alive
		// by a test that has otherwise passed.
		t.Cleanup(func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })

		deadline := time.Now().Add(safetyNet)
		for {
			if killErr := syscall.Kill(pid, 0); killErr != nil {
				break // process is gone
			}
			if time.Now().After(deadline) {
				t.Fatalf("process %d is still alive after the kill", pid)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	t.Run("timeout still reports as a timeout", func(t *testing.T) {
		bin := writeFakeCLI(t, "#!/bin/sh\nsleep 30\n")

		const testTimeout = 200 * time.Millisecond
		sink := newSignalWriter()
		start := time.Now()
		_, err := RunProcess(context.Background(), ProcessSpec{Name: bin, Timeout: testTimeout, Stream: sink})
		elapsed := time.Since(start)

		// Nothing here races the child: a slow fork only means the
		// deadline fires sooner relative to it, which is exactly the
		// case being asserted.
		if err == nil {
			t.Fatal("RunProcess: want timeout error, got nil")
		}
		if !strings.Contains(err.Error(), "timed out") {
			t.Errorf("error %q does not say the command timed out", err.Error())
		}
		if elapsed > 20*time.Second {
			t.Fatalf("RunProcess took %v, want a prompt return after the %v timeout", elapsed, testTimeout)
		}
	})
}

// TestRunProcess_SurvivingGrandchildDoesNotWedgeWait pins the WaitDelay
// contract, which is the difference between "the CLI is done" and "this
// activity is stuck for 30 minutes".
//
// The script leaves a background `sleep` holding the stdout and stderr pipes
// it inherited, then exits — the shape of any coding agent that shells out to
// something that daemonizes, and the shape of the grandchild that escapes
// killGroup's process-group kill. os/exec's copy goroutines only see EOF when
// every write end closes, and cmd.Wait joins those goroutines, so without
// cmd.WaitDelay this call blocks for as long as the stray process lives.
//
// The assertion is therefore "returns well before the stray exits", with the
// stray outliving waitDelay by enough that a regression cannot pass by luck.
func TestRunProcess_SurvivingGrandchildDoesNotWedgeWait(t *testing.T) {
	const strayLifetime = 60 // seconds; must comfortably exceed waitDelay
	bin := writeFakeCLI(t, fmt.Sprintf("#!/bin/sh\nsleep %d &\necho done\n", strayLifetime))

	var sink bytes.Buffer
	start := time.Now()
	out, err := RunProcess(context.Background(), ProcessSpec{Name: bin, Stream: &sink})
	elapsed := time.Since(start)

	// A process that exited 0 and merely left a descendant behind ran fine.
	// Reporting an error here would discard a paid CLI invocation.
	if err != nil {
		t.Fatalf("RunProcess: %v, want nil — the child exited 0; only a descendant lingered", err)
	}
	if out != "done\n" {
		t.Errorf("RunProcess = %q, want %q", out, "done\n")
	}
	if sink.String() != out {
		t.Errorf("sink = %q, want %q", sink.String(), out)
	}
	if elapsed > (strayLifetime/2)*time.Second {
		t.Errorf("RunProcess took %v: it waited on the stray process instead of capping the wait at %v", elapsed, waitDelay)
	}
}

// TestNonFatalWriter asserts the wrapper's contract directly: it always
// reports the full write as successful, whatever the underlying writer
// says, and it forwards the bytes when it can.
func TestNonFatalWriter(t *testing.T) {
	t.Run("forwards on success", func(t *testing.T) {
		var buf bytes.Buffer
		w := &nonFatalWriter{w: &buf}
		n, err := w.Write([]byte("hello"))
		if n != 5 || err != nil {
			t.Errorf("Write = (%d, %v), want (5, nil)", n, err)
		}
		if buf.String() != "hello" {
			t.Errorf("underlying = %q, want %q", buf.String(), "hello")
		}
	})

	t.Run("swallows errors", func(t *testing.T) {
		w := &nonFatalWriter{w: &errWriter{}}
		n, err := w.Write([]byte("hello"))
		if n != 5 || err != nil {
			t.Errorf("Write = (%d, %v), want (5, nil) — a sink error must never propagate", n, err)
		}
		// Still accepting writes after a failure keeps os/exec's copy
		// goroutine draining the pipe.
		if n, err := w.Write([]byte("more")); n != 4 || err != nil {
			t.Errorf("second Write = (%d, %v), want (4, nil)", n, err)
		}
	})
}
