package cursor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tuanla/tbot/internal/config"
	"github.com/tuanla/tbot/internal/extract"
	"github.com/tuanla/tbot/internal/harness"
	"github.com/tuanla/tbot/internal/harness/harnesstest"
)

// writeFakeBinary writes script (a #!-prefixed shell script) to a file named
// "cursor-agent" inside a fresh temp directory, makes it executable, and
// returns its path. Tests use this instead of the real cursor-agent CLI.
func writeFakeBinary(t *testing.T, script string) string {
	t.Helper()
	return harnesstest.WriteFakeBinary(t, "cursor-agent", script)
}

func TestName(t *testing.T) {
	h := New("irrelevant")
	if got := h.Name(); got != "cursor" {
		t.Errorf("Name() = %q, want %q", got, "cursor")
	}
}

func TestNew_EmptyBinaryDefaultsToPath(t *testing.T) {
	h := New("")
	if h.binary != "cursor-agent" {
		t.Errorf("New(\"\").binary = %q, want %q", h.binary, "cursor-agent")
	}
}

// plausibleWrapperFixture returns a fixture shaped like a plausible
// `cursor-agent -p --output-format json` wrapper: a wrapper object with a
// string "result" field holding the envelope, the shape internal/extract
// documents tolerating.
//
// UNVERIFIED: this was NOT confirmed by a live probe. cursor-agent refused
// to run unauthenticated on the build machine ("Authentication required.
// Please run 'agent login' first, or set CURSOR_API_KEY environment
// variable."), and obtaining credentials was out of scope for this task (see
// the package doc comment in cursor.go). This fixture only exercises that
// extract.Object's documented "result"-wrapper tolerance keeps working for
// this adapter; it is not evidence of the real CLI's output shape. If the
// real shape differs, that surfaces as a ValidateOutput failure the
// workflow's re-prompt loop reports, not as silent corruption.
func plausibleWrapperFixture(resultEnvelope string) map[string]any {
	return map[string]any{
		"type":   "result",
		"result": resultEnvelope,
	}
}

// runSuccessFixture writes wrapper as the fake cursor-agent binary's stdout,
// invokes the adapter, and returns Run's output alongside the wrapper's
// exact expected bytes.
func runSuccessFixture(t *testing.T, wrapper map[string]any) (out, want string) {
	t.Helper()
	wrapperJSON, err := json.Marshal(wrapper)
	if err != nil {
		t.Fatalf("marshal wrapper fixture: %v", err)
	}

	script := fmt.Sprintf("#!/bin/sh\ncat <<'WRAPPER_EOF'\n%s\nWRAPPER_EOF\n", wrapperJSON)
	bin := writeFakeBinary(t, script)

	h := New(bin)
	out, err = h.Run(context.Background(), harness.RunRequest{Prompt: "say ok"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return out, string(wrapperJSON) + "\n"
}

// assertExtractsEnvelope asserts extract.Object (the real unwrapper the
// RunAgent/ValidateOutput activities use) can pull a COMPLETED/"ok"
// envelope out of raw.
func assertExtractsEnvelope(t *testing.T, raw string) {
	t.Helper()
	obj, err := extract.Object(raw)
	if err != nil {
		t.Fatalf("extract.Object(Run output): %v", err)
	}
	var env config.Envelope
	if err := json.Unmarshal(obj, &env); err != nil {
		t.Fatalf("unmarshal extracted envelope: %v", err)
	}
	if env.Status != config.StatusCompleted || env.Message != "ok" {
		t.Errorf("extracted envelope = %+v, want status=%s message=ok", env, config.StatusCompleted)
	}
}

// TestRun_Success feeds the adapter a plausible (UNVERIFIED, see
// plausibleWrapperFixture) cursor-agent `--output-format json` wrapper
// shape and asserts Run returns that stdout byte-for-byte, and that
// extract.Object can pull the envelope out of it.
func TestRun_Success(t *testing.T) {
	envelope := `{"status":"COMPLETED","message":"ok"}`
	wrapper := plausibleWrapperFixture(envelope)

	out, want := runSuccessFixture(t, wrapper)
	if out != want {
		t.Fatalf("Run stdout = %q, want %q", out, want)
	}

	assertExtractsEnvelope(t, out)
}

// TestRun_Arguments asserts the adapter invokes the CLI with exactly the
// flags the brief specifies, in order, and — critically — that the prompt
// is passed as a trailing positional argument rather than as the value of
// -p. cursor-agent's -p/--print is a boolean flag; passing the prompt as
// its value would silently send an empty prompt to the CLI.
func TestRun_Arguments(t *testing.T) {
	dir := t.TempDir()
	argvFile := filepath.Join(dir, "argv.txt")

	script := fmt.Sprintf("#!/bin/sh\nfor a in \"$@\"; do printf '%%s\\n' \"$a\"; done > %q\necho '{}'\n", argvFile)
	bin := writeFakeBinary(t, script)

	h := New(bin)
	prompt := "implement fizzbuzz and make the tests pass"
	if _, err := h.Run(context.Background(), harness.RunRequest{Prompt: prompt}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	data, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatalf("read argv file: %v", err)
	}
	got := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	want := []string{"-p", "--output-format", "json", "--trust", "--force", prompt}
	if len(got) != len(want) {
		t.Fatalf("argv = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("argv[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	// Belt-and-suspenders on the specific correction the brief calls out:
	// -p must appear on its own, immediately followed by --output-format,
	// never by the prompt text. That is what would happen if -p were
	// mistakenly treated as taking a value.
	if got[0] != "-p" {
		t.Fatalf("argv[0] = %q, want \"-p\" (boolean flag, not prompt-carrying)", got[0])
	}
	if got[1] == prompt {
		t.Fatalf("argv[1] = the prompt; -p appears to have consumed it as a value instead of it being positional")
	}
	if got[len(got)-1] != prompt {
		t.Fatalf("argv[%d] = %q, want the prompt as the last (positional) argument", len(got)-1, got[len(got)-1])
	}
}

// TestRun_Workdir asserts the child process actually runs in req.Workdir.
func TestRun_Workdir(t *testing.T) {
	dir := t.TempDir()
	pwdFile := filepath.Join(dir, "pwd.txt")
	script := fmt.Sprintf("#!/bin/sh\npwd > %q\necho '{}'\n", pwdFile)
	bin := writeFakeBinary(t, script)

	workdir := t.TempDir()
	wantWorkdir, err := filepath.EvalSymlinks(workdir)
	if err != nil {
		t.Fatalf("EvalSymlinks(workdir): %v", err)
	}

	h := New(bin)
	if _, err := h.Run(context.Background(), harness.RunRequest{Prompt: "x", Workdir: workdir}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	data, err := os.ReadFile(pwdFile)
	if err != nil {
		t.Fatalf("read pwd file: %v", err)
	}
	got := strings.TrimRight(string(data), "\n")
	gotResolved, err := filepath.EvalSymlinks(got)
	if err != nil {
		t.Fatalf("EvalSymlinks(got pwd %q): %v", got, err)
	}
	if gotResolved != wantWorkdir {
		t.Errorf("child ran in %q, want %q", gotResolved, wantWorkdir)
	}
}

// TestRun_NonZeroExit asserts a failing CLI invocation surfaces an error
// naming both the exit code and the stderr text a human would need to
// debug it.
func TestRun_NonZeroExit(t *testing.T) {
	script := "#!/bin/sh\necho 'boom: something went wrong' >&2\nexit 3\n"
	bin := writeFakeBinary(t, script)

	h := New(bin)
	_, err := h.Run(context.Background(), harness.RunRequest{Prompt: "x"})
	if err == nil {
		t.Fatal("Run: want error for non-zero exit, got nil")
	}
	msg := err.Error()
	if !strings.Contains(msg, "3") {
		t.Errorf("error %q does not mention the exit code 3", msg)
	}
	if !strings.Contains(msg, "boom: something went wrong") {
		t.Errorf("error %q does not contain the stderr text", msg)
	}
}

// TestRun_TimeoutKillsProcessGroup asserts that when the CLI runs longer
// than req.Timeout, Run returns a timeout error promptly (not by hanging
// until the fake's sleep finishes) and that the whole child process tree is
// actually dead afterward, not merely abandoned.
func TestRun_TimeoutKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid.txt")
	script := fmt.Sprintf("#!/bin/sh\necho $$ > %q\nsleep 5\n", pidFile)
	bin := writeFakeBinary(t, script)

	// 1s: shorter values (the brief's illustrative "~200ms", and even the
	// claude adapter's existing 500ms) flake when this package's and
	// claudecode's identical tests race concurrently under `go test ./...`
	// — the fake script's fork+exec+"echo $$ > pidfile" sequence (which must
	// complete before the timeout fires, or there is no pid to check) loses
	// the CPU under that contention. 1s keeps comfortable headroom while
	// staying well under the "couple of seconds" budget.
	const testTimeout = 1 * time.Second

	h := New(bin)
	start := time.Now()
	_, err := h.Run(context.Background(), harness.RunRequest{
		Prompt:  "x",
		Timeout: testTimeout,
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("Run: want timeout error, got nil")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error %q does not say the command timed out", err.Error())
	}
	if elapsed > 3*time.Second {
		t.Fatalf("Run took %v, want it to return promptly after the %v timeout", elapsed, testTimeout)
	}

	pidData, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidData)))
	if err != nil {
		t.Fatalf("parse pid %q: %v", pidData, err)
	}

	deadline := time.Now().Add(1 * time.Second)
	for {
		if killErr := syscall.Kill(pid, 0); killErr != nil {
			break // process is gone
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d is still alive after the timeout kill", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestRun_MalformedOutputSucceeds asserts Run does not try to interpret
// stdout: garbage that isn't JSON at all still comes back verbatim with no
// error. Making sense of it is ValidateOutput's job, and the workflow's
// re-prompt loop handles a bad response.
func TestRun_MalformedOutputSucceeds(t *testing.T) {
	script := "#!/bin/sh\necho 'not json at all { garbled'\n"
	bin := writeFakeBinary(t, script)

	h := New(bin)
	out, err := h.Run(context.Background(), harness.RunRequest{Prompt: "x"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := "not json at all { garbled\n"
	if out != want {
		t.Errorf("Run stdout = %q, want %q", out, want)
	}
}
