// Package extract pulls an agent response envelope object out of whatever a
// CLI printed to stdout. It has no dependencies beyond the standard library
// because both internal/activities and later harness adapters use it.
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
// Algorithm, applied up to maxDepth times:
//  1. If raw contains a fenced code block (``` ... ```), consider only its
//     contents, dropping an optional language tag on the opening fence.
//  2. Scan for the first balanced JSON object, ignoring braces inside JSON
//     string literals. Leading prose is tolerated.
//  3. Unmarshal that object into a map.
//  4. If it has a "status" key, it is the envelope: return it.
//  5. Otherwise, if it has a "result" key whose value is a string, recurse
//     into that string.
//  6. Otherwise, error.
func Object(raw string) (json.RawMessage, error) {
	return object(raw, maxDepth)
}

func object(raw string, budget int) (json.RawMessage, error) {
	if budget <= 0 {
		return nil, fmt.Errorf("extract: exceeded maximum unwrap depth (%d)", maxDepth)
	}

	text := stripFence(raw)

	objText, err := firstBalancedObject(text)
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
			return object(s, budget-1)
		}
	}

	return nil, errors.New(`extract: JSON object has neither a "status" key nor a string "result" key`)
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
