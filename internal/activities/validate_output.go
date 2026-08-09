package activities

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/tuanla/tbot/internal/config"
	"github.com/tuanla/tbot/internal/extract"
	"github.com/tuanla/tbot/schemas"
)

// maxMessageBytes bounds Envelope.Message in a ValidateOutputResult, so a
// validated agent response stays a small, bounded Temporal payload.
const maxMessageBytes = 16384

// truncatedMarker is appended to Envelope.Message when it was cut down to
// maxMessageBytes.
const truncatedMarker = "…[truncated]"

// ValidateOutputInput is the input to the ValidateOutput activity.
type ValidateOutputInput struct {
	RawPath        string // from RunAgentOutput
	ResponseSchema string // absolute path from the config; see resolveSchema
}

// ValidateOutputResult is the result of the ValidateOutput activity.
//
// Invalid agent output — output that doesn't contain an extractable
// envelope, or one that fails schema validation — is reported as a normal
// result (Valid: false, with human-readable Errors), not an activity error:
// the workflow's validation-retry loop feeds Errors back to the agent as a
// re-prompt. An activity error is returned only for genuine infrastructure
// failures: an unreadable raw file, or a response schema tbot doesn't know
// about.
type ValidateOutputResult struct {
	Valid    bool
	Envelope config.Envelope
	Errors   []string
}

// ValidateOutput reads in.RawPath, extracts the agent's response envelope
// from it, and validates that envelope against the role JSON Schema named
// by in.ResponseSchema.
func (a *Activities) ValidateOutput(ctx context.Context, in ValidateOutputInput) (ValidateOutputResult, error) {
	raw, err := os.ReadFile(in.RawPath)
	if err != nil {
		return ValidateOutputResult{}, fmt.Errorf("activities: ValidateOutput: read %s: %w", in.RawPath, err)
	}

	obj, err := extract.Object(string(raw))
	if err != nil {
		return ValidateOutputResult{Valid: false, Errors: []string{err.Error()}}, nil
	}

	sch, err := a.resolveSchema(in.ResponseSchema)
	if err != nil {
		return ValidateOutputResult{}, fmt.Errorf("activities: ValidateOutput: %w", err)
	}

	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(obj))
	if err != nil {
		return ValidateOutputResult{Valid: false, Errors: []string{err.Error()}}, nil
	}
	if err := sch.Validate(inst); err != nil {
		return ValidateOutputResult{Valid: false, Errors: schemaViolations(err)}, nil
	}

	var env config.Envelope
	if err := json.Unmarshal(obj, &env); err != nil {
		return ValidateOutputResult{Valid: false, Errors: []string{err.Error()}}, nil
	}
	env.Message = truncateMessage(env.Message)

	return ValidateOutputResult{Valid: true, Envelope: env}, nil
}

// resolveSchema returns the compiled schema named by path, compiling and
// caching it on first use so a given schema is compiled at most once per
// worker process.
//
// Response schemas are compiled into the binary (schemas.ResponseSchemas),
// never read from disk at activity time. path, as produced by the config
// loader, is an absolute filesystem path, but that path is only ever used
// for its base name (e.g. "coder.json"), matched against the embedded set —
// the file it points to need not exist. A base name outside that set is an
// activity error.
func (a *Activities) resolveSchema(path string) (*jsonschema.Schema, error) {
	name := filepath.Base(path)

	a.schemasMu.Lock()
	defer a.schemasMu.Unlock()

	if sch, ok := a.schemas[name]; ok {
		return sch, nil
	}

	raw, ok := schemas.ResponseSchemas[name]
	if !ok {
		return nil, fmt.Errorf("unknown response schema %q (embedded: %s)", name, embeddedSchemaNames())
	}

	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("parse embedded schema %q: %w", name, err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource(name, doc); err != nil {
		return nil, fmt.Errorf("load embedded schema %q: %w", name, err)
	}
	sch, err := compiler.Compile(name)
	if err != nil {
		return nil, fmt.Errorf("compile embedded schema %q: %w", name, err)
	}

	a.schemas[name] = sch
	return sch, nil
}

// embeddedSchemaNames returns the sorted, comma-separated list of embedded
// response schema names, for use in error messages.
func embeddedSchemaNames() string {
	names := make([]string, 0, len(schemas.ResponseSchemas))
	for name := range schemas.ResponseSchemas {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// schemaViolations flattens a jsonschema validation error into
// human-readable messages, one per violated constraint.
func schemaViolations(err error) []string {
	ve, ok := err.(*jsonschema.ValidationError)
	if !ok {
		return []string{err.Error()}
	}

	basic := ve.BasicOutput()
	if len(basic.Errors) == 0 {
		return []string{err.Error()}
	}

	msgs := make([]string, 0, len(basic.Errors))
	for _, leaf := range basic.Errors {
		if leaf.InstanceLocation != "" {
			msgs = append(msgs, fmt.Sprintf("%s: %s", leaf.InstanceLocation, leaf.Error))
		} else {
			msgs = append(msgs, fmt.Sprint(leaf.Error))
		}
	}
	return msgs
}

// truncateMessage caps msg at maxMessageBytes, appending truncatedMarker
// when it was cut.
func truncateMessage(msg string) string {
	if len(msg) <= maxMessageBytes {
		return msg
	}
	limit := maxMessageBytes - len(truncatedMarker)
	if limit < 0 {
		limit = 0
	}
	return msg[:limit] + truncatedMarker
}
