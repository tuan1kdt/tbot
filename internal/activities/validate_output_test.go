package activities_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tuanla/tbot/internal/activities"
	"github.com/tuanla/tbot/internal/config"
	"github.com/tuanla/tbot/internal/harness"
)

// writeRaw writes the JSON encoding of env to a fresh file under dir and
// returns its path.
func writeRawEnvelope(t *testing.T, dir, name string, env config.Envelope) string {
	t.Helper()
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatalf("write raw file: %v", err)
	}
	return path
}

// schemaPath returns a path whose base name resolveSchema will match
// against the embedded schema set. The directory need not exist: only the
// base name is used, per the embedded-first resolution rule.
func schemaPath(base string) string {
	return filepath.Join("/nonexistent", "config", "dir", base)
}

func newValidateEnv(t *testing.T) (*activities.Activities, func(fn any, args ...any) (activities.ValidateOutputResult, error)) {
	t.Helper()
	reg := harness.NewRegistry()
	a := activities.New(reg, t.TempDir())
	env := newTestEnv(t)
	env.RegisterActivity(a.ValidateOutput)

	exec := func(fn any, args ...any) (activities.ValidateOutputResult, error) {
		val, err := env.ExecuteActivity(fn, args...)
		if err != nil {
			return activities.ValidateOutputResult{}, err
		}
		var out activities.ValidateOutputResult
		if decodeErr := val.Get(&out); decodeErr != nil {
			t.Fatalf("decode result: %v", decodeErr)
		}
		return out, nil
	}
	return a, exec
}

func TestValidateOutput_ValidTesterEnvelope(t *testing.T) {
	a, exec := newValidateEnv(t)
	dir := t.TempDir()

	env := config.Envelope{Status: config.StatusTested, Message: "all good"}
	rawPath := writeRawEnvelope(t, dir, "tester-0.raw.json", env)

	result, err := exec(a.ValidateOutput, activities.ValidateOutputInput{
		RawPath:        rawPath,
		ResponseSchema: schemaPath("tester.json"),
	})
	if err != nil {
		t.Fatalf("ValidateOutput returned activity error: %v", err)
	}
	if !result.Valid {
		t.Fatalf("Valid = false, Errors = %v, want true", result.Errors)
	}
	if result.Envelope.Status != config.StatusTested || result.Envelope.Message != "all good" {
		t.Fatalf("Envelope = %+v, want status=%q message=%q", result.Envelope, config.StatusTested, "all good")
	}
}

func TestValidateOutput_RoleViolation(t *testing.T) {
	a, exec := newValidateEnv(t)
	dir := t.TempDir()

	// TESTED is a valid tester status but not a valid coder status: a
	// coder emitting it must fail validation against coder.json.
	env := config.Envelope{Status: config.StatusTested, Message: "should not validate as coder"}
	rawPath := writeRawEnvelope(t, dir, "coder-0.raw.json", env)

	result, err := exec(a.ValidateOutput, activities.ValidateOutputInput{
		RawPath:        rawPath,
		ResponseSchema: schemaPath("coder.json"),
	})
	if err != nil {
		t.Fatalf("ValidateOutput returned activity error, want a normal invalid result: %v", err)
	}
	if result.Valid {
		t.Fatal("Valid = true, want false for a TESTED status against coder.json")
	}
	if len(result.Errors) == 0 {
		t.Fatal("Errors is empty, want at least one violation message")
	}
}

func TestValidateOutput_GarbageRawFile(t *testing.T) {
	a, exec := newValidateEnv(t)
	dir := t.TempDir()

	path := filepath.Join(dir, "garbage.raw.json")
	if err := os.WriteFile(path, []byte("the agent printed nothing useful"), 0o644); err != nil {
		t.Fatalf("write garbage file: %v", err)
	}

	result, err := exec(a.ValidateOutput, activities.ValidateOutputInput{
		RawPath:        path,
		ResponseSchema: schemaPath("coder.json"),
	})
	if err != nil {
		t.Fatalf("ValidateOutput returned activity error, want a normal invalid result: %v", err)
	}
	if result.Valid {
		t.Fatal("Valid = true, want false for non-JSON raw output")
	}
	if len(result.Errors) == 0 {
		t.Fatal("Errors is empty, want the extraction error")
	}
}

func TestValidateOutput_MissingRawFileErrors(t *testing.T) {
	a, exec := newValidateEnv(t)
	dir := t.TempDir()

	_, err := exec(a.ValidateOutput, activities.ValidateOutputInput{
		RawPath:        filepath.Join(dir, "does-not-exist.raw.json"),
		ResponseSchema: schemaPath("coder.json"),
	})
	if err == nil {
		t.Fatal("ValidateOutput succeeded, want activity error for a missing raw file")
	}
}

func TestValidateOutput_UnknownSchemaErrors(t *testing.T) {
	a, exec := newValidateEnv(t)
	dir := t.TempDir()

	env := config.Envelope{Status: config.StatusCompleted, Message: "hi"}
	rawPath := writeRawEnvelope(t, dir, "coder-0.raw.json", env)

	_, err := exec(a.ValidateOutput, activities.ValidateOutputInput{
		RawPath:        rawPath,
		ResponseSchema: schemaPath("not-a-real-role.json"),
	})
	if err == nil {
		t.Fatal("ValidateOutput succeeded, want activity error for an unknown response schema")
	}
}

func TestValidateOutput_TruncatesLongMessage(t *testing.T) {
	a, exec := newValidateEnv(t)
	dir := t.TempDir()

	longMessage := strings.Repeat("a", 20000)
	env := config.Envelope{Status: config.StatusTested, Message: longMessage}
	rawPath := writeRawEnvelope(t, dir, "tester-0.raw.json", env)

	result, err := exec(a.ValidateOutput, activities.ValidateOutputInput{
		RawPath:        rawPath,
		ResponseSchema: schemaPath("tester.json"),
	})
	if err != nil {
		t.Fatalf("ValidateOutput returned activity error: %v", err)
	}
	if !result.Valid {
		t.Fatalf("Valid = false, Errors = %v, want true", result.Errors)
	}
	if len(result.Envelope.Message) > 16384 {
		t.Fatalf("Message length = %d, want <= 16384", len(result.Envelope.Message))
	}
	if !strings.HasSuffix(result.Envelope.Message, "[truncated]") {
		t.Fatalf("Message does not end with a truncation marker: %q", result.Envelope.Message[len(result.Envelope.Message)-30:])
	}
}
