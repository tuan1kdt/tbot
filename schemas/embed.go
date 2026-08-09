// Package schemas embeds the JSON Schema documents that live alongside this
// file, so they can be validated against without touching disk at runtime.
package schemas

import _ "embed"

// WorkflowConfigSchema is the raw contents of workflow-config.schema.json,
// the layer-1 JSON Schema for tbot workflow config files.
//
//go:embed workflow-config.schema.json
var WorkflowConfigSchema []byte

// CoderResponseSchema is the raw contents of responses/coder.json, the
// agent response envelope schema for the "coder" role.
//
//go:embed responses/coder.json
var CoderResponseSchema []byte

// TesterResponseSchema is the raw contents of responses/tester.json, the
// agent response envelope schema for the "tester" role.
//
//go:embed responses/tester.json
var TesterResponseSchema []byte

// ResponseSchemas maps a role schema file's base name (as it would appear
// in a config's ResponseSchema path) to its embedded contents. It is the
// authoritative set of role schemas known to the running binary: schema
// files are compiled in, never read from disk at activity time.
var ResponseSchemas = map[string][]byte{
	"coder.json":  CoderResponseSchema,
	"tester.json": TesterResponseSchema,
}
