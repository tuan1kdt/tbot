package cursor

import (
	"bytes"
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

// verifiedWrapperFixture returns a fixture shaped like the terminal
// `{"type":"result",…}` line of a real `cursor-agent -p --output-format
// stream-json` transcript (and of the older flat `--output-format json`
// wrapper — same key set), as confirmed by the 2026-08-11 probe (see the
// package doc and docs/design/cursor-stream/PROBE.md): a flat object with
// no top-level "status" key whose string "result" field carries the
// envelope. Values other than "result" are placeholders — the adapter and
// extract never read them (cost stays unknown: no total_cost_usd).
func verifiedWrapperFixture(resultEnvelope string) map[string]any {
	return map[string]any{
		"type":            "result",
		"subtype":         "success",
		"is_error":        false,
		"result":          resultEnvelope,
		"session_id":      "00000000-0000-0000-0000-000000000000",
		"request_id":      "00000000-0000-0000-0000-000000000000",
		"usage":           map[string]any{},
		"duration_ms":     0,
		"duration_api_ms": 0,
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

// TestRun_Success feeds the adapter the live-verified cursor-agent
// stream-json result-line shape (see verifiedWrapperFixture) and asserts
// Run returns that stdout byte-for-byte, and that extract.Object can pull
// the envelope out of it.
func TestRun_Success(t *testing.T) {
	// The live-observed result field carries free-form progress prose
	// before the envelope; extract must dig the envelope out of it.
	envelope := `{"status":"COMPLETED","message":"ok"}`
	wrapper := verifiedWrapperFixture("Reading the spec first, then implementing." + envelope)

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
//
// The "--output-format stream-json" expectation pins the post-probe argv
// (docs/design/cursor-stream/PROBE.md, 2026-08-11). It also guards against
// quietly re-adding --stream-partial-output or --verbose: neither is part
// of the flipped argv (partial is optional noise; verbose is a claude-code
// requirement cursor-agent does not share).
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
	want := []string{"-p", "--output-format", "stream-json", "--trust", "--force", prompt}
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

// TestRun_TimeoutKillsProcessGroup asserts that an aborted invocation
// returns promptly, reports a timeout as a timeout, and leaves no surviving
// child process — the CLI subtree is actually dead, not merely abandoned.
//
// It is split in two on purpose, and the split is not cosmetic. Both abort
// paths funnel through the same `case <-runCtx.Done(): killGroup(cmd)` arm
// of harness.RunProcess, so nothing is lost by driving the process-group
// half with ctx cancellation instead of req.Timeout — and a great deal is
// gained: cancelling only *after* the pid file proves the child is running
// makes the assertion causal, with no deadline for the fake's fork + exec +
// "echo $$ > pidfile" sequence to beat. The single-test version raced a 1s
// deadline and failed intermittently under `go test ./...` (the failure is
// always "read pid file: no such file or directory" — the child never got
// scheduled in time), and it got materially more likely once
// internal/harness gained its own process-spawning stream tests running
// concurrently with this package. See the mirror of this comment in
// internal/harness/executil_test.go.
func TestRun_TimeoutKillsProcessGroup(t *testing.T) {
	t.Run("abort kills the whole process group", func(t *testing.T) {
		dir := t.TempDir()
		pidFile := filepath.Join(dir, "pid.txt")
		script := fmt.Sprintf("#!/bin/sh\necho $$ > %q\nsleep 300\n", pidFile)
		bin := writeFakeBinary(t, script)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		type result struct {
			err     error
			elapsed time.Duration
		}
		done := make(chan result, 1)
		go func() {
			h := New(bin)
			start := time.Now()
			_, err := h.Run(ctx, harness.RunRequest{Prompt: "x"})
			done <- result{err, time.Since(start)}
		}()

		// Wait for proof of life rather than assuming it. The deadline is
		// generous because it bounds nothing the test is asserting — it
		// only stops a hang from becoming a hung suite.
		pid := waitForPID(t, pidFile, done)

		cancel()

		var got result
		select {
		case got = <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("Run did not return after cancellation")
		}
		if got.err == nil {
			t.Fatal("Run: want an abort error, got nil")
		}
		if got.elapsed > 20*time.Second {
			t.Errorf("Run took %v after cancellation, want a prompt return", got.elapsed)
		}

		deadline := time.Now().Add(10 * time.Second)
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

	t.Run("timeout reports as a timeout", func(t *testing.T) {
		bin := writeFakeBinary(t, "#!/bin/sh\nsleep 300\n")

		// Nothing here races the child: a slow fork only means the
		// deadline fires earlier relative to it, which is exactly the case
		// being asserted. No pid file, so no startup to lose.
		const testTimeout = 200 * time.Millisecond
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
		if elapsed > 20*time.Second {
			t.Fatalf("Run took %v, want a prompt return after the %v timeout", elapsed, testTimeout)
		}
	})
}

// waitForPID blocks until pidFile holds a parseable pid and returns it. It
// fails the test if Run returns first (nothing to kill) or if the child
// never starts at all.
func waitForPID[T any](t *testing.T, pidFile string, done <-chan T) int {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case got := <-done:
			t.Fatalf("Run returned (%+v) before the fake CLI wrote its pid file", got)
		default:
		}
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("fake CLI never wrote its pid file")
		}
		time.Sleep(5 * time.Millisecond)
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

// TestRun_PassesStreamThrough asserts a supplied sink receives the same
// bytes Run returns (the fake CLI prints one result line; a real
// stream-json transcript would fan out multiple NDJSON lines the same way).
func TestRun_PassesStreamThrough(t *testing.T) {
	envelope := `{"status":"COMPLETED","message":"ok"}`
	wrapperJSON, err := json.Marshal(verifiedWrapperFixture(envelope))
	if err != nil {
		t.Fatalf("marshal wrapper fixture: %v", err)
	}
	script := fmt.Sprintf("#!/bin/sh\ncat <<'WRAPPER_EOF'\n%s\nWRAPPER_EOF\n", wrapperJSON)
	bin := writeFakeBinary(t, script)

	var sink bytes.Buffer
	h := New(bin)
	out, err := h.Run(context.Background(), harness.RunRequest{Prompt: "say ok", Stream: &sink})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	want := string(wrapperJSON) + "\n"
	if out != want {
		t.Errorf("Run stdout = %q, want %q", out, want)
	}
	if sink.String() != want {
		t.Errorf("sink = %q, want the same bytes Run returned (%q)", sink.String(), want)
	}
}

// TestRun_StreamJSONShape feeds Run the committed 2026-08-11 grok probe
// transcript (docs/design/cursor-stream/transcripts/grok-stream.stdout),
// including thinking/delta lines the single-line stream test never sees.
// The probe's result string is prose "OK" (not an envelope) — envelope
// unwrap is covered by TestRun_Success / extract fixtures; this test holds
// argv + Run's raw stdout + sink + extract.CostUSD/SessionID/ResultLine
// together on real multi-line bytes (same rationale as claudecode's
// TestRun_StreamJSONShape: argv, harness and extract have to agree).
func TestRun_StreamJSONShape(t *testing.T) {
	const sessionID = "dc80f4dc-fb3b-4cd2-b5cb-b0d3e19228b7"
	const prompt = "reply with exactly OK"
	path := filepath.Join("..", "..", "..", "docs", "design", "cursor-stream", "transcripts", "grok-stream.stdout")
	wantBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read probe transcript: %v", err)
	}
	want := string(wantBytes)

	dir := t.TempDir()
	argvFile := filepath.Join(dir, "argv.txt")
	script := fmt.Sprintf("#!/bin/sh\nfor a in \"$@\"; do printf '%%s\\n' \"$a\"; done > %q\ncat <<'STREAM_EOF'\n%sSTREAM_EOF\n", argvFile, want)
	bin := writeFakeBinary(t, script)

	var sink bytes.Buffer
	out, err := New(bin).Run(context.Background(), harness.RunRequest{Prompt: prompt, Stream: &sink})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	argvData, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatalf("read argv file: %v", err)
	}
	gotArgv := strings.Split(strings.TrimRight(string(argvData), "\n"), "\n")
	wantArgv := []string{"-p", "--output-format", "stream-json", "--trust", "--force", prompt}
	if len(gotArgv) != len(wantArgv) {
		t.Fatalf("argv = %q, want %q", gotArgv, wantArgv)
	}
	for i := range wantArgv {
		if gotArgv[i] != wantArgv[i] {
			t.Errorf("argv[%d] = %q, want %q", i, gotArgv[i], wantArgv[i])
		}
	}

	if out != want {
		t.Fatalf("Run stdout = %q, want the probe transcript verbatim", out)
	}
	if sink.String() != want {
		t.Errorf("sink = %q, want the same bytes Run returned", sink.String())
	}
	if got, known := extract.CostUSD(out); got != 0 || known {
		t.Errorf("extract.CostUSD = (%v, %v), want (0, false) — usage must not become a fabricated $0", got, known)
	}
	if got := extract.SessionID(out); got != sessionID {
		t.Errorf("extract.SessionID = %q, want %q", got, sessionID)
	}
	lines := strings.Split(strings.TrimRight(want, "\n"), "\n")
	last := lines[len(lines)-1]
	if got := extract.ResultLine(out); got != last {
		t.Errorf("extract.ResultLine = %q, want the terminal result line %q", got, last)
	}
}

// TestRun_Arguments_Resume asserts a non-empty SessionID inserts exactly
// "--resume <id>" before the positional prompt, and nothing else changes.
func TestRun_Arguments_Resume(t *testing.T) {
	dir := t.TempDir()
	argvFile := filepath.Join(dir, "argv.txt")

	script := fmt.Sprintf("#!/bin/sh\nfor a in \"$@\"; do printf '%%s\\n' \"$a\"; done > %q\necho '{}'\n", argvFile)
	bin := writeFakeBinary(t, script)

	h := New(bin)
	prompt := "here is the reviewer's feedback"
	sessionID := "chat-1234"
	if _, err := h.Run(context.Background(), harness.RunRequest{Prompt: prompt, SessionID: sessionID}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	data, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatalf("read argv file: %v", err)
	}
	got := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	want := []string{"-p", "--output-format", "stream-json", "--trust", "--force", "--resume", sessionID, prompt}
	if len(got) != len(want) {
		t.Fatalf("argv = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("argv[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestRun_Arguments_Model asserts a non-empty Model inserts exactly
// "--model <model>" before the positional prompt, that it composes with a
// resume, and that an empty Model leaves the probed argv minus --model
// untouched (the 2026-08-11 stream-json probe always included --model).
func TestRun_Arguments_Model(t *testing.T) {
	const prompt = "implement fizzbuzz"
	base := []string{"-p", "--output-format", "stream-json", "--trust", "--force"}

	tests := []struct {
		name string
		req  harness.RunRequest
		want []string
	}{
		{
			name: "model only",
			req:  harness.RunRequest{Prompt: prompt, Model: "gpt-5"},
			want: append(append([]string{}, base...), "--model", "gpt-5", prompt),
		},
		{
			name: "model with resume",
			req:  harness.RunRequest{Prompt: prompt, Model: "sonnet-4-thinking", SessionID: "chat-1234"},
			want: append(append([]string{}, base...), "--model", "sonnet-4-thinking", "--resume", "chat-1234", prompt),
		},
		{
			name: "empty model omits the flag",
			req:  harness.RunRequest{Prompt: prompt},
			want: append(append([]string{}, base...), prompt),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			argvFile := filepath.Join(dir, "argv.txt")
			script := fmt.Sprintf("#!/bin/sh\nfor a in \"$@\"; do printf '%%s\\n' \"$a\"; done > %q\necho '{}'\n", argvFile)
			bin := writeFakeBinary(t, script)

			if _, err := New(bin).Run(context.Background(), tt.req); err != nil {
				t.Fatalf("Run: %v", err)
			}
			data, err := os.ReadFile(argvFile)
			if err != nil {
				t.Fatalf("read argv file: %v", err)
			}
			got := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
			if len(got) != len(tt.want) {
				t.Fatalf("argv = %q, want %q", got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("argv[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}
