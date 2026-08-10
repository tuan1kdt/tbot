# Persistent Per-Agent Sessions Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Each agent keeps one CLI session per run; later invocations resume it with a short hardcoded follow-up message instead of re-rendering the full prompt template.

**Architecture:** Resume-based sessions (spec: `docs/superpowers/specs/2026-08-10-persistent-agent-sessions-design.md`). Every invocation stays a one-shot process in a one-shot Temporal activity; the `session_id` the CLI prints is extracted in the RunAgent activity, stored in workflow state per agent, and threaded back into the next invocation of that agent as a `--resume` flag. No config schema change: session mode self-activates when a harness's output carries `session_id`, and harnesses without one keep today's stateless behavior.

**Tech Stack:** Go 1.26.1+, Temporal Go SDK (`testsuite` for tests), stdlib only elsewhere.

## Global Constraints

- Strict one-way import layering: `config` ← everyone; `workflow` does no I/O and imports activity names only; `extract` stays stdlib-only; `harness` base package cannot import its adapter subpackages.
- Determinism in `internal/workflow`: no `time.Now()`, no goroutines, no I/O. Session IDs may only enter workflow code as activity results.
- No new dependencies.
- Activity `RetryPolicy` stays `MaximumAttempts: 3` (duplicate follow-up on retry is an accepted risk — spec decision).
- The raw output file (`<agent>-<n>.raw.json`) stays byte-for-byte harness stdout.
- Docs must keep the verified vs. unverified distinction: resume behavior is **unverified until a live dogfood run**; only wrapper `session_id` presence is verified today.
- Run the full suite with `go test ./...` (also available as `make test`); single packages with `go test ./internal/<pkg>/... -run TestName -v`.

---

### Task 1: `extract.SessionID`

**Files:**
- Modify: `internal/extract/extract.go`
- Test: `internal/extract/extract_test.go`

**Interfaces:**
- Consumes: existing unexported helpers `stripFence(string) string`, `firstBalancedObject(string) (string, error)` in the same file.
- Produces: `func SessionID(raw string) string` — returns the top-level `"session_id"` string of the first balanced JSON object in `raw`, or `""` when there is no JSON object, the key is absent, or its value is not a string. Task 5 calls this.

- [ ] **Step 1: Write the failing tests**

Append to `internal/extract/extract_test.go` (match the file's existing table-test style; it is `package extract_test`, importing `github.com/tuanla/tbot/internal/extract`):

```go
func TestSessionID(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "claude-style wrapper",
			raw:  `{"type":"result","session_id":"4a64eaec-26dd-4785-ae89-318775a4b5ea","result":"{\"status\":\"COMPLETED\"}"}`,
			want: "4a64eaec-26dd-4785-ae89-318775a4b5ea",
		},
		{
			name: "bare envelope has no session",
			raw:  `{"status":"COMPLETED","message":"ok"}`,
			want: "",
		},
		{
			name: "no JSON object at all",
			raw:  "not json",
			want: "",
		},
		{
			name: "session_id is not a string",
			raw:  `{"session_id":42,"result":"x"}`,
			want: "",
		},
		{
			name: "leading prose before wrapper",
			raw:  "some log line\n{\"session_id\":\"abc\",\"result\":\"{}\"}",
			want: "abc",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extract.SessionID(tt.raw); got != tt.want {
				t.Errorf("SessionID(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}
```

- [ ] **Step 2: Run the test to verify it fails**

Run: `go test ./internal/extract/... -run TestSessionID -v`
Expected: FAIL to compile — `undefined: extract.SessionID`

- [ ] **Step 3: Implement `SessionID`**

Append to `internal/extract/extract.go`:

```go
// SessionID returns the top-level "session_id" string of the first
// balanced JSON object in raw, or "" when there is no such object, the key
// is absent, or its value is not a string. It looks only at the outermost
// object — never inside a "result" wrapper — because the CLIs that report
// a session ID (claude, cursor-agent) put it on the wrapper itself.
func SessionID(raw string) string {
	objText, err := firstBalancedObject(stripFence(raw))
	if err != nil {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(objText), &m); err != nil {
		return ""
	}
	s, _ := m["session_id"].(string)
	return s
}
```

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/extract/... -v`
Expected: PASS (all, including pre-existing tests)

- [ ] **Step 5: Commit**

```bash
git add internal/extract/extract.go internal/extract/extract_test.go
git commit -m "feat(extract): SessionID pulls top-level session_id from CLI wrapper output"
```

---

### Task 2: `RunRequest.SessionID` + claude-code `--resume`

**Files:**
- Modify: `internal/harness/harness.go` (add field to `RunRequest`)
- Modify: `internal/harness/claudecode/claudecode.go`
- Test: `internal/harness/claudecode/claudecode_test.go`

**Interfaces:**
- Consumes: nothing new.
- Produces: `harness.RunRequest.SessionID string` — non-empty asks the harness to resume that CLI session; harnesses without session support ignore it. Tasks 3, 4, 5 rely on this exact field name.

- [ ] **Step 1: Write the failing test**

Append to `internal/harness/claudecode/claudecode_test.go` (same argv-capture pattern as the existing `TestRun_Arguments`):

```go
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
```

- [ ] **Step 2: Run the test to verify it fails**

Run: `go test ./internal/harness/claudecode/... -run TestRun_Arguments_Resume -v`
Expected: FAIL to compile — `unknown field SessionID in struct literal of type harness.RunRequest`

- [ ] **Step 3: Add the field and the flag**

In `internal/harness/harness.go`, add to `RunRequest` (after `Invocation`):

```go
	// SessionID, when non-empty, asks the harness to resume that CLI
	// session instead of starting a new one. Harnesses without session
	// support ignore it. It comes from a previous invocation's output
	// (see extract.SessionID); the workflow threads it through, so a
	// given agent converses in one session for the whole run.
	SessionID string
```

In `internal/harness/claudecode/claudecode.go`, replace the body of `Run` with:

```go
func (h *Harness) Run(ctx context.Context, req harness.RunRequest) (string, error) {
	args := []string{
		"-p", req.Prompt,
		"--output-format", "json",
		"--dangerously-skip-permissions",
	}
	if req.SessionID != "" {
		args = append(args, "--resume", req.SessionID)
	}
	spec := harness.ProcessSpec{
		Name:    h.binary,
		Args:    args,
		Dir:     req.Workdir,
		Env:     req.Env,
		Timeout: req.Timeout,
	}
	return harness.RunProcess(ctx, spec)
}
```

Also extend the `Run` doc comment: after the existing invocation line, add

```go
// When req.SessionID is non-empty it appends `--resume <session-id>`,
// continuing that existing CLI session instead of starting a new one.
// UNVERIFIED LIVE: the resume path is spec-implemented from the claude CLI
// docs but has not yet been exercised by a dogfood run (the wrapper's
// session_id field itself IS live-verified — see claudecode_test.go's
// realWrapperFixture).
```

- [ ] **Step 4: Run the package tests**

Run: `go test ./internal/harness/... -v`
Expected: PASS — including the pre-existing `TestRun_Arguments`, which proves no `--resume` appears when `SessionID` is empty.

- [ ] **Step 5: Commit**

```bash
git add internal/harness/harness.go internal/harness/claudecode/claudecode.go internal/harness/claudecode/claudecode_test.go
git commit -m "feat(harness): RunRequest.SessionID; claude-code resumes sessions via --resume"
```

---

### Task 3: cursor `--resume`

**Files:**
- Modify: `internal/harness/cursor/cursor.go`
- Test: `internal/harness/cursor/cursor_test.go`

**Interfaces:**
- Consumes: `harness.RunRequest.SessionID` (Task 2).
- Produces: nothing new for later tasks.

- [ ] **Step 1: Best-effort live flag check**

Run: `cursor-agent --help 2>&1 | grep -i resume || echo "cursor-agent unavailable"`

If cursor-agent is installed and the flag spelling differs from `--resume <id>`, use the observed spelling in Steps 2–3 and record it in the code comment. If unavailable, proceed with `--resume` and keep the UNVERIFIED wording below.

- [ ] **Step 2: Write the failing test**

Append to `internal/harness/cursor/cursor_test.go` (it has the same argv-capture pattern as claudecode's tests; its fake binary helper writes a file named `cursor-agent`). Note cursor's prompt is positional and last — `--resume` is inserted before it:

```go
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
	want := []string{"-p", "--output-format", "json", "--trust", "--force", "--resume", sessionID, prompt}
	if len(got) != len(want) {
		t.Fatalf("argv = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("argv[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}
```

- [ ] **Step 3: Run the test to verify it fails**

Run: `go test ./internal/harness/cursor/... -run TestRun_Arguments_Resume -v`
Expected: FAIL — argv mismatch (no `--resume` yet)

- [ ] **Step 4: Implement**

In `internal/harness/cursor/cursor.go`, replace the body of `Run` with:

```go
func (h *Harness) Run(ctx context.Context, req harness.RunRequest) (string, error) {
	args := []string{
		"-p",
		"--output-format", "json",
		"--trust",
		"--force",
	}
	if req.SessionID != "" {
		args = append(args, "--resume", req.SessionID)
	}
	args = append(args, req.Prompt)
	spec := harness.ProcessSpec{
		Name:    h.binary,
		Args:    args,
		Dir:     req.Workdir,
		Env:     req.Env,
		Timeout: req.Timeout,
	}
	return harness.RunProcess(ctx, spec)
}
```

Extend the `Run` doc comment:

```go
// When req.SessionID is non-empty it inserts `--resume <session-id>`
// before the positional prompt, continuing that existing session.
// UNVERIFIED LIVE: the resume path has not yet been exercised by a
// dogfood run (the wrapper's session_id field itself IS live-verified —
// see this package's doc comment).
```

- [ ] **Step 5: Run the package tests**

Run: `go test ./internal/harness/cursor/... -v`
Expected: PASS

- [ ] **Step 6: Commit**

```bash
git add internal/harness/cursor/cursor.go internal/harness/cursor/cursor_test.go
git commit -m "feat(harness): cursor resumes sessions via --resume"
```

---

### Task 4: Session-faithful mock harness

**Files:**
- Modify: `internal/harness/mock/mock.go`
- Test: `internal/harness/mock/mock_test.go`
- Modify: `internal/activities/run_agent_test.go:110-164` (`TestRunAgent_WritesRawFileAndReturnsPath` — its byte-for-byte raw-file assertion sees the new wrapper)

**Interfaces:**
- Consumes: `harness.RunRequest.SessionID` (Task 2).
- Produces: mock stdout is now a wrapper `{"result":"<envelope JSON>","session_id":"mock-session-<agent>"}`. Exported helper `func SessionID(agent string) string` returns `"mock-session-" + agent` so tests in other packages can predict it. `Run` errors when `req.SessionID` is non-empty and differs from `SessionID(req.AgentName)` — mis-threaded workflows fail loudly in every mock-driven test.

- [ ] **Step 1: Write the failing tests**

Append to `internal/harness/mock/mock_test.go`:

```go
// TestRun_WrapsEnvelopeWithSessionID asserts the mock now speaks the real
// CLIs' wrapper dialect: stdout is a JSON object whose "result" string
// holds the envelope and whose "session_id" is stable per agent.
func TestRun_WrapsEnvelopeWithSessionID(t *testing.T) {
	h := New(Script{
		"coder": {{Envelope: config.Envelope{Status: config.StatusCompleted, Message: "first"}}},
	})

	out, err := h.Run(context.Background(), harness.RunRequest{AgentName: "coder", Invocation: 0})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got := extract.SessionID(out); got != SessionID("coder") {
		t.Errorf("extract.SessionID(out) = %q, want %q", got, SessionID("coder"))
	}
	env := decodeEnvelope(t, out)
	if env.Status != config.StatusCompleted || env.Message != "first" {
		t.Errorf("envelope = %+v, want status=%s message=first", env, config.StatusCompleted)
	}
}

// TestRun_ResumeWithMatchingSessionSucceeds asserts a correctly threaded
// resume is accepted.
func TestRun_ResumeWithMatchingSessionSucceeds(t *testing.T) {
	h := New(Script{
		"coder": {
			{Envelope: config.Envelope{Status: config.StatusCompleted, Message: "first"}},
			{Envelope: config.Envelope{Status: config.StatusCompleted, Message: "second"}},
		},
	})

	out, err := h.Run(context.Background(), harness.RunRequest{
		AgentName:  "coder",
		Invocation: 1,
		SessionID:  SessionID("coder"),
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if env := decodeEnvelope(t, out); env.Message != "second" {
		t.Errorf("envelope = %+v, want message=second", env)
	}
}

// TestRun_ResumeWithWrongSessionErrors asserts a mis-threaded session ID —
// the workflow handing agent A's session to agent B — fails loudly.
func TestRun_ResumeWithWrongSessionErrors(t *testing.T) {
	h := New(Script{
		"coder": {{Envelope: config.Envelope{Status: config.StatusCompleted}}},
	})

	_, err := h.Run(context.Background(), harness.RunRequest{
		AgentName:  "coder",
		Invocation: 0,
		SessionID:  "mock-session-tester",
	})
	if err == nil {
		t.Fatal("Run: want error for mismatched session ID, got nil")
	}
	if !strings.Contains(err.Error(), "mock-session-tester") || !strings.Contains(err.Error(), SessionID("coder")) {
		t.Errorf("error %q should name both the got and want session IDs", err.Error())
	}
}
```

Add imports `strings` and `github.com/tuanla/tbot/internal/extract` to the test file. Then update the existing `decodeEnvelope` helper (mock_test.go:16) to unwrap through the wrapper, so every pre-existing test keeps working unchanged:

```go
func decodeEnvelope(t *testing.T, raw string) config.Envelope {
	t.Helper()
	obj, err := extract.Object(raw)
	if err != nil {
		t.Fatalf("extract.Object(%q): %v", raw, err)
	}
	var env config.Envelope
	if err := json.Unmarshal(obj, &env); err != nil {
		t.Fatalf("unmarshal envelope from %q: %v", raw, err)
	}
	return env
}
```

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./internal/harness/mock/... -v`
Expected: FAIL to compile — `undefined: SessionID`

- [ ] **Step 3: Implement the wrapper and the mismatch check**

In `internal/harness/mock/mock.go`:

Add after the `Script` type:

```go
// SessionID is the fixed session ID the mock reports for agent, mirroring
// how real CLIs mint one per conversation. It is exported so tests in
// other packages can predict what a correctly threaded resume must carry.
func SessionID(agent string) string { return "mock-session-" + agent }
```

In `Run`, insert the mismatch check right after the negative-invocation check:

```go
	if req.SessionID != "" && req.SessionID != SessionID(req.AgentName) {
		return "", fmt.Errorf("mock: agent %q resumed session %q, want %q — the workflow mis-threaded a session ID",
			req.AgentName, req.SessionID, SessionID(req.AgentName))
	}
```

Replace `Run`'s final marshal-and-return with the wrapper (real CLIs put the envelope in a string `result` field; extract.Object unwraps it, so ValidateOutput is unaffected):

```go
	out, err := json.Marshal(step.Envelope)
	if err != nil {
		return "", fmt.Errorf("mock: marshal envelope for agent %q: %w", req.AgentName, err)
	}
	wrapped, err := json.Marshal(struct {
		Result    string `json:"result"`
		SessionID string `json:"session_id"`
	}{Result: string(out), SessionID: SessionID(req.AgentName)})
	if err != nil {
		return "", fmt.Errorf("mock: marshal wrapper for agent %q: %w", req.AgentName, err)
	}
	return string(wrapped), nil
```

Update the `Run` doc comment's first line to: "Run selects the scripted step for req.AgentName and req.Invocation and returns its Envelope marshaled to JSON inside a `{"result": ..., "session_id": "mock-session-<agent>"}` wrapper, mirroring the real CLIs' output shape."

- [ ] **Step 4: Run mock tests**

Run: `go test ./internal/harness/mock/... -v`
Expected: PASS

- [ ] **Step 5: Fix the one downstream byte-for-byte assertion**

Run: `go test ./... 2>&1 | head -30`
Expected: exactly one failure — `TestRunAgent_WritesRawFileAndReturnsPath` in `internal/activities` (it asserts the raw file equals the bare envelope bytes).

In `internal/activities/run_agent_test.go`, replace the `wantBytes` construction at the end of `TestRunAgent_WritesRawFileAndReturnsPath` with the wrapper the mock now emits:

```go
	envBytes, err := json.Marshal(scripted)
	if err != nil {
		t.Fatalf("marshal expected envelope: %v", err)
	}
	wantBytes, err := json.Marshal(struct {
		Result    string `json:"result"`
		SessionID string `json:"session_id"`
	}{Result: string(envBytes), SessionID: mock.SessionID("coder")})
	if err != nil {
		t.Fatalf("marshal expected wrapper: %v", err)
	}
	if string(gotBytes) != string(wantBytes) {
		t.Fatalf("raw file contents = %q, want %q (byte-for-byte harness stdout)", gotBytes, wantBytes)
	}
```

- [ ] **Step 6: Run the full suite**

Run: `go test ./...`
Expected: PASS

- [ ] **Step 7: Smoke-check the mock e2e path still validates**

The examples' scripts (`examples/*.mock.json`) are unchanged — `ValidateOutput` extracts through the wrapper exactly as it does for real CLIs. Confirm by running the validate tests:

Run: `go test ./internal/activities/... -run TestValidateOutput -v`
Expected: PASS

- [ ] **Step 8: Commit**

```bash
git add internal/harness/mock/mock.go internal/harness/mock/mock_test.go internal/activities/run_agent_test.go
git commit -m "feat(mock): emit session_id wrapper and reject mis-threaded resumes"
```

---

### Task 5: RunAgent — session in/out and hardcoded follow-up messages

**Files:**
- Modify: `internal/activities/run_agent.go`
- Test: `internal/activities/run_agent_test.go`

**Interfaces:**
- Consumes: `extract.SessionID` (Task 1), `harness.RunRequest.SessionID` (Task 2).
- Produces (Task 6 relies on these exact fields):
  - `RunAgentInput.SessionID string` — non-empty means "this is a follow-up turn: skip the template, build a follow-up message, resume the session".
  - `RunAgentOutput.SessionID string` — the top-level `session_id` in the raw output, `""` if none.
  - Unexported `func followupMessage(p PromptParams) string`.

- [ ] **Step 1: Write the failing tests**

Append to `internal/activities/run_agent_test.go`. Note the follow-up test deliberately passes a **nonexistent** `PromptTemplate` path — proving follow-up turns never read the template:

```go
// followupEnv registers RunAgent with a capturing harness and returns both.
func followupEnv(t *testing.T) (*capturingHarness, *testsuite.TestActivityEnvironment, *activities.Activities) {
	t.Helper()
	h := &capturingHarness{name: "capture"}
	reg := harness.NewRegistry()
	if err := reg.Register(h); err != nil {
		t.Fatalf("register harness: %v", err)
	}
	a := activities.New(reg, t.TempDir())
	env := newTestEnv(t)
	env.RegisterActivity(a.RunAgent)
	return h, env, a
}

func TestRunAgent_FollowupSkipsTemplateAndResumesSession(t *testing.T) {
	h, env, a := followupEnv(t)

	in := activities.RunAgentInput{
		RunID:      "run-1",
		AgentName:  "coder",
		Invocation: 1,
		Harness:    "capture",
		// Deliberately unreadable: a follow-up turn must never touch the template.
		PromptTemplate: filepath.Join(t.TempDir(), "does-not-exist.md"),
		SessionID:      "sess-1",
		Params: activities.PromptParams{
			Task:        "build the thing",
			HumanAnswer: "use postgres",
		},
	}

	if _, err := env.ExecuteActivity(a.RunAgent, in); err != nil {
		t.Fatalf("ExecuteActivity: %v", err)
	}

	if h.gotRequest.SessionID != "sess-1" {
		t.Errorf("RunRequest.SessionID = %q, want %q", h.gotRequest.SessionID, "sess-1")
	}
	if !strings.Contains(h.gotPrompt, "use postgres") {
		t.Errorf("follow-up prompt %q should contain the human answer", h.gotPrompt)
	}
	if strings.Contains(h.gotPrompt, "build the thing") {
		t.Errorf("follow-up prompt %q must not repeat the task — the session already has it", h.gotPrompt)
	}
}

// TestRunAgent_FollowupPriority asserts the follow-up builder's precedence:
// ValidationError wins over everything (a validation retry keeps the turn's
// original params and only adds the error), then HumanAnswer, then
// Feedback and/or SignalPayload combined.
func TestRunAgent_FollowupPriority(t *testing.T) {
	tests := []struct {
		name        string
		params      activities.PromptParams
		wantSubstr  []string
		wantAbsent  []string
	}{
		{
			name: "validation error wins over human answer",
			params: activities.PromptParams{
				Task:            "t",
				HumanAnswer:     "the answer",
				ValidationError: "missing status field",
			},
			wantSubstr: []string{"missing status field", "corrected JSON envelope"},
			wantAbsent: []string{"the answer"},
		},
		{
			name: "human answer wins over feedback",
			params: activities.PromptParams{
				Task:        "t",
				Feedback:    "old feedback",
				HumanAnswer: "the answer",
			},
			wantSubstr: []string{"NEED_INFO", "the answer"},
			wantAbsent: []string{"old feedback"},
		},
		{
			name: "feedback and signal payload combine",
			params: activities.PromptParams{
				Task:          "t",
				Feedback:      "null pointer in parser",
				SignalPayload: "approved by CI",
			},
			wantSubstr: []string{"null pointer in parser", "approved by CI", "JSON envelope"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, env, a := followupEnv(t)
			in := activities.RunAgentInput{
				RunID:          "run-1",
				AgentName:      "coder",
				Harness:        "capture",
				PromptTemplate: filepath.Join(t.TempDir(), "does-not-exist.md"),
				SessionID:      "sess-1",
				Params:         tt.params,
			}
			if _, err := env.ExecuteActivity(a.RunAgent, in); err != nil {
				t.Fatalf("ExecuteActivity: %v", err)
			}
			for _, s := range tt.wantSubstr {
				if !strings.Contains(h.gotPrompt, s) {
					t.Errorf("follow-up %q should contain %q", h.gotPrompt, s)
				}
			}
			for _, s := range tt.wantAbsent {
				if strings.Contains(h.gotPrompt, s) {
					t.Errorf("follow-up %q must not contain %q", h.gotPrompt, s)
				}
			}
		})
	}
}

// TestRunAgent_ReturnsSessionID asserts RunAgent extracts the wrapper's
// session_id into its output, and returns "" when the output has none.
func TestRunAgent_ReturnsSessionID(t *testing.T) {
	dir := t.TempDir()
	tmplPath := writeTemplate(t, dir, "prompt.md", "Task: {{.Task}}")

	scripted := config.Envelope{Status: config.StatusCompleted, Message: "done"}
	reg := harness.NewRegistry()
	if err := reg.Register(mock.New(mock.Script{
		"coder": {{Envelope: scripted}},
	})); err != nil {
		t.Fatalf("register mock: %v", err)
	}
	a := activities.New(reg, t.TempDir())
	env := newTestEnv(t)
	env.RegisterActivity(a.RunAgent)

	val, err := env.ExecuteActivity(a.RunAgent, activities.RunAgentInput{
		RunID: "run-1", AgentName: "coder", Harness: "mock",
		PromptTemplate: tmplPath, Params: activities.PromptParams{Task: "do it"},
	})
	if err != nil {
		t.Fatalf("ExecuteActivity: %v", err)
	}
	var out activities.RunAgentOutput
	if err := val.Get(&out); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if out.SessionID != mock.SessionID("coder") {
		t.Errorf("out.SessionID = %q, want %q", out.SessionID, mock.SessionID("coder"))
	}
}

func TestRunAgent_NoSessionIDInOutputYieldsEmpty(t *testing.T) {
	dir := t.TempDir()
	tmplPath := writeTemplate(t, dir, "prompt.md", "Task: {{.Task}}")

	// capturingHarness returns a bare envelope with no wrapper — the
	// "harness without session support" case.
	h, env, a := followupEnv(t)
	_ = h

	val, err := env.ExecuteActivity(a.RunAgent, activities.RunAgentInput{
		RunID: "run-1", AgentName: "coder", Harness: "capture",
		PromptTemplate: tmplPath, Params: activities.PromptParams{Task: "do it"},
	})
	if err != nil {
		t.Fatalf("ExecuteActivity: %v", err)
	}
	var out activities.RunAgentOutput
	if err := val.Get(&out); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if out.SessionID != "" {
		t.Errorf("out.SessionID = %q, want empty for a session-less harness", out.SessionID)
	}
}
```

Add `testsuite` (`go.temporal.io/sdk/testsuite`) to the test file's imports if not already there (it is — `newTestEnv` uses it).

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./internal/activities/... -run 'TestRunAgent_Followup|TestRunAgent_ReturnsSessionID|TestRunAgent_NoSessionID' -v`
Expected: FAIL to compile — `unknown field SessionID in struct literal of type activities.RunAgentInput`

- [ ] **Step 3: Implement**

In `internal/activities/run_agent.go`:

Add to `RunAgentInput` (after `Params`):

```go
	// SessionID, when non-empty, marks this a follow-up turn: RunAgent
	// skips the prompt template entirely, builds a short hardcoded
	// follow-up message from Params (see followupMessage), and asks the
	// harness to resume this CLI session.
	SessionID string
```

Change `RunAgentOutput` to:

```go
// RunAgentOutput is the result of the RunAgent activity.
type RunAgentOutput struct {
	RawPath string // absolute path to the raw output file
	// SessionID is the top-level "session_id" in the harness's raw output,
	// "" when the harness reports none. The workflow stores it per agent
	// and threads it back in as RunAgentInput.SessionID on that agent's
	// next invocation, so the agent converses in one session per run.
	SessionID string
}
```

In `RunAgent`, replace the prompt rendering with the two-way switch, pass the session to the harness, and extract the returned session:

```go
	var prompt string
	if in.SessionID != "" {
		prompt = followupMessage(in.Params)
	} else {
		var renderErr error
		prompt, renderErr = renderPrompt(in.PromptTemplate, in.Params)
		if renderErr != nil {
			return RunAgentOutput{}, fmt.Errorf("activities: RunAgent: %w", renderErr)
		}
	}

	req := harness.RunRequest{
		Prompt:     prompt,
		Workdir:    in.Workdir,
		AgentName:  in.AgentName,
		Invocation: in.Invocation,
		SessionID:  in.SessionID,
	}
```

and at the end:

```go
	return RunAgentOutput{RawPath: rawPath, SessionID: extract.SessionID(raw)}, nil
```

Add the import `"github.com/tuanla/tbot/internal/extract"`.

Add the follow-up builder after `renderPrompt`:

```go
// followupMessage builds the hardcoded message a follow-up turn sends into
// an existing session instead of re-rendering the prompt template. The
// task is deliberately not repeated — the session already has it.
//
// Order matters: a validation retry keeps the turn's original
// Feedback/HumanAnswer in params and only adds ValidationError, so the
// error must win; HumanAnswer similarly outranks the stale Feedback it may
// accompany. Feedback and SignalPayload can genuinely co-occur (a signal
// edge threads both) and are combined.
func followupMessage(p PromptParams) string {
	if p.ValidationError != "" {
		return fmt.Sprintf("Your last response was not a valid agent envelope. Errors: %s. Respond again with only the corrected JSON envelope.", p.ValidationError)
	}
	if p.HumanAnswer != "" {
		return fmt.Sprintf("You previously responded with NEED_INFO. Here is the human's answer:\n\n%s\n\nContinue the task and finish with the same JSON envelope format as before.", p.HumanAnswer)
	}
	var b strings.Builder
	if p.Feedback != "" {
		fmt.Fprintf(&b, "Feedback on your work:\n\n%s\n\n", p.Feedback)
	}
	if p.SignalPayload != "" {
		fmt.Fprintf(&b, "An external signal arrived with this payload:\n\n%s\n\n", p.SignalPayload)
	}
	b.WriteString("Address it and finish with the same JSON envelope format as before.")
	return b.String()
}
```

Add the import `"strings"`.

- [ ] **Step 4: Run the package tests**

Run: `go test ./internal/activities/... -v`
Expected: PASS

- [ ] **Step 5: Run the full suite**

Run: `go test ./...`
Expected: PASS

- [ ] **Step 6: Commit**

```bash
git add internal/activities/run_agent.go internal/activities/run_agent_test.go
git commit -m "feat(activities): RunAgent resumes sessions with hardcoded follow-up messages"
```

---

### Task 6: Workflow session threading

**Files:**
- Modify: `internal/workflow/state.go` (add `SessionID` to `AgentState`)
- Modify: `internal/workflow/run.go:320-424` (`runAgentWithRetries`)
- Test: `internal/workflow/run_test.go`

**Interfaces:**
- Consumes: `RunAgentInput.SessionID` / `RunAgentOutput.SessionID` (Task 5).
- Produces: `AgentState.SessionID string` (also visible through the `GetState` query, so the UI sees it for free).

- [ ] **Step 1: Extend the shared test helper**

In `internal/workflow/run_test.go`, change `recordingRunAgent` (run_test.go:147-154) to also return a per-agent session ID, mimicking a session-capable harness. Existing tests don't assert `RunAgentInput.SessionID`, so they are unaffected:

```go
func recordingRunAgent(mu *sync.Mutex, calls *[]activities.RunAgentInput) func(context.Context, activities.RunAgentInput) (activities.RunAgentOutput, error) {
	return func(_ context.Context, in activities.RunAgentInput) (activities.RunAgentOutput, error) {
		mu.Lock()
		*calls = append(*calls, in)
		mu.Unlock()
		return activities.RunAgentOutput{
			RawPath:   rawPath(in.AgentName, in.Invocation),
			SessionID: "sess-" + in.AgentName,
		}, nil
	}
}
```

- [ ] **Step 2: Write the failing tests**

Append to `internal/workflow/run_test.go`:

```go
// sessionAt returns calls[i].SessionID with bounds checking, so a failed
// expectation reports which call was missing instead of panicking.
func sessionAt(t *testing.T, calls []activities.RunAgentInput, i int) string {
	t.Helper()
	if i >= len(calls) {
		t.Fatalf("want at least %d RunAgent calls, got %d", i+1, len(calls))
	}
	return calls[i].SessionID
}

// TestRun_SessionThreadsThroughCriticLoop asserts each agent's first turn
// starts fresh and every later turn of the same agent resumes the session
// its previous turn reported — the BUG_DETECTED loop simply messages the
// coder's existing session.
func TestRun_SessionThreadsThroughCriticLoop(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder":  {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
			"tester": {Harness: "mock", PromptTemplate: "tester.md", ResponseSchema: "tester.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusCompleted, To: "tester"},
			{From: "tester", On: config.StatusBugDetected, To: "coder", Loop: true},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "v1 done"}},
		rawPath("tester", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusBugDetected, Message: "null pointer"}},
		rawPath("coder", 1):  {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "v2 done"}},
		rawPath("tester", 1): {Valid: true, Envelope: config.Envelope{Status: config.StatusTested, Message: "tests pass"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})
	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("result = %+v, want COMPLETED", result)
	}

	mu.Lock()
	defer mu.Unlock()
	// Call order: coder-0, tester-0, coder-1, tester-1.
	if got := sessionAt(t, calls, 0); got != "" {
		t.Errorf("coder first turn SessionID = %q, want empty (fresh session)", got)
	}
	if got := sessionAt(t, calls, 1); got != "" {
		t.Errorf("tester first turn SessionID = %q, want empty (fresh session)", got)
	}
	if got := sessionAt(t, calls, 2); got != "sess-coder" {
		t.Errorf("coder second turn SessionID = %q, want %q (resume own session)", got, "sess-coder")
	}
	if got := sessionAt(t, calls, 3); got != "sess-tester" {
		t.Errorf("tester second turn SessionID = %q, want %q (resume own session)", got, "sess-tester")
	}

	state := mustGetState(t, env)
	if state.Agents["coder"].SessionID != "sess-coder" {
		t.Errorf("state.Agents[coder].SessionID = %q, want %q", state.Agents["coder"].SessionID, "sess-coder")
	}
}

// TestRun_NeedInfoResumeReusesSession asserts the human's answer is
// delivered into the session of the agent that asked.
func TestRun_NeedInfoResumeReusesSession(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder": {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
		},
		Edges: []config.Edge{
			{From: "coder", On: config.StatusNeedInfo, To: "human"},
		},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "10m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0): {Valid: true, Envelope: config.Envelope{Status: config.StatusNeedInfo, Message: "which db?"}},
		rawPath("coder", 1): {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
	}))

	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(workflow.HumanAnswerSignal, "use postgres")
	}, time.Minute)

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})
	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("result = %+v, want COMPLETED", result)
	}

	mu.Lock()
	defer mu.Unlock()
	if got := sessionAt(t, calls, 1); got != "sess-coder" {
		t.Errorf("resumed turn SessionID = %q, want %q", got, "sess-coder")
	}
	if calls[1].Params.HumanAnswer != "use postgres" {
		t.Errorf("resumed turn HumanAnswer = %q, want %q", calls[1].Params.HumanAnswer, "use postgres")
	}
}

// TestRun_ValidationRetryResumesSession asserts a schema-invalid response
// is corrected inside the session the failed attempt just created, not in
// a fresh one.
func TestRun_ValidationRetryResumesSession(t *testing.T) {
	env := newTestEnv(t)

	cfg := config.Config{
		Start: "coder",
		Agents: map[string]config.Agent{
			"coder": {Harness: "mock", PromptTemplate: "coder.md", ResponseSchema: "coder.json"},
		},
		Edges:   []config.Edge{},
		Budgets: config.Budgets{CriticLoopMax: 5, ValidationRetryMax: 3, NeedInfoTimeout: "1m"},
	}

	var mu sync.Mutex
	var calls []activities.RunAgentInput
	env.OnActivity(activities.RunAgentActivity, anyArg, anyArg).Return(recordingRunAgent(&mu, &calls))
	env.OnActivity(activities.ValidateOutputActivity, anyArg, anyArg).Return(scriptedValidate(t, script{
		rawPath("coder", 0): {Valid: false, Errors: []string{"missing status"}},
		rawPath("coder", 1): {Valid: true, Envelope: config.Envelope{Status: config.StatusCompleted, Message: "done"}},
	}))

	env.ExecuteWorkflow(workflow.Run, workflow.RunInput{Config: cfg, Task: "build the thing"})
	result := mustGetResult(t, env)
	if result.Outcome != workflow.OutcomeCompleted {
		t.Fatalf("result = %+v, want COMPLETED", result)
	}

	mu.Lock()
	defer mu.Unlock()
	if got := sessionAt(t, calls, 0); got != "" {
		t.Errorf("first attempt SessionID = %q, want empty", got)
	}
	if got := sessionAt(t, calls, 1); got != "sess-coder" {
		t.Errorf("validation retry SessionID = %q, want %q (resume the session the invalid attempt created)", got, "sess-coder")
	}
	if calls[1].Params.ValidationError != "missing status" {
		t.Errorf("retry ValidationError = %q, want %q", calls[1].Params.ValidationError, "missing status")
	}
}
```

- [ ] **Step 3: Run the tests to verify they fail**

Run: `go test ./internal/workflow/... -run 'TestRun_Session|TestRun_NeedInfoResume|TestRun_ValidationRetryResumes' -v`
Expected: FAIL to compile — `state.Agents["coder"].SessionID undefined` (and once that's stubbed, SessionID assertions fail with empty values)

- [ ] **Step 4: Implement**

In `internal/workflow/state.go`, add to `AgentState`:

```go
	// SessionID is the CLI session this agent's invocations converse in,
	// as reported by the harness ("" for session-less harnesses). Set from
	// RunAgentOutput.SessionID after every invocation and threaded back
	// into the next RunAgentInput for this agent, so a NEED_INFO answer, a
	// critic-loop feedback pass, or a validation retry is a follow-up
	// message in the same session rather than a fresh conversation.
	SessionID string
```

In `internal/workflow/run.go`'s `runAgentWithRetries`, two edits inside the `for` loop:

(a) Read the session into the input — the loop's opening bookkeeping already fetches `as := r.state.Agents[agent]`; capture the session before the increment writes back:

```go
	for {
		as := r.state.Agents[agent]
		inv := as.Invocations // 0-based
		as.Invocations++      // increments on EVERY RunAgent call, including validation retries
		r.state.Agents[agent] = as

		var out activities.RunAgentOutput
		runIn := activities.RunAgentInput{
			RunID:          r.runID,
			AgentName:      agent,
			Invocation:     inv,
			Harness:        agentCfg.Harness,
			PromptTemplate: agentCfg.PromptTemplate,
			Workdir:        workdir,
			Params:         params,
			SessionID:      as.SessionID,
		}
```

(b) Adopt the latest reported session immediately after the RunAgent activity succeeds (before ValidateOutput), so a validation retry resumes the session the invalid attempt created, and a CLI that mints a new ID on resume is followed rather than resumed stale. Only a non-empty report overwrites — a session-less harness never clears anything:

```go
		if err := workflow.ExecuteActivity(r.runAgentCtx, activities.RunAgentActivity, runIn).Get(r.ctx, &out); err != nil {
			return config.Envelope{}, RunResult{
				Outcome:    OutcomeFailed,
				FinalAgent: agent,
				Message:    fmt.Sprintf("agent %q: RunAgent activity failed: %v", agent, err),
			}, false
		}

		if out.SessionID != "" {
			as = r.state.Agents[agent]
			as.SessionID = out.SessionID
			r.state.Agents[agent] = as
		}
```

No other workflow changes: `loop()`, edge resolution, pauses, and budgets are untouched.

- [ ] **Step 5: Run the workflow tests**

Run: `go test ./internal/workflow/... -v`
Expected: PASS — including all pre-existing tests (they don't assert SessionID and tolerate the helper's new return value)

- [ ] **Step 6: Run the full suite**

Run: `go test ./...`
Expected: PASS

- [ ] **Step 7: Commit**

```bash
git add internal/workflow/state.go internal/workflow/run.go internal/workflow/run_test.go
git commit -m "feat(workflow): thread per-agent session IDs through every invocation"
```

---

### Task 7: End-to-end mock smoke test + docs

**Files:**
- Modify: `docs/architecture.md`
- Modify: `CLAUDE.md`

**Interfaces:** none — documentation and manual verification only.

- [ ] **Step 1: Run the three-terminal mock quickstart end to end**

Terminal 1: `make dev-server` (skip if already running)
Terminal 2: `make worker-mock MOCK_SCRIPT=examples/need-info.mock.json`
Terminal 3: `make run-example` then `make signal WORKFLOW_ID=<id> ANSWER="use postgres"`

Expected: the run completes; the worker log shows no mock session-mismatch errors (the mock now rejects mis-threaded resumes, so a clean run is a real assertion); `temporal workflow query -w <id> --type GetState` shows a non-empty `SessionID` under the agent's state.

- [ ] **Step 2: Update `docs/architecture.md`**

Add a "Per-agent sessions" subsection where agent invocation is described, containing exactly these points (adapt prose to the file's surrounding style):

- Each agent converses in one CLI session per run: first invocation creates it, later invocations resume it (`--resume <session_id>`) with a hardcoded follow-up message built in the RunAgent activity (`ValidationError` wins, then `HumanAnswer`, then `Feedback`/`SignalPayload`; the task is never repeated).
- Session mode self-activates when the harness output carries a top-level `session_id`; harnesses without one keep stateless behavior. No config knob.
- The ID flows only as activity data: `extract.SessionID` → `RunAgentOutput.SessionID` → `State.Agents[agent].SessionID` → next `RunAgentInput.SessionID` — deterministic under replay. The workflow always adopts the latest non-empty reported ID.
- Resume only works because `PrepareWorktree` keeps each agent's workdir path stable within a run (CLI sessions are scoped to the directory they were created in) — this existing property is now load-bearing.

Add to the "Known gaps" section:

- Resume is spec-implemented-but-unverified for both real harnesses until a live dogfood run exercises a NEED_INFO or critic-loop turn (wrapper `session_id` presence is verified; `--resume` behavior is not; cursor's flag spelling doubly so).
- Session files live on the worker's disk: effectively single-worker (or shared CLI state dirs); a resumed turn landing on a different worker fails loudly.
- An activity retry can deliver the same follow-up message twice into a session (accepted trade-off, `MaximumAttempts: 3` kept).
- No fallback when a session vanishes mid-run: the activity errors, Temporal retries 3×, the run FAILS.
- Session context grows over a long critic loop; per-turn cost rises. Bounded by `critic_loop_max`.

- [ ] **Step 3: Update `CLAUDE.md`**

In "Current harness status", extend the `claude-code` and `cursor` lines with: "session resume implemented, **unverified live**". In "Rules that will bite you if ignored", extend the worker/starter shared-filesystem bullet with one sentence: "Sessions tighten this further: CLI session files live on the worker's disk, so resumed turns must land on the same worker (single-worker, in practice)."

- [ ] **Step 4: Run the full suite one last time**

Run: `go test ./...`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add docs/architecture.md CLAUDE.md
git commit -m "docs: per-agent session semantics, constraints, and known gaps"
```

---

## Post-plan follow-up (not part of this plan)

A live dogfood run on claude-code and cursor exercising a NEED_INFO or critic-loop turn, then promoting the "UNVERIFIED LIVE" comments and doc lines to verified — same procedure as the 2026-08-10 cursor dogfood run.
