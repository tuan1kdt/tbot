// Package harnesstest holds small test-only helpers shared by the real
// harness adapters (internal/harness/claudecode, internal/harness/cursor,
// ...). It exists so each adapter's test file does not duplicate the same
// "write a fake CLI binary to a temp dir" boilerplate.
package harnesstest

import (
	"os"
	"path/filepath"
	"testing"
)

// WriteFakeBinary writes script (a #!-prefixed shell script) to a file named
// name inside a fresh temp directory, makes it executable, and returns its
// path. Adapter tests use this instead of invoking the real CLI.
func WriteFakeBinary(t *testing.T, name, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}
	return path
}
