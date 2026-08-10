package claudecode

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
// "claude" inside a fresh temp directory, makes it executable, and returns
// its path. Tests use this instead of the real claude CLI.
func writeFakeBinary(t *testing.T, script string) string {
	t.Helper()
	return harnesstest.WriteFakeBinary(t, "claude", script)
}

func TestName(t *testing.T) {
	h := New("irrelevant")
	if got := h.Name(); got != "claude-code" {
		t.Errorf("Name() = %q, want %q", got, "claude-code")
	}
}

func TestNew_EmptyBinaryDefaultsToPath(t *testing.T) {
	h := New("")
	if h.binary != "claude" {
		t.Errorf("New(\"\").binary = %q, want %q", h.binary, "claude")
	}
}

// realWrapperFixture returns a fixture matching the *actual, observed*
// stdout of `claude -p <prompt> --output-format json`: a flat object with
// no top-level "status" key, and a "result" field holding a plain,
// UNFENCED JSON string. This was confirmed by a live probe (see the task
// report) — verbatim (usage/modelUsage trimmed to keep the fixture
// readable; every field that matters to extraction is unchanged):
//
//	{"is_error":false,"duration_api_ms":5467,"num_turns":1,"stop_reason":"end_turn",
//	"session_id":"4a64eaec-26dd-4785-ae89-318775a4b5ea","total_cost_usd":0.66293,
//	"usage":{...},"modelUsage":{...},"permission_denials":[],
//	"terminal_reason":"completed","subtype":"success","api_error_status":null,
//	"result":"{\"status\":\"COMPLETED\",\"message\":\"ok\"}","ttft_ms":5190,
//	"type":"result","duration_ms":7120,"uuid":"ecd9ecfe-5701-4fdf-889b-a044b7fdbd66"}
func realWrapperFixture(resultEnvelope string) map[string]any {
	return map[string]any{
		"is_error":           false,
		"duration_api_ms":    5467,
		"num_turns":          1,
		"stop_reason":        "end_turn",
		"session_id":         "4a64eaec-26dd-4785-ae89-318775a4b5ea",
		"total_cost_usd":     0.66293,
		"permission_denials": []any{},
		"terminal_reason":    "completed",
		"subtype":            "success",
		"api_error_status":   nil,
		"result":             resultEnvelope,
		"ttft_ms":            5190,
		"type":               "result",
		"duration_ms":        7120,
		"uuid":               "ecd9ecfe-5701-4fdf-889b-a044b7fdbd66",
	}
}

// runSuccessFixture writes wrapper as the fake claude binary's stdout,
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

// TestRun_Success feeds the adapter the confirmed-real claude
// `--output-format json` wrapper shape: a flat object, no top-level
// "status" key, and a "result" field holding a plain, unfenced JSON string
// (see realWrapperFixture for the live-probed original this is modelled
// on). It asserts Run returns that stdout byte-for-byte, and that
// extract.Object can pull the envelope out of it — proving the real,
// observed end-to-end shape works, not a hypothetical one.
func TestRun_Success(t *testing.T) {
	envelope := `{"status":"COMPLETED","message":"ok"}`
	wrapper := realWrapperFixture(envelope)

	out, want := runSuccessFixture(t, wrapper)
	if out != want {
		t.Fatalf("Run stdout = %q, want %q", out, want)
	}

	assertExtractsEnvelope(t, out)
}

// TestRun_Success_FencedEnvelope is a defensive companion to TestRun_Success:
// it was not observed live, but extract.Object documents support for a
// fenced ```json envelope inside "result" too (some prompts or models may
// produce one), so this guards that path doesn't silently break. This is
// hypothetical coverage, not a second confirmed shape.
func TestRun_Success_FencedEnvelope(t *testing.T) {
	envelope := `{"status":"COMPLETED","message":"ok"}`
	fenced := "```json\n" + envelope + "\n```"
	wrapper := realWrapperFixture(fenced)

	out, want := runSuccessFixture(t, wrapper)
	if out != want {
		t.Fatalf("Run stdout = %q, want %q", out, want)
	}

	assertExtractsEnvelope(t, out)
}

// TestRun_Arguments asserts the adapter invokes the CLI with exactly the
// flags the brief specifies, in order, with the exact prompt text.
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
	want := []string{"-p", prompt, "--output-format", "json", "--dangerously-skip-permissions"}
	if len(got) != len(want) {
		t.Fatalf("argv = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("argv[%d] = %q, want %q", i, got[i], want[i])
		}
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

	// 1s: matches the cursor adapter's equivalent test. A shorter value
	// (previously 500ms) flakes now that this package's and cursor's
	// identical tests can race concurrently under `go test ./...` — the
	// fake script's fork+exec+"echo $$ > pidfile" sequence (which must
	// complete before the timeout fires, or there is no pid to check) loses
	// the CPU under that contention. 1s keeps comfortable headroom while
	// staying well under the "couple of seconds" test-suite budget.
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

// TestRun_Arguments_Resume asserts a non-empty SessionID appends exactly
// "--resume <id>" after the base flags, and nothing else changes.
func TestRun_Arguments_Resume(t *testing.T) {
	dir := t.TempDir()
	argvFile := filepath.Join(dir, "argv.txt")

	script := fmt.Sprintf("#!/bin/sh\nfor a in \"$@\"; do printf '%%s\\n' \"$a\"; done > %q\necho '{}'\n", argvFile)
	bin := writeFakeBinary(t, script)

	h := New(bin)
	prompt := "here is the human's answer"
	sessionID := "4a64eaec-26dd-4785-ae89-318775a4b5ea"
	if _, err := h.Run(context.Background(), harness.RunRequest{Prompt: prompt, SessionID: sessionID}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	data, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatalf("read argv file: %v", err)
	}
	got := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	want := []string{"-p", prompt, "--output-format", "json", "--dangerously-skip-permissions", "--resume", sessionID}
	if len(got) != len(want) {
		t.Fatalf("argv = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("argv[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}
