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
