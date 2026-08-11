package activities

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// AgentHeartbeat is the details payload RunAgent attaches to every activity
// heartbeat while a harness runs. internal/ui decodes it out of
// DescribeWorkflowExecution's PendingActivities[].HeartbeatDetails and
// renders it as a one-line "what is this agent doing right now" status.
//
// It is exported for that reason only. The import edge is one-way and
// acyclic: internal/ui imports internal/activities, never the reverse.
//
// It stays SMALL on purpose. Heartbeat details land in Temporal's mutable
// state for the activity, are re-sent on every heartbeat, and come back on
// every DescribeWorkflowExecution — so this carries a handful of scalar
// fields and never the transcript, the last assistant message, or any
// accumulated text. The stream file
// (<ArtifactsDir>/<RunID>/<agent>-<invocation>.stream.jsonl) is where the
// full output lives; this is a pointer to "still alive, doing X".
//
// It is also NOT a stream. Temporal's activity task handler throttles
// heartbeats to ~80% of the HeartbeatTimeout (1m, set in
// internal/workflow/run.go), so however often RunAgent records one, the
// server sees roughly one every ~48s. Read every field below as "as of the
// last heartbeat that got through", not "now".
//
// Agent is the config agent key ("coder"). It MUST be carried here rather
// than derived by the reader from Temporal's PendingActivityInfo: the
// ActivityId is a sequence number and the ActivityType is just "RunAgent",
// so with a fan-out in flight there is no other way to tell N identical
// pending activities apart.
type AgentHeartbeat struct {
	Agent      string // config agent key, e.g. "coder"
	Line       string // one short digested line, <= digestMaxBytes, sanitized
	Events     int    // stream lines seen so far this invocation
	ElapsedSec int    // seconds since the harness invocation started
}

const (
	// digestMaxBytes caps AgentHeartbeat.Line, INCLUDING the ellipsis a
	// truncation adds. Enforced inside the tap (see streamTap.Write), never
	// left to callers: everything rendered here is model-authored, untrusted
	// output, and an uncapped field would put an agent-chosen number of
	// bytes into Temporal mutable state on every heartbeat.
	digestMaxBytes = 120
	// assistantTextMaxBytes caps the plain-prose case. A status line wants a
	// glance of what the model said, not the paragraph.
	assistantTextMaxBytes = 60
	// ellipsis marks a truncation. ASCII on purpose — this value is read in
	// a browser, a terminal and a log line, and it must survive all three.
	ellipsis = "..."
)

// streamTap is the io.Writer RunAgent hands the harness as its stdout sink.
// It does two jobs at once, on the bytes as they arrive:
//
//  1. writes them verbatim to the run's .stream.jsonl artifact, so the UI
//     can tail the file while the agent is still working; and
//  2. digests the newest complete NDJSON line into a one-line status for
//     the activity heartbeat.
//
// Concurrency invariant (see startHeartbeat's comment for the full
// argument): exactly two goroutines touch a tap — the single os/exec stdout
// copier calling Write, and the heartbeat goroutine calling Status. The
// writer is joined (by cmd.Wait, inside harness.RunProcess) before Close
// runs; the heartbeat goroutine deliberately is NOT, so Status must never
// touch f — only mu-guarded fields. mu guards only events/digest; a plain
// sync.Mutex (matching the schema cache in activities.go) rather than
// atomics because it guards a two-field update read once every 30s.
type streamTap struct {
	// f is the .stream.jsonl artifact. Nil is allowed and means "digest
	// only, write nowhere" — tests build file-less taps, and it keeps a
	// future caller that only wants the heartbeat from needing a temp file.
	f     *os.File
	agent string

	mu     sync.Mutex
	events int
	digest string

	// closeOnce lets RunAgent both `defer tap.Close()` (so a panic or an
	// early return still releases the fd) and close explicitly on the happy
	// path (so the UI sees the final file size immediately) without
	// double-closing the fd.
	closeOnce sync.Once
}

// Write records p to the stream file and updates the heartbeat digest.
//
// It ALWAYS returns (len(p), nil), whatever the file does. Two reasons, and
// both are load-bearing:
//
//   - the sink is observability layered onto a paid CLI invocation. A full
//     disk must not turn an agent turn that already ran into an activity
//     error, which Temporal's RetryPolicy would answer by re-invoking — and
//     re-paying for — the CLI.
//   - os/exec's stdout copier stops draining the pipe on a write error, so
//     the child would then block on a full pipe until the activity's 30m
//     StartToCloseTimeout. A failing sink must never be able to hang a run.
//
// (harness.nonFatalWriter enforces the same rule one layer down, for ANY
// sink. Both are deliberate; neither is redundant with the other.)
//
// The file write happens first and outside the lock: it is the only writer,
// and disk latency must not sit in the heartbeat's critical path.
func (t *streamTap) Write(p []byte) (int, error) {
	if t.f != nil {
		_, _ = t.f.Write(p)
	}

	// Parse outside the lock — it touches no shared state, and the lock
	// then covers only the two-field update.
	newDigest := ""
	if line, ok := lastCompleteLine(p); ok {
		var ev streamEvent
		if err := json.Unmarshal(line, &ev); err == nil {
			newDigest = truncate(sanitize(digestEvent(ev)), digestMaxBytes)
		}
	}

	t.mu.Lock()
	t.events += bytes.Count(p, []byte{'\n'})
	if newDigest != "" {
		t.digest = newDigest
	}
	t.mu.Unlock()
	return len(p), nil
}

// Status snapshots the tap as a heartbeat payload. elapsed is measured by
// the caller (RunAgent starts its clock just before invoking the harness);
// the tap deliberately keeps no clock of its own, so nothing here depends on
// when Write happened to run.
func (t *streamTap) Status(elapsed time.Duration) AgentHeartbeat {
	t.mu.Lock()
	defer t.mu.Unlock()
	return AgentHeartbeat{
		Agent:      t.agent,
		Line:       t.digest,
		Events:     t.events,
		ElapsedSec: int(elapsed.Seconds()),
	}
}

// Close closes the stream file. Safe to call any number of times; only the
// first call touches the fd.
func (t *streamTap) Close() error {
	var err error
	t.closeOnce.Do(func() {
		if t.f != nil {
			err = t.f.Close()
		}
	})
	return err
}

// lastCompleteLine returns the LAST newline-terminated line in p, trimmed.
//
// It allocates nothing per line: two backward scans pick the candidate out
// of p, so one Write costs at most one json.Unmarshal no matter how many
// lines the chunk carries. In practice a CLI line-flushes and one Write is
// one line; the loop-free form is for the case where it does not.
//
// Anything after the final newline is a partial line and is ignored — a
// chunk boundary can split a JSON object anywhere. Carrying the remainder
// forward was considered and rejected: it is extra state, and unbounded
// state at that (a "line" is as long as the agent's output makes it), in
// exchange for correcting a status line that refreshes about every 48s and
// that the very next chunk fixes anyway.
func lastCompleteLine(p []byte) ([]byte, bool) {
	end := bytes.LastIndexByte(p, '\n')
	if end < 0 {
		return nil, false
	}
	start := bytes.LastIndexByte(p[:end], '\n') + 1 // -1 + 1 == 0 when there is no earlier newline
	line := bytes.TrimSpace(p[start:end])           // also absorbs a CRLF '\r'
	if len(line) == 0 {
		return nil, false
	}
	return line, true
}

// streamEvent is the minimal view of one stream-json line that the digest
// needs (claude-code and cursor; both verified live 2026-08-11). The full
// shape is much larger; decoding only these fields keeps the untrusted
// payload from turning into allocations, and means an added upstream field
// cannot break the digest.
//
// The input allowlist is deliberately three fields. Rendering the whole
// input object is how a one-line status becomes a 40KB status.
//
// A line whose shape does not fit this struct (a `user` event, whose
// message.content is sometimes a plain string, is the common case) fails to
// unmarshal and simply leaves the digest alone — the same outcome as an
// event type we do not render.
type streamEvent struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Message struct {
		Content []struct {
			Type  string `json:"type"`
			Name  string `json:"name"`
			Text  string `json:"text"`
			Input struct {
				FilePath string `json:"file_path"`
				Command  string `json:"command"`
				Pattern  string `json:"pattern"`
			} `json:"input"`
		} `json:"content"`
	} `json:"message"`
}

// digestEvent renders one stream event as a status line, or "" for events
// worth no line at all — "" means KEEP THE PREVIOUS DIGEST, which is what
// makes a burst of uninteresting events leave a useful line on screen.
//
// Shapes handled here:
//   - claude-code `--output-format stream-json --verbose` (probed 2026-08-11):
//     system/<subtype>, assistant (content blocks including tool_use),
//     result/<subtype>
//   - cursor `--output-format stream-json` (probed 2026-08-11,
//     docs/design/cursor-stream/PROBE.md): on the trivial-prompt text-only
//     turns that were probed — system/init, assistant text content,
//     result/success, plus thinking/completed. thinking/delta is
//     deliberately ignored (returns "") so a burst of deltas does not thrash
//     the ~48s heartbeat status line (deltas arrive on the shipped argv
//     without --stream-partial-output; see transcripts/grok-stream.stdout).
//     Cursor's tool-call event/block names and input keys are UNPROBED —
//     the probe prompt was "reply with exactly OK", so parity with
//     claude-code's tool_use vocabulary is not claimed here.
//
// Events like rate_limit_event and user fall through to "".
func digestEvent(ev streamEvent) string {
	switch ev.Type {
	case "assistant":
		// A tool call is the most informative thing an assistant turn can
		// contain, so it outranks any prose in the same message.
		for _, c := range ev.Message.Content {
			if c.Type == "tool_use" {
				return c.Name + "(" + firstNonEmpty(c.Input.FilePath, c.Input.Command, c.Input.Pattern) + ")"
			}
		}
		for _, c := range ev.Message.Content {
			if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
				return truncate(c.Text, assistantTextMaxBytes)
			}
		}
		return ""
	case "system", "result":
		return withSubtype(ev.Type, ev.Subtype)
	case "thinking":
		// Only the coarse completed event; deltas would thrash the digest.
		if ev.Subtype == "completed" {
			return withSubtype(ev.Type, ev.Subtype)
		}
		return ""
	}
	return ""
}

// withSubtype renders "type/subtype", or just "type" when the event carried
// no subtype (a trailing bare "/" reads like a bug).
func withSubtype(typ, subtype string) string {
	if subtype == "" {
		return typ
	}
	return typ + "/" + subtype
}

// firstNonEmpty returns the first non-empty argument, or "".
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// sanitize flattens untrusted agent text to something safe to put in a
// heartbeat, a log line and a DOM text node: one line, no control bytes, no
// invalid UTF-8, no runs of whitespace.
//
// Invalid bytes are dropped rather than replaced, which also drops a
// legitimately encoded U+FFFD. That is an acceptable trade for a status
// line and keeps the function allocation-simple.
func sanitize(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range s {
		switch {
		case r == utf8.RuneError:
			// Either invalid UTF-8 or a literal replacement char; neither
			// belongs in a status line.
			continue
		case unicode.IsSpace(r):
			// Checked before IsControl so that '\n' and '\t' collapse into
			// a separator instead of vanishing.
			space = true
		case unicode.IsControl(r):
			continue
		default:
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
		}
	}
	return b.String()
}

// truncate caps s at max BYTES including the ellipsis, cutting on a rune
// boundary so the result is always valid UTF-8. A byte cap rather than a
// rune cap because what matters is the size of the Temporal payload.
func truncate(s string, max int) string {
	if len(s) <= max || max <= 0 {
		return s
	}
	cut := max - len(ellipsis)
	if cut <= 0 {
		return s[:0]
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}
