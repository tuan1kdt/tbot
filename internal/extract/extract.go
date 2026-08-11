// Package extract pulls an agent response envelope object out of whatever a
// CLI printed to stdout. It has no dependencies beyond the standard library
// because both internal/activities and later harness adapters use it.
//
// # The two accepted stdout shapes
//
// Every entry point here accepts either of two shapes, and picks between
// them itself; callers never say which they have.
//
//  1. ONE JSON object, compact or pretty-printed, optionally preceded by
//     prose or wrapped in a ``` fence. This is `--output-format json`.
//  2. NDJSON — one self-contained JSON object per line, the last of which
//     has a top-level "type":"result". This is claude-code's
//     `--output-format stream-json --verbose` (VERIFIED LIVE 2026-08-11)
//     and cursor's `--output-format stream-json` (VERIFIED LIVE 2026-08-11,
//     cursor-agent 2026.08.04-aaa8809; see docs/design/cursor-stream/PROBE.md).
//     Both shapes are written down in this package's test fixtures.
//
// Detection rule: a single physical line that is, on its own, a valid JSON
// object with a top-level string "type" equal to "result". A pretty-printed
// object can never satisfy that, because no individual line of one is
// independently valid JSON — pretty printing is immune here by
// construction, not by heuristic, which is what makes shape 1 and shape 2
// safe to auto-detect rather than configure.
//
// Selection rule: the LAST such line wins. In an NDJSON stream the result
// event is cumulative and terminal; earlier events are progress. Selecting
// the last one is unambiguous because internal/activities writes one stream
// file per (agent, invocation) — two attempts never share a file (the sink
// is opened O_TRUNC).
//
// Scope rule: the line scan runs ONLY on the bytes a CLI actually printed —
// the outermost input. Object never applies it while unwrapping a wrapper's
// "result" string, because that string is model-authored prose and an agent
// quoting a stream line in its answer would otherwise steer the parse (see
// object).
//
// Fallback: when no line qualifies, behaviour is byte-for-byte what it was
// before NDJSON existed (strip a fence, scan for the first balanced
// object). That is the whole guarantee of this package's stream support:
// never better on shapes it does not recognise, never worse.
//
// Cross-harness note: claude-code and cursor both emit NDJSON via
// stream-json; cursor's terminal result line has string `result` +
// `session_id` + `usage` but no `total_cost_usd` (cost stays "not
// reported"); codex is a stub; mock emits whatever its script says. All of
// them go through the one helper below — flipping cursor required no
// algorithm change here, only fixtures.
//
// Every exported function here is TOTAL over arbitrary bytes: malformed,
// truncated, hostile or gigantic input yields a plain error or a "not
// reported" zero value, never a panic. RunAgent is a paid activity and its
// Temporal RetryPolicy re-invokes the CLI, so a parse mishap must never be
// able to spend money.
package extract

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// maxDepth bounds how many times Object will unwrap a string-valued
// "result" wrapper before giving up.
const maxDepth = 3

// Object returns the agent response envelope object found in raw CLI
// output.
//
// Algorithm:
//  1. On the OUTERMOST input only: if raw is NDJSON (see the package doc),
//     take the LAST line whose top-level "type" is "result" and use only
//     that line. Otherwise, and at every level below the outermost:
//  2. If the text contains a fenced code block (``` ... ```), consider only
//     its contents, dropping an optional language tag on the opening fence.
//  3. Scan for the first balanced JSON object, ignoring braces inside JSON
//     string literals. Leading prose is tolerated.
//  4. Unmarshal the chosen object into a map.
//  5. If it has a "status" key, it is the envelope: return it.
//  6. Otherwise, if it has a "result" key whose value is a string, recurse
//     into that string (steps 2-7 only, never step 1).
//  7. Otherwise, error.
func Object(raw string) (json.RawMessage, error) {
	return object(raw, maxDepth, true)
}

// object runs the algorithm above. topLevel is true only for Object's own
// initial call.
//
// The NDJSON fast path is confined to that outermost call BY DESIGN, and the
// reason is not performance. Only the outermost input can be a raw CLI stdout
// stream; everything below it is model-authored prose that happened to be
// carried in a wrapper's "result" string. An agent whose answer QUOTES a
// stream line — plausible for any agent that talks about CLI output, and
// certain for agents working on this repo, whose docs contain that exact line
// shape — would otherwise have that quoted sample selected as "the result
// event" and hijack the unwrap. The envelope beside it, which the old
// fence/first-balanced-object scan found correctly, would be lost and the
// caller would get a hard error, which ValidateOutput turns into a re-prompt
// of the same PAID agent.
func object(raw string, budget int, topLevel bool) (json.RawMessage, error) {
	if budget <= 0 {
		return nil, fmt.Errorf("extract: exceeded maximum unwrap depth (%d)", maxDepth)
	}

	var (
		objText string
		err     error
	)
	if topLevel {
		objText, err = topLevelObject(raw)
	} else {
		objText, err = firstBalancedObject(stripFence(raw))
	}
	if err != nil {
		return nil, err
	}

	var m map[string]any
	if err := json.Unmarshal([]byte(objText), &m); err != nil {
		return nil, fmt.Errorf("extract: found JSON object is invalid: %w", err)
	}

	if _, ok := m["status"]; ok {
		return json.RawMessage(objText), nil
	}

	if resultVal, ok := m["result"]; ok {
		if s, ok := resultVal.(string); ok {
			return object(s, budget-1, false)
		}
	}

	return nil, errors.New(`extract: JSON object has neither a "status" key nor a string "result" key`)
}

// ResultLine reduces raw CLI stdout to the one line every consumer in this
// package would have selected from it: the last NDJSON `"type":"result"`
// line. When raw is not a stream it is returned unchanged.
//
// It exists so a caller can STORE the selected line instead of the whole
// transcript. `--output-format stream-json --verbose` makes stdout the full
// event log — every tool_use input and every tool_result body, i.e. the
// contents of the files the agent read and wrote — which is unbounded in the
// agent's behaviour rather than in anything tbot controls. RunAgent already
// writes that transcript verbatim to the .stream.jsonl sink; writing it a
// second time to .raw.json, and then reading that copy back whole in
// ValidateOutput, is pure duplication of an agent-chosen number of bytes.
//
// A stream cut off before its result event yields raw unchanged, on purpose:
// there is no line to reduce to, and the partial transcript is exactly what a
// human debugging that failure wants to find on disk.
//
// Like everything else here it is TOTAL: arbitrary bytes in, some string out.
func ResultLine(raw string) string {
	if line, ok := lastStreamResult(raw); ok {
		return line
	}
	return raw
}

// topLevelObject returns the single JSON object text that every entry point
// in this package should look at, given either accepted stdout shape.
//
// ORDER MATTERS, and it is not the obvious one: the NDJSON line scan runs on
// the UNSTRIPPED raw. Two consequences, both deliberate.
//
// First, the common case never pays for stripFence at all. Second, and more
// importantly, an agent that prints a ``` fence in its assistant prose
// cannot truncate the stream: stripFence would happily return everything
// between that stray fence and the next one, throwing away the result event
// at the end of the file. Deciding "this is a stream" before any fence
// rewriting keeps agent-authored text from steering the parse.
//
// When the stream fast path misses, this degrades to exactly the pair of
// calls this package used before streams existed.
func topLevelObject(raw string) (string, error) {
	if line, ok := lastStreamResult(raw); ok {
		return line, nil
	}
	return firstBalancedObject(stripFence(raw))
}

// lastStreamResult reports whether raw is NDJSON and, if so, returns its
// last line that is a self-contained JSON object with a top-level string
// "type" of "result".
//
// It walks physical lines BACKWARD with manual LastIndexByte slicing rather
// than strings.Split: a stream transcript can be many megabytes, Split
// would allocate a slice header per line for all of them, and going
// backward lets the overwhelmingly common case (the result event IS the
// last line) return after exactly one json.Unmarshal.
//
// A line is skipped — never an error — when it does not begin with '{' and
// end with '}' after trimming, or when unmarshaling it fails. That single
// rule is what rejects invalid JSON, arrays, bare scalars, trailing
// garbage, a half-written final line and a non-string "type", and it is why
// this helper can be called on arbitrary bytes.
//
// Do NOT reimplement this on bufio.Scanner. Scanner's default 64KB line
// limit would silently stop at a long result line — and a result event
// carrying a large "result" string routinely exceeds 64KB. The failure mode
// is not a parse error, it is CostUSD quietly reporting "no cost", which
// disables cost accounting and budgets.cost_max_usd with no signal at all.
// That exact regression is what this package's NDJSON support exists to
// prevent; a Scanner would reinstate it invisibly.
func lastStreamResult(raw string) (string, bool) {
	rest := raw
	for {
		// nl == -1 makes rest[nl+1:] the whole remainder, which is the
		// first (and only) line of an input with no newline in it.
		nl := strings.LastIndexByte(rest, '\n')
		// TrimSpace also absorbs the '\r' of a CRLF stream.
		line := strings.TrimSpace(rest[nl+1:])

		if len(line) >= 2 && line[0] == '{' && line[len(line)-1] == '}' {
			var probe struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal([]byte(line), &probe); err == nil && probe.Type == "result" {
				return line, true
			}
		}

		if nl < 0 {
			return "", false
		}
		rest = rest[:nl]
	}
}

// stripFence returns the contents of the first fenced code block in text,
// with an optional language tag on the opening fence's line dropped. If
// text has no closing fence, it is returned unchanged.
//
// The opening fence must start at the beginning of a line (start of text or
// right after a newline). Without that restriction, a bare substring search
// for "```" would also match backticks that merely happen to appear inside
// a JSON string value earlier in a still-undecoded wrapper document (JSON
// does not escape backticks), misinterpreting the raw text before it has
// been unmarshaled. A real markdown fence, by convention, always starts a
// line.
func stripFence(text string) string {
	const fence = "```"

	start := indexFenceAtLineStart(text)
	if start == -1 {
		return text
	}
	afterOpen := start + len(fence)

	end := strings.Index(text[afterOpen:], fence)
	if end == -1 {
		return text
	}
	content := text[afterOpen : afterOpen+end]

	if nl := strings.IndexByte(content, '\n'); nl != -1 {
		if tag := content[:nl]; isLangTag(tag) {
			content = content[nl+1:]
		}
	}
	return content
}

// indexFenceAtLineStart returns the index of the first "```" in text that
// starts a line (text[0:] or immediately after a '\n'), or -1 if none does.
func indexFenceAtLineStart(text string) int {
	const fence = "```"

	from := 0
	for {
		i := strings.Index(text[from:], fence)
		if i == -1 {
			return -1
		}
		idx := from + i
		if idx == 0 || text[idx-1] == '\n' {
			return idx
		}
		from = idx + len(fence)
	}
}

// isLangTag reports whether s (the text between an opening ``` and the
// first newline) looks like a fence language tag such as "json" rather than
// the start of JSON content.
func isLangTag(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// firstBalancedObject scans text for the first balanced {...} run, tracking
// brace depth and ignoring braces inside JSON string literals (respecting
// \" escapes).
func firstBalancedObject(text string) (string, error) {
	start := strings.IndexByte(text, '{')
	if start == -1 {
		return "", errors.New("extract: no JSON object found in output")
	}

	depth := 0
	inString := false
	for i := start; i < len(text); i++ {
		c := text[i]
		if inString {
			switch c {
			case '\\':
				i++ // skip the escaped character
			case '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return text[start : i+1], nil
			}
		}
	}
	return "", errors.New("extract: unbalanced JSON object (no matching closing brace)")
}

// CostUSD returns the USD cost a harness reported for one invocation on the
// outermost balanced JSON object in raw — claude-code's top-level
// total_cost_usd — and whether it reported one at all.
//
// Like SessionID, and unlike Object, it never recurses into a string-valued
// "result" wrapper: cost is telemetry the CLI process emits on the wrapper,
// not a field the model authored inside the envelope. (Object would in fact
// always miss it — it deliberately discards the wrapper and returns the
// envelope.) cursor, codex and mock report no cost field of any kind, so for
// them ok is always false (cursor's `usage` token object is not a USD cost).
//
// The second return is the whole point: "the harness reported nothing" and
// "the harness reported zero" are different facts, and only one of them may
// be shown to a user, or compared against a budget, as a number.
//
// It never fails. A missing, unreadable or wrongly typed cost yields
// (0, false), because an unparseable wrapper must not be able to fail the
// paid RunAgent activity or trip its retry policy.
//
// On an NDJSON stream the cost is read from the LAST result event, which
// carries the CUMULATIVE total_cost_usd for the whole invocation — not a
// per-event delta, so there is nothing to sum. A stream that was cut off
// before its result event (a killed CLI, a timeout, a crashed turn) has no
// result line at all and yields (0, false): cost UNKNOWN. That is the
// correct answer and the reason for the second return value — a truncated
// stream must never be laundered into a fabricated $0 that a budget check
// would happily wave through.
func CostUSD(raw string) (float64, bool) {
	objText, err := topLevelObject(raw)
	if err != nil {
		return 0, false
	}
	var w struct {
		// A pointer so an absent key is distinguishable from a reported 0;
		// it never escapes this function.
		TotalCostUSD *float64 `json:"total_cost_usd"`
	}
	if err := json.Unmarshal([]byte(objText), &w); err != nil || w.TotalCostUSD == nil {
		return 0, false
	}
	return *w.TotalCostUSD, true
}

// SessionID returns the top-level "session_id" string of the object
// topLevelObject selects out of raw, or "" when there is no such object,
// the key is absent, or its value is not a string. It looks only at the
// outermost object — never inside a "result" wrapper — because the CLIs
// that report a session ID (claude, cursor-agent) put it on the wrapper
// itself.
//
// On an NDJSON stream this reads the result event, BY DESIGN rather than by
// luck. Reading the first JSON object also happened to work — every claude
// stream event carries session_id, so the pre-stream first-object scan was
// accidentally right — but that was a property of the observed events, not
// a contract. The result event is the one line the CLI documents as the
// authoritative summary of the turn, so an early event with an empty or
// different id (a hook firing before the session is established, a resumed
// session being re-keyed) can no longer poison the id that the next turn
// resumes from.
//
// A truncated stream with no result event falls back to the first balanced
// object, which for claude still yields the early events' session_id. That
// is deliberate: after a dead turn, an id that pins the resume to the
// session that just died is far more useful than "".
func SessionID(raw string) string {
	objText, err := topLevelObject(raw)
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
