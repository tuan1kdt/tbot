// Package defaultset holds the one canonical construction of tbot's
// "always-on" harness set: the harnesses cmd/worker registers
// unconditionally at startup, independent of any runtime configuration
// (unlike the mock harness, which cmd/worker only registers when
// $TBOT_MOCK_SCRIPT names a script to load).
//
// It exists as its own package, separate from internal/harness, because
// internal/harness cannot import the concrete adapter packages
// (claudecode, cursor, codex) without an import cycle — each of them
// imports internal/harness for the Harness interface. Both cmd/worker's
// real startup path and this package's own KnownHarnesses coverage test
// (see defaultset_test.go) call New below, so the two can never
// independently drift the way two hand-written copies of the same list
// could: there is only one construction to edit.
package defaultset

import (
	"github.com/tuanla/tbot/internal/harness"
	"github.com/tuanla/tbot/internal/harness/claudecode"
	"github.com/tuanla/tbot/internal/harness/codex"
	"github.com/tuanla/tbot/internal/harness/cursor"
)

// New returns a Registry with claude-code, cursor, and codex registered —
// the harnesses that register regardless of runtime configuration — plus
// the names it registered, in order, for a startup log.
func New() (*harness.Registry, []string, error) {
	return harness.Default(
		claudecode.New(""),
		cursor.New(""),
		codex.New(),
	)
}
