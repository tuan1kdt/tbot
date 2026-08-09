package harness

import "fmt"

// Default builds a Registry from hs, registering each under its own Name()
// and returning the names it registered (in the order given), for a
// worker's startup log.
//
// It exists so the worker's startup code and a test asserting registry
// coverage of config.KnownHarnesses (see the harness_test package's
// TestDefault_CoversKnownHarnesses) build the registry the same way, from
// the same call, rather than the test hand-assembling a second copy of the
// registration list that could silently drift from the real one. Default
// takes already-constructed Harness values rather than importing the
// concrete adapter packages (internal/harness/claudecode, cursor, codex,
// mock) itself, because each of those imports this package for the Harness
// interface — importing them back here would be a cycle.
func Default(hs ...Harness) (*Registry, []string, error) {
	reg := NewRegistry()
	names := make([]string, 0, len(hs))
	for _, h := range hs {
		if err := reg.Register(h); err != nil {
			return nil, nil, fmt.Errorf("harness: register %q: %w", h.Name(), err)
		}
		names = append(names, h.Name())
	}
	return reg, names, nil
}
