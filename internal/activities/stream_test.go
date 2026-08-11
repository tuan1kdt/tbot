package activities

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// write feeds one NDJSON line (newline-terminated, the way a CLI flushes
// it) through the tap.
func write(t *testing.T, tap *streamTap, line string) {
	t.Helper()
	n, err := tap.Write([]byte(line + "\n"))
	if err != nil || n != len(line)+1 {
		t.Fatalf("tap.Write = (%d, %v), want (%d, nil) — the tap must never report a failure", n, err, len(line)+1)
	}
}

// TestStreamDigest is one row per line shape the live-verified claude-code
// stream emits (probed 2026-08-11), plus the hostile shapes an agent can
// put on the wire. `seed`, when set, is written first, so rows can assert
// what happens to an ALREADY-SET digest — "" from the digester means "keep
// the previous line", which is a behaviour, not an absence of one.
func TestStreamDigest(t *testing.T) {
	const seedLine = `{"type":"system","subtype":"init","cwd":"/repo","tools":["Read","Edit"]}`

	tests := []struct {
		name string
		seed string
		line string
		want string
	}{
		{
			name: "system event renders type/subtype",
			line: seedLine,
			want: "system/init",
		},
		{
			name: "system event without a subtype renders the bare type",
			line: `{"type":"system"}`,
			want: "system",
		},
		{
			name: "tool_use with a file path",
			line: `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"src/foo.go","old_string":"a"}}]}}`,
			want: "Edit(src/foo.go)",
		},
		{
			name: "tool_use with a command",
			line: `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"go test ./..."}}]}}`,
			want: "Bash(go test ./...)",
		},
		{
			name: "tool_use with a pattern",
			line: `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Grep","input":{"pattern":"func Run"}}]}}`,
			want: "Grep(func Run)",
		},
		{
			name: "tool_use with no allowlisted input field still names the tool",
			line: `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"TodoWrite","input":{"todos":[{"content":"x"}]}}]}}`,
			want: "TodoWrite()",
		},
		{
			name: "a tool call outranks prose in the same message",
			line: `{"type":"assistant","message":{"content":[{"type":"text","text":"let me look"},{"type":"tool_use","name":"Read","input":{"file_path":"main.go"}}]}}`,
			want: "Read(main.go)",
		},
		{
			name: "assistant text only",
			line: `{"type":"assistant","message":{"content":[{"type":"text","text":"running the tests now"}]}}`,
			want: "running the tests now",
		},
		{
			name: "long assistant text is capped well below the digest cap",
			line: `{"type":"assistant","message":{"content":[{"type":"text","text":"` + strings.Repeat("x", 200) + `"}]}}`,
			want: strings.Repeat("x", assistantTextMaxBytes-len(ellipsis)) + ellipsis,
		},
		{
			name: "assistant text with newlines and control bytes collapses to one line",
			line: `{"type":"assistant","message":{"content":[{"type":"text","text":"line one\nline two\u0007\ttabbed"}]}}`,
			want: "line one line two tabbed",
		},
		{
			name: "result event renders type/subtype",
			line: `{"type":"result","subtype":"success","result":"ok","total_cost_usd":0.18,"is_error":false}`,
			want: "result/success",
		},
		{
			name: "cursor thinking/completed renders type/subtype",
			line: `{"type":"thinking","subtype":"completed","session_id":"s","timestamp_ms":1}`,
			want: "thinking/completed",
		},
		{
			name: "cursor thinking/delta keeps the previous digest (no thrash)",
			seed: seedLine,
			line: `{"type":"thinking","subtype":"delta","text":"Replying with exactly","session_id":"s","timestamp_ms":1}`,
			want: "system/init",
		},
		{
			name: "an unrendered event type keeps the previous digest",
			seed: seedLine,
			line: `{"type":"rate_limit_event","limit":"weekly"}`,
			want: "system/init",
		},
		{
			name: "a user event whose content is a string keeps the previous digest",
			seed: seedLine,
			// message.content is not always an array; this line fails to
			// decode, which must be indistinguishable from "nothing to say".
			line: `{"type":"user","message":{"content":"tool result text"}}`,
			want: "system/init",
		},
		{
			name: "a malformed non-JSON line keeps the previous digest",
			seed: seedLine,
			line: `Warning: could not reach the telemetry endpoint`,
			want: "system/init",
		},
		{
			name: "a pathologically long tool input is truncated to the cap",
			line: `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"` + strings.Repeat("a", 500) + `"}}]}}`,
			want: "Read(" + strings.Repeat("a", digestMaxBytes-len("Read(")-len(ellipsis)) + ellipsis,
		},
		{
			name: "an empty line changes nothing",
			seed: seedLine,
			line: ``,
			want: "system/init",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tap := &streamTap{agent: "coder"}
			if tt.seed != "" {
				write(t, tap, tt.seed)
			}
			write(t, tap, tt.line)

			got := tap.Status(0).Line
			if got != tt.want {
				t.Errorf("digest = %q, want %q", got, tt.want)
			}
			if len(got) > digestMaxBytes {
				t.Errorf("digest is %d bytes, want <= %d — the cap is the tap's job, not the caller's", len(got), digestMaxBytes)
			}
		})
	}
}

// TestStreamTap_LastCompleteLineOnly pins the "one parse per Write, no
// matter how many lines it carries" rule: a chunk holding five events
// digests only the fifth, but counts all five.
func TestStreamTap_LastCompleteLineOnly(t *testing.T) {
	tap := &streamTap{agent: "coder"}
	chunk := strings.Join([]string{
		`{"type":"system","subtype":"init"}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"a.go"}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"b.go"}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"c.go"}}]}}`,
		`{"type":"result","subtype":"success"}`,
	}, "\n") + "\n"

	if _, err := tap.Write([]byte(chunk)); err != nil {
		t.Fatalf("Write: %v", err)
	}

	st := tap.Status(90 * time.Second)
	if st.Line != "result/success" {
		t.Errorf("Line = %q, want the LAST line of the chunk (%q)", st.Line, "result/success")
	}
	if st.Events != 5 {
		t.Errorf("Events = %d, want 5 — every line counts even though only one is parsed", st.Events)
	}
	if st.Agent != "coder" || st.ElapsedSec != 90 {
		t.Errorf("Status = %+v, want Agent=coder ElapsedSec=90", st)
	}
}

// TestStreamTap_PartialLineKeepsPreviousDigest covers the chunk boundary: a
// CLI's write can end mid-object, and that fragment must neither be parsed
// nor counted as an event.
func TestStreamTap_PartialLineKeepsPreviousDigest(t *testing.T) {
	tap := &streamTap{agent: "coder"}
	write(t, tap, `{"type":"system","subtype":"init"}`)

	if _, err := tap.Write([]byte(`{"type":"assistant","message":{"conte`)); err != nil {
		t.Fatalf("Write: %v", err)
	}

	st := tap.Status(0)
	if st.Line != "system/init" {
		t.Errorf("Line = %q, want the previous digest %q — a torn line must not clear the status", st.Line, "system/init")
	}
	if st.Events != 1 {
		t.Errorf("Events = %d, want 1 — an unterminated fragment is not an event yet", st.Events)
	}

	// The rest of the object arrives next; the digest self-corrects without
	// the tap having carried the remainder.
	write(t, tap, `nt":[{"type":"tool_use","name":"Edit","input":{"file_path":"x.go"}}]}}`)
	if st := tap.Status(0); st.Line != "system/init" {
		t.Errorf("Line = %q: the spliced halves are not valid JSON on their own, so the digest must simply stay put", st.Line)
	}
	write(t, tap, `{"type":"result","subtype":"success"}`)
	if st := tap.Status(0); st.Line != "result/success" {
		t.Errorf("Line = %q, want %q — the next whole line must recover the digest", st.Line, "result/success")
	}
}

// TestStreamTap_CloseIsIdempotent fences the sync.Once: RunAgent both
// defers Close and calls it explicitly on the happy path.
func TestStreamTap_CloseIsIdempotent(t *testing.T) {
	tap := &streamTap{agent: "coder"}
	for i := 0; i < 3; i++ {
		if err := tap.Close(); err != nil {
			t.Fatalf("Close #%d = %v, want nil", i+1, err)
		}
	}
}

// TestStreamTap_ConcurrentWriteAndStatus is the -race guard on the one
// window where two goroutines really do touch a tap at once: os/exec's
// stdout copier writing while the heartbeat goroutine reads.
func TestStreamTap_ConcurrentWriteAndStatus(t *testing.T) {
	tap := &streamTap{agent: "coder"}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			_, _ = tap.Write([]byte(`{"type":"system","subtype":"init"}` + "\n"))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			_ = tap.Status(time.Duration(i) * time.Second)
		}
	}()
	wg.Wait()

	if st := tap.Status(0); st.Events != 500 {
		t.Errorf("Events = %d, want 500", st.Events)
	}
}

// TestSanitize covers the untrusted-text flattening on its own, including
// the invalid-UTF-8 case a JSON string cannot express.
func TestSanitize(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "plain text is unchanged", in: "Edit(src/foo.go)", want: "Edit(src/foo.go)"},
		{name: "newlines become one space", in: "a\n\nb", want: "a b"},
		{name: "tabs and carriage returns collapse", in: "a\t\r\n b", want: "a b"},
		{name: "control bytes are dropped", in: "a\x07\x00b", want: "ab"},
		{name: "surrounding whitespace is dropped", in: "  padded  ", want: "padded"},
		{name: "invalid UTF-8 is dropped", in: "ok\xff\xfe", want: "ok"},
		{name: "multibyte runes survive", in: "café ☕", want: "café ☕"},
		{name: "empty stays empty", in: "", want: ""},
		{name: "whitespace only collapses to empty", in: " \n\t ", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sanitize(tt.in); got != tt.want {
				t.Errorf("sanitize(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// TestTruncate pins the byte cap and, more importantly, that cutting never
// produces invalid UTF-8 — the digest ends up in a Temporal payload and a
// DOM text node.
func TestTruncate(t *testing.T) {
	tests := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{name: "short enough is untouched", in: "abc", max: 10, want: "abc"},
		{name: "exactly at the cap is untouched", in: "abcde", max: 5, want: "abcde"},
		{name: "over the cap gets an ellipsis", in: "abcdefghij", max: 6, want: "abc" + ellipsis},
		{
			name: "a cut landing mid-rune backs off to a boundary",
			// "é" is two bytes; a cut at byte 4 would split it.
			in:   "abcéxyz",
			max:  7,
			want: "abc" + ellipsis,
		},
		{name: "zero max is a no-op rather than a panic", in: "abc", max: 0, want: "abc"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := truncate(tt.in, tt.max)
			if got != tt.want {
				t.Errorf("truncate(%q, %d) = %q, want %q", tt.in, tt.max, got, tt.want)
			}
			if tt.max > 0 && len(got) > tt.max {
				t.Errorf("truncate(%q, %d) returned %d bytes", tt.in, tt.max, len(got))
			}
		})
	}
}
