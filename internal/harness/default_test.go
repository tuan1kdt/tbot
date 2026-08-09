package harness

import (
	"strings"
	"testing"
)

// TestDefault_RegistersInOrderAndReturnsNames exercises Default in
// isolation, with stubHarness values (already defined in registry_test.go,
// same package) rather than the real adapters: Default itself has no
// knowledge of which harnesses config.KnownHarnesses expects — that
// coverage assertion belongs to internal/harness/defaultset, the package
// that actually builds the real set (see its doc comment for why Default
// can't do that itself without an import cycle).
func TestDefault_RegistersInOrderAndReturnsNames(t *testing.T) {
	reg, names, err := Default(&stubHarness{name: "a"}, &stubHarness{name: "b"})
	if err != nil {
		t.Fatalf("Default: %v", err)
	}
	if len(names) != 2 || names[0] != "a" || names[1] != "b" {
		t.Fatalf("names = %v, want [a b] in that order", names)
	}
	if _, err := reg.Get("a"); err != nil {
		t.Errorf("Get(a): %v", err)
	}
	if _, err := reg.Get("b"); err != nil {
		t.Errorf("Get(b): %v", err)
	}
}

func TestDefault_EmptyInput(t *testing.T) {
	reg, names, err := Default()
	if err != nil {
		t.Fatalf("Default: %v", err)
	}
	if len(names) != 0 {
		t.Fatalf("names = %v, want empty", names)
	}
	if _, err := reg.Get("anything"); err == nil {
		t.Fatal("Get on an empty registry succeeded, want an error")
	}
}

func TestDefault_DuplicateNameErrors(t *testing.T) {
	_, _, err := Default(&stubHarness{name: "dup"}, &stubHarness{name: "dup"})
	if err == nil {
		t.Fatal("Default succeeded, want an error for a duplicate harness name")
	}
	if !strings.Contains(err.Error(), "dup") {
		t.Errorf("error %q does not name the duplicate harness %q", err.Error(), "dup")
	}
}
