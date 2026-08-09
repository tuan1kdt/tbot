package harness

import (
	"context"
	"strings"
	"testing"
)

// stubHarness is a minimal Harness implementation for registry tests.
type stubHarness struct {
	name string
}

func (s *stubHarness) Name() string { return s.name }

func (s *stubHarness) Run(ctx context.Context, req RunRequest) (string, error) {
	return "", nil
}

func TestRegistry_GetReturnsRegistered(t *testing.T) {
	r := NewRegistry()
	h := &stubHarness{name: "mock"}
	if err := r.Register(h); err != nil {
		t.Fatalf("Register: %v", err)
	}

	got, err := r.Get("mock")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got != h {
		t.Errorf("Get returned %v, want the registered instance %v", got, h)
	}
}

func TestRegistry_GetUnknownErrors(t *testing.T) {
	r := NewRegistry()
	if err := r.Register(&stubHarness{name: "mock"}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	_, err := r.Get("cursor")
	if err == nil {
		t.Fatal("Get: want error for unknown harness, got nil")
	}
	if !strings.Contains(err.Error(), "cursor") {
		t.Errorf("error %q does not name the unknown harness %q", err.Error(), "cursor")
	}
}

func TestRegistry_DuplicateRegistrationErrors(t *testing.T) {
	r := NewRegistry()
	if err := r.Register(&stubHarness{name: "mock"}); err != nil {
		t.Fatalf("first Register: %v", err)
	}

	err := r.Register(&stubHarness{name: "mock"})
	if err == nil {
		t.Fatal("second Register: want error for duplicate name, got nil")
	}
	if !strings.Contains(err.Error(), "mock") {
		t.Errorf("error %q does not name the duplicate harness %q", err.Error(), "mock")
	}
}
