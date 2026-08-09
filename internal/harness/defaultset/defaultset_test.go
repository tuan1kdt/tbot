package defaultset_test

import (
	"testing"

	"github.com/tuanla/tbot/internal/config"
	"github.com/tuanla/tbot/internal/harness/defaultset"
	"github.com/tuanla/tbot/internal/harness/mock"
)

// TestNew_CoversKnownHarnesses asserts that the harnesses a worker
// registers at startup — defaultset.New's trio plus the mock harness
// cmd/worker registers conditionally on $TBOT_MOCK_SCRIPT — cover every
// name in config.KnownHarnesses. This is the assertion Task 4 deliberately
// deferred until all four adapters (claude-code, cursor, codex, mock)
// existed; codex (Task 12) was the last one.
//
// It calls defaultset.New — the exact function cmd/worker's startup path
// calls — rather than hand-building a second copy of the registration
// list. That is the point of defaultset existing as its own package: this
// test and cmd/worker share one construction, so editing cmd/worker's
// harness set without updating this test isn't possible, because there is
// nothing here left to update independently.
func TestNew_CoversKnownHarnesses(t *testing.T) {
	reg, registered, err := defaultset.New()
	if err != nil {
		t.Fatalf("New: %v", err)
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
