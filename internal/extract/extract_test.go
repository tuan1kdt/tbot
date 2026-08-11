package extract

import (
	"encoding/json"
	"strings"
	"testing"
)

// envelope builds a minimal envelope JSON string.
func envelope(status, message string) string {
	b, err := json.Marshal(map[string]any{"status": status, "message": message})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// wrap builds {"result": <inner as a JSON string>}.
func wrap(inner string) string {
	b, err := json.Marshal(map[string]string{"result": inner})
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestObject_Success(t *testing.T) {
	env := envelope("COMPLETED", "all done")

	braceMsg := envelope("COMPLETED", `here is a { in the message`)

	// done is the envelope claudeCompact (and therefore claudeStream)
	// carries in its "result" string.
	done := envelope("COMPLETED", "done")

	// fenceEvent is an assistant event whose model-authored text contains a
	// ``` fence and braces. It is the reason topLevelObject runs the line
	// scan BEFORE stripFence: strip first and everything from this fence to
	// the next one becomes "the document", discarding the result event at
	// the end of the stream entirely.
	fenceEvent := `{"type":"assistant","message":{"content":[{"type":"text","text":"here you go:\n` +
		"```" + `json\n{\"status\": \"BLOCKED\"}\n` + "```" + `"}]}}`

	// resultWithFencedEnvelope is a result event whose "result" string
	// holds a fenced envelope rather than a bare one — the stream-shaped
	// twin of the existing "wrapper whose result is a fenced envelope" row.
	resultWithFencedEnvelope := func() string {
		b, err := json.Marshal(map[string]any{
			"type":       "result",
			"subtype":    "success",
			"session_id": "abc",
			"result":     "```json\n" + done + "\n```",
		})
		if err != nil {
			panic(err)
		}
		return string(b)
	}()

	// quotedResultInProse is a single result event whose "result" string is
	// model-authored prose that happens to quote an NDJSON result line —
	// the shape that broke when the stream fast path ran at every recursion
	// level. The envelope it must still find is `done`.
	quotedResultInProse := func() string {
		prose := "Here is my envelope:\n" + done +
			"\nFor reference, claude's last stream line looks like:\n" +
			`{"type":"result","subtype":"success","is_error":true}` + "\n"
		b, err := json.Marshal(map[string]any{
			"type":           "result",
			"result":         prose,
			"total_cost_usd": 0.5,
			"session_id":     "s",
		})
		if err != nil {
			panic(err)
		}
		return string(b)
	}()

	tests := map[string]struct {
		raw  string
		want string
	}{
		"NDJSON stream unwraps the envelope from its final result event": {
			raw:  claudeStream,
			want: done,
		},
		"cursor NDJSON stream unwraps the envelope from its final result event": {
			raw:  cursorStream,
			want: done,
		},
		"pretty-printed single object is untouched by the stream fast path": {
			raw:  claudePretty,
			want: done,
		},
		"a stray fence in assistant text cannot truncate the stream": {
			raw:  fenceEvent + "\n" + claudeCompact + "\n",
			want: done,
		},
		"result event whose result string is a fenced envelope": {
			raw:  resultWithFencedEnvelope,
			want: done,
		},
		"bare envelope": {
			raw:  env,
			want: env,
		},
		"envelope inside fenced block with lang tag": {
			raw:  "```json\n" + env + "\n```",
			want: env,
		},
		"envelope inside fenced block without lang tag": {
			raw:  "```\n" + env + "\n```",
			want: env,
		},
		"envelope with leading prose": {
			raw:  "Sure thing, here is my answer:\n" + env + "\nlet me know if you need more.",
			want: env,
		},
		"wrapper with string result": {
			raw:  wrap(env),
			want: env,
		},
		"wrapper whose result is a fenced envelope": {
			raw:  wrap("```json\n" + env + "\n```"),
			want: env,
		},
		"brace inside a string value does not confuse the scanner": {
			raw:  braceMsg,
			want: braceMsg,
		},
		// REGRESSION: the NDJSON line scan must run on the outermost input
		// only. Here the agent's own prose, inside the wrapper's "result"
		// string, quotes a sample result line. Running the scan again while
		// unwrapping would select that quoted sample — an object with
		// neither "status" nor a string "result" — and turn an extraction
		// that has always worked into a hard error, which the workflow
		// answers by re-prompting the same PAID agent. Agents working on
		// this repo quote exactly this line shape.
		"inner prose quoting a result line still yields the envelope": {
			raw:  quotedResultInProse,
			want: done,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := Object(tt.raw)
			if err != nil {
				t.Fatalf("Object() error = %v", err)
			}
			var gotMap, wantMap map[string]any
			if err := json.Unmarshal(got, &gotMap); err != nil {
				t.Fatalf("result is not valid JSON: %v", err)
			}
			if err := json.Unmarshal([]byte(tt.want), &wantMap); err != nil {
				t.Fatalf("test setup: want is not valid JSON: %v", err)
			}
			if gotMap["status"] != wantMap["status"] || gotMap["message"] != wantMap["message"] {
				t.Fatalf("Object() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestObject_Errors(t *testing.T) {
	env := envelope("COMPLETED", "all done")

	// Three wrapper layers plus the final envelope needs 4 parses, one more
	// than the maxDepth(3) budget allows.
	overflow := wrap(wrap(wrap(env)))

	tests := map[string]struct {
		raw string
	}{
		"not JSON at all": {
			raw: "the agent said something but printed no JSON",
		},
		"wrapper with neither status nor string result": {
			raw: `{"foo": "bar"}`,
		},
		"wrapper result is not a string": {
			raw: `{"result": {"status": "nope, this is nested, not a string"}}`,
		},
		"unbalanced object": {
			raw: `{"status": "COMPLETED"`,
		},
		"recursion depth overflow": {
			raw: overflow,
		},
		// No result event, so this falls back to the first balanced object
		// — the hook_started event, which has neither "status" nor a string
		// "result". That is the SAME failure class a truncated
		// single-object wrapper already produced: stream support adds no
		// new error path, it just changes which object is examined.
		"stream truncated before the result event": {
			raw: claudeStreamTruncated,
		},
		// A result event can report failure. It is still selected (it is
		// the authoritative last word on the turn) and still has no
		// envelope, so extraction fails loudly rather than silently
		// reaching further back for an event that looks nicer.
		"result event reporting an execution error": {
			raw: `{"type":"result","subtype":"error_during_execution","is_error":true}`,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := Object(tt.raw)
			if err == nil {
				t.Fatalf("Object(%q) succeeded, want error", tt.raw)
			}
		})
	}
}

func TestObject_ErrorMessagesAreDescriptive(t *testing.T) {
	_, err := Object("no json here")
	if err == nil || !strings.Contains(err.Error(), "extract:") {
		t.Fatalf("expected a descriptive extract error, got %v", err)
	}
}

// Fixtures below are trimmed copies of real wrappers found in this repo's
// artifacts/ directory. The prose in "result" is shortened; every cost and
// usage key is verbatim, including the keys CostUSD deliberately ignores
// (usage, modelUsage's per-model costUSD).

// claudeCompact is the claude-code wrapper shape on one line
// (artifacts/019fe76d-b0e0-71e0-a7c7-41023ca7f2ee/coder-0.raw.json).
const claudeCompact = `{"is_error":false,"duration_api_ms":185772,"num_turns":21,"stop_reason":"end_turn","session_id":"5e309fa3-c73d-4879-9537-76aa47af2d64","total_cost_usd":1.9200180000000002,"usage":{"input_tokens":30,"cache_creation_input_tokens":39486,"cache_read_input_tokens":692998,"output_tokens":8740,"server_tool_use":{"web_search_requests":0,"web_fetch_requests":0},"service_tier":"standard","cache_creation":{"ephemeral_1h_input_tokens":39486,"ephemeral_5m_input_tokens":0},"iterations":[{"input_tokens":2,"output_tokens":438,"cache_read_input_tokens":55134,"cache_creation_input_tokens":428,"type":"message"}]},"modelUsage":{"claude-fable-5":{"inputTokens":30,"outputTokens":8740,"cacheReadInputTokens":692998,"cacheCreationInputTokens":39486,"costUSD":1.9200180000000002,"contextWindow":1000000,"maxOutputTokens":64000,"canonicalModel":"claude-fable-5","provider":"firstParty"}},"subtype":"success","result":"{\"status\":\"COMPLETED\",\"message\":\"done\"}","type":"result","duration_ms":190001,"uuid":"e7b1e0f0-0000-4000-8000-000000000000"}`

// claudePretty is the same shape as claude-code actually writes it most of
// the time: multi-line with a 2-space indent (5 of 6 claude-code artifacts
// in this repo are pretty-printed).
const claudePretty = `{
  "is_error": false,
  "duration_api_ms": 185772,
  "num_turns": 21,
  "stop_reason": "end_turn",
  "session_id": "5e309fa3-c73d-4879-9537-76aa47af2d64",
  "total_cost_usd": 1.9200180000000002,
  "usage": {
    "input_tokens": 30,
    "cache_creation_input_tokens": 39486,
    "cache_read_input_tokens": 692998,
    "output_tokens": 8740,
    "server_tool_use": {
      "web_search_requests": 0,
      "web_fetch_requests": 0
    },
    "service_tier": "standard",
    "cache_creation": {
      "ephemeral_1h_input_tokens": 39486,
      "ephemeral_5m_input_tokens": 0
    },
    "iterations": [
      {
        "input_tokens": 2,
        "output_tokens": 438,
        "cache_read_input_tokens": 55134,
        "cache_creation_input_tokens": 428,
        "type": "message"
      }
    ]
  },
  "modelUsage": {
    "claude-fable-5": {
      "inputTokens": 30,
      "outputTokens": 8740,
      "cacheReadInputTokens": 692998,
      "cacheCreationInputTokens": 39486,
      "costUSD": 1.9200180000000002,
      "contextWindow": 1000000,
      "maxOutputTokens": 64000,
      "canonicalModel": "claude-fable-5",
      "provider": "firstParty"
    }
  },
  "subtype": "success",
  "result": "{\"status\": \"COMPLETED\", \"message\": \"done\"}",
  "type": "result",
  "duration_ms": 190001
}`

// cursorWrapper is the cursor-agent terminal result-line shape: camelCase
// usage keys and no cost field of any kind
// (artifacts/019fe779-a51a-75ff-aff3-670e37cf3604/coder-0.raw.json; same
// key set on the 2026-08-11 stream-json probe's final line).
const cursorWrapper = `{"type":"result","subtype":"success","is_error":false,"duration_ms":432101,"duration_api_ms":430000,"result":"{\"status\":\"COMPLETED\",\"message\":\"done\"}","session_id":"ba1c0ffe-0000-4000-8000-000000000000","request_id":"req_123","usage":{"inputTokens":89042,"outputTokens":7645,"cacheReadTokens":838656,"cacheWriteTokens":0}}`

// claudeStreamPrefix is the event prefix claude-code prints before its
// final result line under `--output-format stream-json --verbose`.
//
// VERIFIED LIVE (2026-08-11): the type/subtype sequence and the fact that
// every event carries session_id are from a real `claude -p` probe. Payload
// fields the probe emitted but that no code here reads (timestamps, uuids,
// token counters) are trimmed for readability.
//
// These fixtures are the ONLY place in the repo where the stream shape is
// written down. If claude changes it, this is the file that must change.
const claudeStreamPrefix = `{"type":"system","subtype":"hook_started","session_id":"5e309fa3-c73d-4879-9537-76aa47af2d64"}
{"type":"system","subtype":"hook_response","session_id":"5e309fa3-c73d-4879-9537-76aa47af2d64"}
{"type":"system","subtype":"init","cwd":"/tmp/wt/coder","session_id":"5e309fa3-c73d-4879-9537-76aa47af2d64","tools":["Read","Edit","Bash"]}
{"type":"assistant","message":{"model":"claude-fable-5","content":[{"type":"text","text":"ok"}]},"session_id":"5e309fa3-c73d-4879-9537-76aa47af2d64"}
{"type":"rate_limit_event","session_id":"5e309fa3-c73d-4879-9537-76aa47af2d64"}
{"type":"system","subtype":"post_turn_summary","session_id":"5e309fa3-c73d-4879-9537-76aa47af2d64"}
`

// claudeStream is a full stream: the live-probed prefix with claudeCompact
// as its final line.
//
// Reusing claudeCompact verbatim is the point. The stream fixture and the
// single-object fixture share one source of truth, so every assertion about
// cost, session id and envelope is LITERALLY the same expected value on
// both shapes — if the two shapes ever disagree, it is the code that
// diverged, not the fixtures.
const claudeStream = claudeStreamPrefix + claudeCompact + "\n"

// claudeStreamTruncated is the same stream cut off before its result event:
// a CLI that was killed, timed out, or crashed mid-turn.
const claudeStreamTruncated = claudeStreamPrefix

// claudeStreamDivergentSessionPrefix carries session_id "aaa" on its early
// events; the result event in claudeStreamDivergentSession says "bbb". The
// real CLI has not been observed doing this — the fixture exists to prove
// SessionID reads the result event on purpose rather than getting the right
// answer by accident because every event happens to agree.
const claudeStreamDivergentSessionPrefix = `{"type":"system","subtype":"hook_started","session_id":"aaa"}
{"type":"system","subtype":"init","session_id":"aaa","tools":[]}
`

const claudeStreamDivergentSession = claudeStreamDivergentSessionPrefix +
	`{"type":"result","subtype":"success","session_id":"bbb","result":"{\"status\":\"COMPLETED\",\"message\":\"done\"}"}` + "\n"

// cursorStreamPrefix is the event prefix cursor-agent prints before its
// final result line under `--output-format stream-json` (no --verbose, no
// --stream-partial-output).
//
// VERIFIED LIVE (2026-08-11, cursor-agent 2026.08.04-aaa8809): distilled
// from docs/design/cursor-stream/transcripts/gpt-stream.stdout (model
// gpt-5.6-sol-high). Grok emits the same terminal result shape plus
// thinking/delta events; both models share one result-line key set. cwd /
// model display names are scrubbed; session_id matches cursorWrapper so
// SessionID assertions stay single-sourced.
const cursorStreamPrefix = `{"type":"system","subtype":"init","apiKeySource":"login","cwd":"/tmp/probe","session_id":"ba1c0ffe-0000-4000-8000-000000000000","model":"GPT-5.6 Sol","permissionMode":"default"}
{"type":"user","message":{"role":"user","content":[{"type":"text","text":"reply with exactly OK"}]},"session_id":"ba1c0ffe-0000-4000-8000-000000000000"}
{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"OK"}]},"session_id":"ba1c0ffe-0000-4000-8000-000000000000"}
`

// cursorStream is a full cursor NDJSON transcript ending on cursorWrapper
// (same reuse pattern as claudeStream / claudeCompact).
const cursorStream = cursorStreamPrefix + cursorWrapper + "\n"

// TestLastStreamResult pins the NDJSON detection and selection rules. The
// anti-false-positive rows matter as much as the positive ones: if a
// pretty-printed single object were ever accepted here, the fast path would
// hijack the shape the fallback already handles correctly.
func TestLastStreamResult(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    string
		wantOK  bool
		comment string
	}{
		{
			name:    "pretty-printed single object is not a stream",
			raw:     claudePretty,
			wantOK:  false,
			comment: "no single line of a pretty object is valid JSON on its own",
		},
		{
			name:   "compact single object is indistinguishable from a one-line stream",
			raw:    claudeCompact,
			want:   claudeCompact,
			wantOK: true,
		},
		{
			name:   "cursor wrapper is also a one-line type=result object",
			raw:    cursorWrapper,
			want:   cursorWrapper,
			wantOK: true,
		},
		{
			name:   "full stream selects exactly the final result line",
			raw:    claudeStream,
			want:   claudeCompact,
			wantOK: true,
		},
		{
			name:   "cursor stream selects exactly the final result line",
			raw:    cursorStream,
			want:   cursorWrapper,
			wantOK: true,
		},
		{
			name:   "two result events: the last one wins",
			raw:    `{"type":"result","n":1}` + "\n" + `{"type":"result","n":2}` + "\n",
			want:   `{"type":"result","n":2}`,
			wantOK: true,
		},
		{
			name:   "truncated stream has no result event",
			raw:    claudeStreamTruncated,
			wantOK: false,
		},
		{
			name:   "bare envelope has no type at all",
			raw:    `{"status":"COMPLETED","message":"ok"}`,
			wantOK: false,
		},
		{
			name:   "trailing comma is invalid JSON and is skipped, not fatal",
			raw:    `{"type":"result",}`,
			wantOK: false,
		},
		{
			name:   "an array is not an object",
			raw:    `[{"type":"result"}]`,
			wantOK: false,
		},
		{
			name:   "a non-string type does not match",
			raw:    `{"type":42}`,
			wantOK: false,
		},
		{
			name:   "a torn final line is skipped and the earlier result wins",
			raw:    `{"type":"result","n":1}` + "\n" + `{"type":"assis`,
			want:   `{"type":"result","n":1}`,
			wantOK: true,
		},
		{
			name:   "CRLF line endings",
			raw:    "{\"type\":\"system\"}\r\n{\"type\":\"result\",\"n\":1}\r\n",
			want:   `{"type":"result","n":1}`,
			wantOK: true,
		},
		{
			name:   "surrounding spaces are trimmed",
			raw:    "   \t" + `{"type":"result","n":1}` + "  \n",
			want:   `{"type":"result","n":1}`,
			wantOK: true,
		},
		{
			name:   "empty input",
			raw:    "",
			wantOK: false,
		},
		{
			name:   "whitespace only",
			raw:    "\n\n   \n\t\n",
			wantOK: false,
		},
		{
			name:   "prose lines around a result line still match",
			raw:    "starting up\n" + `{"type":"result","n":1}` + "\nall done\n",
			want:   `{"type":"result","n":1}`,
			wantOK: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := lastStreamResult(tt.raw)
			if ok != tt.wantOK {
				t.Fatalf("lastStreamResult() ok = %v, want %v (%s)", ok, tt.wantOK, tt.comment)
			}
			if ok && got != tt.want {
				t.Errorf("lastStreamResult() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestResultLine_CursorStream pins S4 for the probed cursor NDJSON: the
// selected line is cursorWrapper, Object unwraps its envelope, CostUSD stays
// unknown (no total_cost_usd — usage alone must not become $0.00), and
// SessionID comes from the result event.
func TestResultLine_CursorStream(t *testing.T) {
	if got := ResultLine(cursorStream); got != cursorWrapper {
		t.Fatalf("ResultLine(cursorStream) = %q, want cursorWrapper", got)
	}
	obj, err := Object(cursorStream)
	if err != nil {
		t.Fatalf("Object(cursorStream): %v", err)
	}
	if want := `{"status":"COMPLETED","message":"done"}`; string(obj) != want {
		t.Errorf("Object(cursorStream) = %s, want %s", obj, want)
	}
	if cost, known := CostUSD(cursorStream); cost != 0 || known {
		t.Errorf("CostUSD(cursorStream) = (%v, %v), want (0, false)", cost, known)
	}
	if got := SessionID(cursorStream); got != "ba1c0ffe-0000-4000-8000-000000000000" {
		t.Errorf("SessionID(cursorStream) = %q, want ba1c0ffe-…", got)
	}
}

func TestCostUSD(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		want      float64
		wantKnown bool
	}{
		{
			name:      "claude-code compact wrapper reports total_cost_usd",
			raw:       claudeCompact,
			want:      1.9200180000000002,
			wantKnown: true,
		},
		{
			name:      "claude-code pretty-printed wrapper reads the same",
			raw:       claudePretty,
			want:      1.9200180000000002,
			wantKnown: true,
		},
		{
			name: "cursor wrapper reports no cost of any kind",
			raw:  cursorWrapper,
		},
		{
			name: "cursor NDJSON stream still reports no cost (usage is not total_cost_usd)",
			raw:  cursorStream,
		},
		{
			name: "bare envelope (mock shape) reports nothing",
			raw:  `{"status":"COMPLETED","message":"ok"}`,
		},
		{
			name: "mock-style wrapper with result and session_id but no cost",
			raw:  `{"result":"{\"status\":\"COMPLETED\"}","session_id":"abc"}`,
		},
		{
			name:      "an explicit zero cost is a real reported zero",
			raw:       `{"total_cost_usd":0,"result":"{\"status\":\"COMPLETED\"}"}`,
			want:      0,
			wantKnown: true,
		},
		{
			name: "cost inside a string result is not read: only the outer object counts",
			raw:  `{"result":"{\"status\":\"COMPLETED\",\"total_cost_usd\":99}"}`,
		},
		{
			name:      "outer cost wins over a cost embedded in the result string",
			raw:       `{"result":"{\"status\":\"COMPLETED\",\"total_cost_usd\":99}","total_cost_usd":0.5}`,
			want:      0.5,
			wantKnown: true,
		},
		{
			name:      "leading prose before the wrapper is tolerated",
			raw:       "log line one\nlog line two\n" + claudeCompact,
			want:      1.9200180000000002,
			wantKnown: true,
		},
		{
			name:      "fenced wrapper is unfenced first",
			raw:       "```json\n" + claudeCompact + "\n```",
			want:      1.9200180000000002,
			wantKnown: true,
		},
		{
			name: "no JSON object at all",
			raw:  "the agent said something but printed no JSON",
		},
		{
			name: "empty input",
			raw:  "",
		},
		{
			name: "unbalanced object",
			raw:  `{"total_cost_usd":1.5`,
		},
		{
			name: "malformed JSON inside a balanced object",
			raw:  `{"total_cost_usd":}`,
		},
		{
			name: "total_cost_usd is not a number",
			raw:  `{"total_cost_usd":"1.50"}`,
		},
		{
			name: "total_cost_usd is null",
			raw:  `{"total_cost_usd":null}`,
		},

		// THE regression test for stream support. Before this package
		// selected the last result line, an NDJSON transcript read as its
		// FIRST line — {"type":"system","subtype":"hook_started",...} —
		// which carries no total_cost_usd, so this row returned (0, false):
		// cost accounting and budgets.cost_max_usd silently switched
		// themselves off the moment claude-code moved to stream-json. Note
		// the expected value is claudeCompact's, byte-identical to the
		// single-object rows above: the shape changed, the answer must not.
		{
			name:      "NDJSON stream reads cost from its final result event",
			raw:       claudeStream,
			want:      1.9200180000000002,
			wantKnown: true,
		},
		{
			name: "stream truncated before the result event reports UNKNOWN, not $0",
			raw:  claudeStreamTruncated,
		},
		{
			name:      "an explicit zero on the result event is a real reported zero",
			raw:       `{"type":"system","subtype":"init"}` + "\n" + `{"type":"result","total_cost_usd":0}` + "\n",
			want:      0,
			wantKnown: true,
		},
		{
			name: "a result event with no cost field reports nothing (no fallback to earlier events)",
			raw:  `{"type":"system","total_cost_usd":99}` + "\n" + `{"type":"result","subtype":"success"}` + "\n",
		},
		{
			// Selection is by event type, never by "first cost found":
			// a progress event carrying a cost must not outvote the
			// authoritative cumulative total on the result event.
			name:      "an earlier event's cost loses to the result event's",
			raw:       `{"type":"system","total_cost_usd":99}` + "\n" + `{"type":"result","total_cost_usd":0.5}` + "\n",
			want:      0.5,
			wantKnown: true,
		},
		{
			name:      "CRLF stream still yields the cost",
			raw:       "{\"type\":\"system\",\"subtype\":\"init\"}\r\n" + claudeCompact + "\r\n",
			want:      1.9200180000000002,
			wantKnown: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, known := CostUSD(tt.raw)
			if got != tt.want || known != tt.wantKnown {
				t.Errorf("CostUSD() = (%v, %v), want (%v, %v)", got, known, tt.want, tt.wantKnown)
			}
		})
	}
}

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
		{
			name: "full stream reads the result event's session id",
			raw:  claudeStream,
			want: "5e309fa3-c73d-4879-9537-76aa47af2d64",
		},
		{
			name: "cursor stream reads the result event's session id",
			raw:  cursorStream,
			want: "ba1c0ffe-0000-4000-8000-000000000000",
		},
		{
			// By design, not by luck: the old first-object scan would also
			// return a value here, just the wrong one.
			name: "the result event wins over divergent earlier events",
			raw:  claudeStreamDivergentSession,
			want: "bbb",
		},
		{
			// Falling back to the early events is deliberate. After a turn
			// that died before its result event, an id that pins a resume
			// to the session that just died beats no id at all.
			name: "truncated stream falls back to the earlier events' id",
			raw:  claudeStreamDivergentSessionPrefix,
			want: "aaa",
		},
		{
			name: "no session id anywhere in the stream",
			raw:  `{"type":"system","subtype":"init"}` + "\n" + `{"type":"result","subtype":"success"}` + "\n",
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SessionID(tt.raw); got != tt.want {
				t.Errorf("SessionID(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}

// TestExtractIsTotalOverGarbage is the executable form of this package's
// central promise: every entry point is a TOTAL function over arbitrary
// bytes. Nothing here may panic, CostUSD must answer "unknown" rather than
// a fabricated number, SessionID must answer "" rather than nonsense, and
// Object must return a plain error.
//
// This matters because the caller is the paid RunAgent activity: a panic
// there is an activity failure, an activity failure trips a Temporal
// RetryPolicy, and a retry re-invokes a real CLI and spends real money. A
// malformed stream file is exactly the input most likely to appear on a run
// that is ALREADY going badly, which is the worst possible moment to start
// charging for retries.
func TestExtractIsTotalOverGarbage(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"whitespace only", " \t\n\r\n  \n"},
		{"NUL bytes", "\x00\x00\x00\n\x00"},
		{"100k open braces", strings.Repeat("{", 100_000)},
		{"unbalanced object", `{"status":"COMPLETED"`},
		{"stream truncated mid-string", `{"type":"assistant","message":{"content":[{"type":"text","text":"hal`},
		{"one-megabyte single line", "{" + strings.Repeat("a", 1<<20) + "}"},
		{"deeply nested braces", strings.Repeat("{", 1000) + strings.Repeat("}", 1000)},
		{"invalid UTF-8", "\xff\xfe\xfd garbage \xc3\x28"},
		{"NDJSON of nothing but empty lines", "\n\n\n\n"},
		{"result line that is not JSON", `{"type":"result" oops}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, known := CostUSD(tt.raw); got != 0 || known {
				t.Errorf("CostUSD() = (%v, %v), want (0, false)", got, known)
			}
			if got := SessionID(tt.raw); got != "" {
				t.Errorf("SessionID() = %q, want \"\"", got)
			}
			if _, err := Object(tt.raw); err == nil {
				t.Error("Object() succeeded, want an error")
			} else if !strings.Contains(err.Error(), "extract:") {
				t.Errorf("Object() error = %v, want it to name the package", err)
			}
		})
	}
}

// FuzzExtract is the unbounded companion to TestExtractIsTotalOverGarbage:
// the table above lists the malformed inputs a human thought of, this one
// looks for the ones nobody did. Seeded with every real fixture in this
// file so the mutator starts from valid shapes and works outward.
//
// The only invariants asserted are the ones that must hold for arbitrary
// bytes: no panic, and a successful Object result really is valid JSON (a
// caller that gets nil error hands the bytes straight to json.Unmarshal).
func FuzzExtract(f *testing.F) {
	for _, seed := range []string{
		claudeCompact,
		claudePretty,
		cursorWrapper,
		claudeStream,
		claudeStreamTruncated,
		claudeStreamDivergentSession,
		cursorStream,
		"```json\n{\"status\":\"COMPLETED\"}\n```",
		"",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		CostUSD(raw)
		SessionID(raw)
		if obj, err := Object(raw); err == nil {
			if !json.Valid(obj) {
				t.Fatalf("Object() returned nil error but invalid JSON: %q", obj)
			}
		}
	})
}
