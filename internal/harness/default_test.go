// package harness_test (not harness) so this file can import the concrete
// adapter packages (claudecode, cursor, codex, mock) to build the real
// registration set. Each of those packages imports internal/harness for the
// Harness interface, so an internal test file (package harness) importing
// them back would be a cycle; an external test package is a separate
// compilation unit and has no such restriction.
package harness_test

import (
	"testing"

	"github.com/tuanla/tbot/internal/config"
	"github.com/tuanla/tbot/internal/harness"
	"github.com/tuanla/tbot/internal/harness/claudecode"
	"github.com/tuanla/tbot/internal/harness/codex"
	"github.com/tuanla/tbot/internal/harness/cursor"
	"github.com/tuanla/tbot/internal/harness/mock"
)

// TestDefault_CoversKnownHarnesses asserts that the harnesses a worker
// registers at startup — harness.Default's trio plus the mock harness
// cmd/worker registers conditionally — cover every name in
// config.KnownHarnesses. This is the assertion Task 4 deliberately deferred
// until all four adapters (claude-code, cursor, codex, mock) existed; codex
// (Task 12) was the last one.
//
// It calls harness.Default with the same constructors cmd/worker does,
// rather than hand-building a second registry, so a future harness added to
// KnownHarnesses but forgotten in cmd/worker's registration list fails this
// test instead of only surfacing at runtime as "unknown harness".
func TestDefault_CoversKnownHarnesses(t *testing.T) {
	reg, registered, err := harness.Default(
		claudecode.New(""),
		cursor.New(""),
		codex.New(),
	)
	if err != nil {
		t.Fatalf("Default: %v", err)
	}
	if err := reg.Register(mock.New(mock.Script{})); err != nil {
		t.Fatalf("register mock: %v", err)
	}
	registered = append(registered, "mock")

	if len(registered) != len(config.KnownHarnesses) {
		t.Fatalf("registered %v (%d names), want %d matching config.KnownHarnesses %v",
			registered, len(registered), len(config.KnownHarnesses), config.KnownHarnesses)
	}

	for _, name := range config.KnownHarnesses {
		if _, err := reg.Get(name); err != nil {
			t.Errorf("config.KnownHarnesses includes %q, but the registry does not provide it: %v", name, err)
		}
	}
}
