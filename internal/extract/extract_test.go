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

	tests := map[string]struct {
		raw  string
		want string
	}{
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

// cursorWrapper is the cursor-agent wrapper shape: camelCase usage keys and
// no cost field of any kind
// (artifacts/019fe779-a51a-75ff-aff3-670e37cf3604/coder-0.raw.json).
const cursorWrapper = `{"type":"result","subtype":"success","is_error":false,"duration_ms":432101,"duration_api_ms":430000,"result":"{\"status\":\"COMPLETED\",\"message\":\"done\"}","session_id":"ba1c0ffe-0000-4000-8000-000000000000","request_id":"req_123","usage":{"inputTokens":89042,"outputTokens":7645,"cacheReadTokens":838656,"cacheWriteTokens":0}}`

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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SessionID(tt.raw); got != tt.want {
				t.Errorf("SessionID(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}
