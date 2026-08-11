package claudecode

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
//
// --output-format stream-json --verbose is the live-verified streaming
// invocation (see claudecode.go). --verbose is not optional decoration:
// the CLI rejects -p together with stream-json without it, so dropping it
// here would break every real invocation while the fake CLI in these tests
// happily ignored the difference.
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
	want := []string{"-p", prompt, "--output-format", "stream-json", "--verbose", "--dangerously-skip-permissions"}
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

// TestRun_StreamJSONShape is the end-to-end guard against the silent cost
// failure that switching claude-code to --output-format stream-json
// introduced.
//
// It also covers the adapter's plumbing contract — req.Stream reaches the
// ProcessSpec, and the sink receives exactly the bytes Run returns — so
// there is no separate "passes the stream through" test here.
//
// The fake CLI emits the live-verified (2026-08-11) NDJSON sequence: five
// progress events, then a final type=="result" line with the same shape the
// old single-object --output-format json printed. The test then runs the
// real extraction functions the RunAgent activity calls over Run's output.
//
// The cost assertion is the one that earns this test's keep. Before
// internal/extract learned to select the LAST type=="result" line, it read
// the FIRST JSON object — the hook_started event — which has no
// total_cost_usd, so CostUSD returned (0, false) and cost accounting plus
// budgets.cost_max_usd stopped working with no error, no log line and no
// failing test anywhere. Argv, harness and extract have to agree for a run
// to cost what it says it costs, and this is the only test that holds all
// three together.
func TestRun_StreamJSONShape(t *testing.T) {
	const sessionID = "4a64eaec-26dd-4785-ae89-318775a4b5ea"
	const wantCost = 0.66293

	resultJSON, err := json.Marshal(realWrapperFixture(`{"status":"COMPLETED","message":"ok"}`))
	if err != nil {
		t.Fatalf("marshal result event: %v", err)
	}

	lines := []string{
		`{"type":"system","subtype":"hook_started","session_id":"` + sessionID + `"}`,
		`{"type":"system","subtype":"hook_response","session_id":"` + sessionID + `"}`,
		`{"type":"system","subtype":"init","cwd":"/tmp/wt","session_id":"` + sessionID + `","tools":["Read","Edit","Bash"]}`,
		`{"type":"assistant","message":{"model":"claude-fable-5","content":[{"type":"text","text":"ok"}]},"session_id":"` + sessionID + `"}`,
		`{"type":"rate_limit_event","session_id":"` + sessionID + `"}`,
		`{"type":"system","subtype":"post_turn_summary","session_id":"` + sessionID + `"}`,
		string(resultJSON),
	}
	want := strings.Join(lines, "\n") + "\n"

	script := fmt.Sprintf("#!/bin/sh\ncat <<'STREAM_EOF'\n%sSTREAM_EOF\n", want)
	bin := writeFakeBinary(t, script)

	var sink bytes.Buffer
	h := New(bin)
	out, err := h.Run(context.Background(), harness.RunRequest{Prompt: "say ok", Stream: &sink})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if out != want {
		t.Fatalf("Run stdout = %q, want the NDJSON verbatim (%q)", out, want)
	}
	if sink.String() != want {
		t.Errorf("sink = %q, want the same bytes Run returned", sink.String())
	}

	assertExtractsEnvelope(t, out)

	if got, known := extract.CostUSD(out); got != wantCost || !known {
		t.Errorf("extract.CostUSD(NDJSON) = (%v, %v), want (%v, true) — "+
			"a (0, false) here is the silent regression: cost accounting and "+
			"budgets.cost_max_usd disabled with no error", got, known, wantCost)
	}
	if got := extract.SessionID(out); got != sessionID {
		t.Errorf("extract.SessionID(NDJSON) = %q, want %q", got, sessionID)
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
	want := []string{"-p", prompt, "--output-format", "stream-json", "--verbose", "--dangerously-skip-permissions", "--resume", sessionID}
	if len(got) != len(want) {
		t.Fatalf("argv = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("argv[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestRun_Arguments_Model asserts a non-empty Model appends exactly
// "--model <model>" after the always-on flags, and that it composes with a
// resume rather than replacing it.
func TestRun_Arguments_Model(t *testing.T) {
	base := []string{"-p", "implement fizzbuzz", "--output-format", "stream-json", "--verbose", "--dangerously-skip-permissions"}

	tests := []struct {
		name string
		req  harness.RunRequest
		want []string
	}{
		{
			name: "model only",
			req:  harness.RunRequest{Prompt: "implement fizzbuzz", Model: "opus"},
			want: append(append([]string{}, base...), "--model", "opus"),
		},
		{
			name: "model with resume",
			req:  harness.RunRequest{Prompt: "implement fizzbuzz", Model: "claude-sonnet-5", SessionID: "sess-1"},
			want: append(append([]string{}, base...), "--model", "claude-sonnet-5", "--resume", "sess-1"),
		},
		{
			// The pre-model argv, byte for byte: an empty Model must leave
			// the flag off entirely, not pass an empty value.
			name: "empty model omits the flag",
			req:  harness.RunRequest{Prompt: "implement fizzbuzz"},
			want: base,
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
