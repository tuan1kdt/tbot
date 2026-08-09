package harness

import (
	"fmt"
	"sort"
	"strings"
)

// Registry maps a harness name to its implementation.
//
// The worker populates a Registry once at startup, before serving any
// workflow tasks. Activities only read from it afterwards. Because writes
// and reads never overlap in time, Registry holds no mutex; do not call
// Register concurrently with Get, or Register concurrently with itself.
type Registry struct {
	harnesses map[string]Harness
}

// NewRegistry returns an empty Registry.
func NewRegistry() *Registry {
	return &Registry{harnesses: make(map[string]Harness)}
}

// Register adds h under h.Name(). Registering a duplicate name is a
// programming error: Register returns an error rather than panicking, so
// callers doing bulk startup registration can report a clean message
// instead of crashing the process.
func (r *Registry) Register(h Harness) error {
	name := h.Name()
	if _, exists := r.harnesses[name]; exists {
		return fmt.Errorf("harness: %q is already registered", name)
	}
	r.harnesses[name] = h
	return nil
}

// Get returns the harness registered under name, or an error naming the
// unknown harness and listing what is registered.
func (r *Registry) Get(name string) (Harness, error) {
	h, ok := r.harnesses[name]
	if !ok {
		return nil, fmt.Errorf("harness: unknown harness %q (registered: %s)", name, r.names())
	}
	return h, nil
}

// names returns the sorted, comma-separated list of registered harness
// names, for use in error messages.
func (r *Registry) names() string {
	if len(r.harnesses) == 0 {
		return "none"
	}
	names := make([]string, 0, len(r.harnesses))
	for name := range r.harnesses {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}
